// 远程浏览器登录:把 fish.audio 登录页实时投到面板上,由人在画面里操作
// (输账号密码、过验证码、处理二次验证),服务端在浏览器上下文里等 token 出现并保存。
//
// 密码自动登录过不了评分时的兜底方式:人操作的真实点击/键入不依赖指纹伪装。
// 同一时间只允许一个远程会话(浏览器很重,多开会互相干扰),单次 10 分钟。
package main

import (
	"hash/crc32"
	"net/http"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/gorilla/websocket"
)

const remoteTTL = 10 * time.Minute

var (
	remoteMu     sync.Mutex
	remoteActive string // 当前占用远程会话的账号名;空表示没有
)

// remoteInput 是面板发来的输入事件。
type remoteInput struct {
	T    string  `json:"t"` // m=鼠标 w=滚轮 k=键盘
	A    string  `json:"a"` // 鼠标: move/down/up;键盘: down/up
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	B    string  `json:"b"` // left / right
	DY   float64 `json:"dy"`
	Key  string  `json:"key"`
	Code string  `json:"code"`
	Text string  `json:"text"`
	VK   int     `json:"vk"`
	Mods int     `json:"mods"`
}

// handleRemoteLogin 升级成 WebSocket:服务端推 JPEG 帧,客户端回鼠标/键盘事件。
// 鉴权由 guard 用 ?key= 完成(浏览器无法给 WS 握手加 Authorization 头)。
func handleRemoteLogin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if store.Get(name) == nil {
		fail(w, 404, "账号不存在: "+name)
		return
	}
	remoteMu.Lock()
	if remoteActive != "" {
		cur := remoteActive
		remoteMu.Unlock()
		fail(w, 409, "已有远程登录会话("+cur+"),请先关掉那一个")
		return
	}
	remoteActive = name
	remoteMu.Unlock()
	defer func() {
		remoteMu.Lock()
		remoteActive = ""
		remoteMu.Unlock()
	}()

	up := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 65536,
		// 鉴权已经由 guard 做过(?key=),这里不再按 Origin 拦;WS 面板常走反代。
		CheckOrigin: func(*http.Request) bool { return true },
	}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	// 帧与 JSON 共用一把写锁:gorilla 的连接不支持并发写。
	var writeMu sync.Mutex
	sendJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteJSON(v)
	}
	sendErr := func(msg string) { _ = sendJSON(map[string]string{"t": "error", "message": msg}) }

	if !hasBrowser {
		sendErr("这台机器没有 Chrome/Chromium,无法远程登录")
		return
	}
	var ident *Identity
	var eg *Egress
	if acc := store.Get(name); acc != nil {
		ident = acc.Identity
		eg = egressOf(&WebCred{Account: acc})
	}
	b, cleanup, err := newBrowser(profileDir(name), true, false, ident, eg)
	if err != nil {
		sendErr("启动浏览器失败: " + err.Error())
		return
	}
	defer cleanup()

	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		sendErr("创建页面失败: " + err.Error())
		return
	}
	if ident != nil {
		if err := applyIdentity(page, ident); err != nil {
			logf("[远程登录] 身份注入失败(继续): %v", err)
		}
	} else {
		if _, err := page.EvalOnNewDocument(hardenFingerprintJS); err != nil {
			logf("[远程登录] 指纹补丁注入失败(继续): %v", err)
		}
		if err := spoofChrome(page); err != nil {
			logf("[远程登录] 指纹伪装失败(继续): %v", err)
		}
	}
	if err := page.Navigate(authURL); err != nil {
		sendErr("打开登录页失败: " + err.Error())
		return
	}
	logf("[远程登录] 账号「%s」会话开始,%s 内有效", name, remoteTTL)

	// 画面推送:无头 Chrome 的 Page.startScreencast 不出帧(实测 0 帧),改成定时截屏 +
	// 内容差分。登录场景 2.5fps 足够,重复帧直接跳过以省带宽。
	sendFrame := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(websocket.BinaryMessage, b)
	}
	stopFrames := make(chan struct{})
	defer close(stopFrames)
	go func() {
		quality := 62
		clip := &proto.PageViewport{X: 0, Y: 0, Width: 1440, Height: 900, Scale: 0.5}
		var last uint32
		for {
			select {
			case <-stopFrames:
				return
			default:
			}
			shot, err := page.Screenshot(true, &proto.PageCaptureScreenshot{
				Format: "jpeg", Quality: &quality, Clip: clip,
			})
			if err == nil {
				if sum := crc32.ChecksumIEEE(shot); sum != last {
					last = sum
					if sendFrame(shot) != nil {
						return
					}
				}
			}
			time.Sleep(400 * time.Millisecond)
		}
	}()

	// 客户端输入
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var in remoteInput
			if err := conn.ReadJSON(&in); err != nil {
				return
			}
			dispatchRemoteInput(page, in)
		}
	}()

	// 等 token:远程登录的成功判据与自动登录一致 —— localStorage 出现可用 token。
	deadline := time.After(remoteTTL)
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			logf("[远程登录] 账号「%s」客户端断开", name)
			return
		case <-deadline:
			sendErr("远程登录超时(10 分钟),请重新发起")
			return
		case <-tick.C:
			token, _ := pollState(page)
			if token == "" || !tokenOK(token) {
				continue
			}
			if _, err := store.Upsert(Account{Name: name, Token: token}); err == nil {
				store.Save()
				if snap, err := store.Verify(name); err == nil {
					go pushToken(snap)
				}
			}
			_ = sendJSON(map[string]string{"t": "token"})
			logf("[远程登录] 账号「%s」已登录并保存 token", name)
			time.Sleep(300 * time.Millisecond)
			return
		}
	}
}

// dispatchRemoteInput 把面板事件翻译成 CDP 输入事件。坐标是画面坐标(已按 canvas 缩放)。
func dispatchRemoteInput(page *rod.Page, in remoteInput) {
	switch in.T {
	case "m":
		typ := proto.InputDispatchMouseEventTypeMouseMoved
		buttons := 0
		switch in.A {
		case "down":
			typ, buttons = proto.InputDispatchMouseEventTypeMousePressed, 1
		case "up":
			typ = proto.InputDispatchMouseEventTypeMouseReleased
		}
		btn := proto.InputMouseButtonLeft
		if in.B == "right" {
			btn = proto.InputMouseButtonRight
		}
		clickCount := 1
		_ = (proto.InputDispatchMouseEvent{
			Type: typ, X: in.X, Y: in.Y, Button: btn, Buttons: &buttons, ClickCount: clickCount,
		}).Call(page)
	case "w":
		_ = (proto.InputDispatchMouseEvent{
			Type: proto.InputDispatchMouseEventTypeMouseWheel, X: in.X, Y: in.Y, DeltaY: in.DY,
		}).Call(page)
	case "text": // 粘贴:面板里 Ctrl+V 的内容按原文插入(不逐字符模拟)
		_ = (proto.InputInsertText{Text: in.Text}).Call(page)
	case "k":
		typ := proto.InputDispatchKeyEventTypeKeyDown
		text := in.Text
		if in.A == "up" {
			typ, text = proto.InputDispatchKeyEventTypeKeyUp, ""
		}
		_ = (proto.InputDispatchKeyEvent{
			Type:                  typ,
			Key:                   in.Key,
			Code:                  in.Code,
			Text:                  text,
			UnmodifiedText:        text,
			WindowsVirtualKeyCode: in.VK,
			NativeVirtualKeyCode:  in.VK,
			Modifiers:             in.Mods,
		}).Call(page)
	}
}

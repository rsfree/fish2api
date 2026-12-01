// 用 rod 驱动真实 Chrome 完成 fish.audio 登录并收割 localStorage 里的 JWT。
//
// fish.audio 的登录(逆向前端得到):
//   - 密码登录 POST /user/token 要带 reCAPTCHA Enterprise 的 token,分数不够回
//     400 "reCAPTCHA verification failed";
//   - Google / GitHub / Apple 登录走 /user/oauth-*,不要 reCAPTCHA;
//   - token 只在登录那一刻发,没有任何续签接口,过期只能重新登录。
//
// 密码登录能过评分的四个条件(2026-11-30 实测,同一账号逐项对照单变量,详见 README「登录」):
//  1. 浏览器要自称 Chrome:UA 去掉 "HeadlessChrome";UA-CH 的 brands 里必须有 "Google Chrome"
//     (alpine 的 chromium 默认只报 Chromium,reCAPTCHA 据此判低分);
//  2. 输入必须是「逐字符键入 + 鼠标轨迹」:直接设值(fill/Input)或瞬移点击一律 400,
//     reCAPTCHA 采的是交互信号,不是输入内容;
//  3. 指纹必须自洽:rod 默认把页面伪装成一台固定设备(UA 写死 Chrome/114、屏幕 800x600),
//     叠上自己的 client hints 就自相矛盾 —— 必须 NoDefaultDevice 并显式设屏幕尺寸;
//  4. 浏览器要有 WebGL:这是最硬的一条。alpine 的 chromium 在无头里 getContext('webgl') 是
//     null(没有 SwiftShader/Mesa 后端),评分必然不够;官方 Google Chrome 自带 SwiftShader,
//     无头也有 WebGL。所以镜像底座用 debian-slim + Chrome,不用 alpine。
//
// 四条都满足时,容器里的无头 Chrome 也能稳定拿到 token;缺任一条即有头也被拒。
//
// OAuth 仍是更稳的续期方式:每个账号一个固定的浏览器配置目录,第一次由用户在弹窗里用
// GitHub/Google 登录一次,之后到期由程序在无头浏览器里重新点一次该登录,OAuth 自动跳回就拿到新 token。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

const authURL = "https://fish.audio/auth/"

const errTextRe = `(reCAPTCHA[^\n]*|incorrect[^\n]*|invalid[^\n]*|wrong[^\n]*|too many[^\n]*|locked[^\n]*|verification failed[^\n]*)`

// 本机有没有 Chrome/Edge:没有就关掉登录功能,只接收 token。
// LookPath 在部分 Linux 发行版上找不到 chromium,再补查几个常见安装路径(Docker 镜像用 apk add chromium)。
var browserBin, hasBrowser = lookBrowser()

func lookBrowser() (string, bool) {
	if bin, ok := launcher.LookPath(); ok {
		return bin, true
	}
	for _, p := range []string{
		"/usr/bin/chromium-browser", "/usr/bin/chromium",
		"/usr/bin/google-chrome-stable", "/usr/bin/google-chrome",
	} {
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// downloadBrowser 精简镜像可以用 rod 运行时自动下载的无头内核(RECAPTCHA_ALLOW_DOWNLOAD=1)。
// 只用于 reCAPTCHA 收割;登录始终要求真实安装的浏览器。
func downloadBrowser() bool { return os.Getenv("RECAPTCHA_ALLOW_DOWNLOAD") == "1" }

// loginDisabled 容器/服务器模式:没有显示器,弹窗登录和无头自动登录都关掉,只收 token。
var loginDisabled = os.Getenv("DISABLE_LOGIN") == "1"

// runningAsRoot Docker 容器里通常是 root,Chromium 不加 --no-sandbox 起不来。
func runningAsRoot() bool { return os.Geteuid() == 0 }

// profileDir 每个账号一个浏览器配置目录(browser-profile/<账号名>),cookie 和 OAuth 登录态都留在里面。
var profileRoot, _ = filepath.Abs("browser-profile")
var unsafePath = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func profileDir(name string) string {
	return filepath.Join(profileRoot, unsafePath.ReplaceAllString(name, "_"))
}

// 启动浏览器:优先用本机安装的 Chrome/Edge(reCAPTCHA 评分更好),去掉 rod 默认的自动化标记。
func newBrowser(profile string, headless bool, disableGPU bool, ident *Identity, eg *Egress) (*rod.Browser, func(), error) {
	// Leakless(false):rod 的 leakless.exe 辅助进程常被 Windows Defender 误报拦截,
	// 关闭后副作用仅是主进程异常退出时浏览器进程可能残留。
	l := launcher.New().Leakless(false).UserDataDir(profile).
		Headless(headless).
		Set("window-size", "1440,900"). // 默认 800x600 不像正常桌面浏览器
		Delete("enable-automation").    // 会让 navigator.webdriver=true 并显示"受自动测试软件控制"
		Delete("disable-sync").         // 允许在这个窗口里登录 Google 账号
		Set("disable-blink-features", "AutomationControlled")
	if browserBin != "" {
		l = l.Bin(browserBin)
	} else if downloadBrowser() {
		// 不带 Bin,rod 会自己下载托管内核(首次约 150MB,缓存在 ~/.cache/rod)
	} else {
		return nil, nil, errors.New(
			"没有找到 Chrome/Edge/Chromium:登录需要真实安装的浏览器;" +
				"精简环境可设 RECAPTCHA_ALLOW_DOWNLOAD=1 允许 rod 自动下载无头内核(仅够人机验证收割用)")
	}
	// Docker 容器里通常以 root 运行;受限环境(seccomp/AppArmor 拦了 Chrome 自己的沙箱,
	// 表现为页面一建就 EOF)可用 LOGIN_NO_SANDBOX=1 兜底。
	if runningAsRoot() || os.Getenv("LOGIN_NO_SANDBOX") == "1" {
		l = l.Set("no-sandbox").Set("disable-dev-shm-usage")
	}
	if headless && disableGPU { // 容器里没有 GPU,Vulkan/EGL 初始化失败会让 viz 进程反复重启;
		l = l.Set("disable-gpu") // 但登录页需要 WebGL(它是 reCAPTCHA 的评分项),所以登录不关 GPU
	}
	// 账号绑定了出口时，浏览器与 HTTP 必须从同一个 IP 出去，否则 reCAPTCHA token
	// 是在 A IP 生成的、/task 却从 B IP 发出，评分会被判低或直接失败。
	// QUIC 与 WebRTC 的非代理 UDP 都会绕过 HTTP 代理泄漏真实出口，一并关掉。
	// 代理必须是本机回环上的无认证 shim：Chromium 不支持代理认证。
	if eg != nil && eg.Proxy != "" {
		l = l.Proxy(eg.Proxy).
			Set("disable-quic", "").
			Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp")
	}
	u, err := l.Launch()
	if err != nil {
		return nil, nil, fmt.Errorf("启动浏览器失败: %w", err)
	}
	// NoDefaultDevice:rod 默认会模拟一台固定设备(UA 写死成 Chrome/114,屏幕 800x600),
	// 叠上我们自己的 client hints 会自相矛盾 —— reCAPTCHA 一眼判假。关掉它用浏览器真实指纹。
	b := rod.New().ControlURL(u).NoDefaultDevice()
	if err := b.Connect(); err != nil {
		return nil, nil, fmt.Errorf("连接浏览器失败: %w", err)
	}
	cleanup := func() { _ = b.Close() }
	return b, cleanup, nil
}

// spoofChrome 把浏览器指纹伪装成真实 Chrome —— 密码登录能过 reCAPTCHA 评分的硬条件之一。
// 实测对照(同一账号、同一台机器,均为逐字符键入 + 鼠标轨迹):
//
//	内置 Chromium 有头、不伪装           → 400 reCAPTCHA verification failed
//	内置 Chromium 无头、UA/brands 已伪装 → 200(拿到 token)
//
// 要改两处:
//  1. UA 里的 "HeadlessChrome" → reCAPTCHA 直接判低分;
//  2. navigator.userAgentData.brands 里没有 "Google Chrome" → 同样判低分,
//     Alpine 的 chromium 默认只报 Chromium,所以必须用 CDP 覆写 client hints。
//
// 版本号与平台都从浏览器自己的取值派生,不做跨版本撒谎。
func spoofChrome(page *rod.Page) error {
	v, err := proto.BrowserGetVersion{}.Call(page)
	if err != nil {
		return fmt.Errorf("读取浏览器版本失败: %w", err)
	}
	full := "131.0.0.0"
	if i := strings.Index(v.Product, "/"); i >= 0 && strings.TrimSpace(v.Product[i+1:]) != "" {
		full = strings.TrimSpace(v.Product[i+1:])
	}
	// UA 优先取页面真实值(含平台串),只抹掉 Headless 标记
	ua := v.Product
	if res, err := page.Eval(`() => navigator.userAgent`); err == nil {
		if s := res.Value.Str(); strings.Contains(s, "Chrome/") {
			ua = s
			// brands 的版本必须与页面实际 UA 一致,否则两套指纹打架
			if i := strings.Index(s, "Chrome/"); i >= 0 {
				rest := s[i+len("Chrome/"):]
				if j := strings.IndexAny(rest, " ."); j > 0 {
					full = rest[:j] + rest[j:]
					if k := strings.IndexByte(full, ' '); k > 0 {
						full = full[:k]
					}
				}
			}
		}
	}
	ua = strings.ReplaceAll(ua, "HeadlessChrome", "Chrome")
	ua = strings.ReplaceAll(ua, "Headless", "")

	// client hints 的平台要与 UA 自洽,否则一眼假
	platform, platformVer, arch, navPlatform := "Linux", "6.8.0", "x86", "Linux x86_64"
	switch {
	case strings.Contains(ua, "Macintosh"):
		platform, platformVer, arch, navPlatform = "macOS", "15.3.0", "arm", "MacIntel"
	case strings.Contains(ua, "Windows"):
		platform, platformVer, arch, navPlatform = "Windows", "15.0.0", "x86", "Win32"
	}
	major := full
	if i := strings.Index(major, "."); i > 0 {
		major = major[:i]
	}

	meta := &proto.EmulationUserAgentMetadata{
		Brands: []*proto.EmulationUserAgentBrandVersion{
			{Brand: "Chromium", Version: major},
			{Brand: "Google Chrome", Version: major},
			{Brand: "Not?A_Brand", Version: "24"},
		},
		FullVersionList: []*proto.EmulationUserAgentBrandVersion{
			{Brand: "Chromium", Version: full},
			{Brand: "Google Chrome", Version: full},
			{Brand: "Not?A_Brand", Version: "24.0.0.0"},
		},
		FullVersion:     full,
		Platform:        platform,
		PlatformVersion: platformVer,
		Architecture:    arch,
		Mobile:          false,
	}
	// screen 尺寸也要像台桌面机:无头模式默认 screen 是 800x600,和 1440x900 的窗口对不上。
	screenW, screenH := 1440, 900
	if err := (proto.EmulationSetDeviceMetricsOverride{
		Width: 1440, Height: 900,
		ScreenWidth: &screenW, ScreenHeight: &screenH,
		DeviceScaleFactor: 2, Mobile: false,
	}).Call(page); err != nil {
		return fmt.Errorf("设置视口失败: %w", err)
	}
	if err := (proto.EmulationSetUserAgentOverride{
		UserAgent:         ua,
		AcceptLanguage:    "en-US,en",
		Platform:          navPlatform,
		UserAgentMetadata: meta,
	}).Call(page); err != nil {
		return fmt.Errorf("覆写 UA/client hints 失败: %w", err)
	}
	return nil
}

// humanDelay 返回一个 80~230ms 的随机停顿。
func humanDelay() time.Duration {
	return time.Duration(80+rand.IntN(150)) * time.Millisecond
}

// humanWander 在页面里先随便移动几下鼠标:reCAPTCHA 会采轨迹,零交互的页面评分极低。
func humanWander(page *rod.Page) {
	for i := 0; i < 5; i++ {
		_ = page.Mouse.MoveLinear(proto.Point{
			X: float64(200 + rand.IntN(900)),
			Y: float64(180 + rand.IntN(480)),
		}, 8+rand.IntN(10))
		time.Sleep(humanDelay())
	}
}

// humanClick 先把鼠标分两段移到元素中心(带抖动),再点击。
// 瞬移点击在 reCAPTCHA 眼里等同于脚本操作。
func humanClick(page *rod.Page, el *rod.Element) error {
	if os.Getenv("LOGIN_DEBUG") == "1" {
		if txt, err := el.Text(); err == nil {
			logf("[登录调试] 点击元素: %q", strings.TrimSpace(txt))
		} else {
			logf("[登录调试] 点击元素(无文本): %v", err)
		}
	}
	shape, err := el.Shape()
	if err != nil {
		return fmt.Errorf("读取元素坐标失败: %w", err)
	}
	if shape == nil || len(shape.Quads) == 0 || len(shape.Quads[0]) < 8 {
		return errors.New("元素不可点击:没有可见区域")
	}
	q := shape.Quads[0]
	cx := (q[0] + q[2] + q[4] + q[6]) / 4
	cy := (q[1] + q[3] + q[5] + q[7]) / 4
	_ = page.Mouse.MoveLinear(proto.Point{
		X: cx - float64(50+rand.IntN(110)),
		Y: cy - float64(35+rand.IntN(70)),
	}, 9+rand.IntN(8))
	time.Sleep(humanDelay())
	_ = page.Mouse.MoveLinear(proto.Point{X: cx, Y: cy}, 11+rand.IntN(8))
	time.Sleep(humanDelay())
	return el.Click(proto.InputMouseButtonLeft, 1)
}

// keyStroke 描述一个字符在 US 键盘上的物理键位:code / 虚拟键码 / 是否要按 Shift。
// reCAPTCHA 会看按键事件的完整性:只有 text 没有 code 的事件不像真人发出来的。
func keyStroke(ch rune) (code string, vk int, shift bool) {
	switch {
	case ch >= 'a' && ch <= 'z':
		return "Key" + strings.ToUpper(string(ch)), int(ch) - 32, false
	case ch >= 'A' && ch <= 'Z':
		return "Key" + string(ch), int(ch), true
	case ch >= '0' && ch <= '9':
		return "Digit" + string(ch), int(ch), false
	}
	switch ch {
	case ' ':
		return "Space", 32, false
	case '.':
		return "Period", 190, false
	case ',':
		return "Comma", 188, false
	case '-':
		return "Minus", 189, false
	case '_':
		return "Minus", 189, true
	case '=':
		return "Equal", 187, false
	case '+':
		return "Equal", 187, true
	case '/':
		return "Slash", 191, false
	case '?':
		return "Slash", 191, true
	case '@':
		return "Digit2", 50, true
	case '#':
		return "Digit3", 51, true
	case '!':
		return "Digit1", 49, true
	case ':':
		return "Semicolon", 186, true
	case ';':
		return "Semicolon", 186, false
	case '\'':
		return "Quote", 222, false
	case '"':
		return "Quote", 222, true
	}
	return "", 0, false
}

// humanType 先点中输入框,再逐字符发 keyDown/keyUp,每个字符之间随机停顿。
// 不能用 Element.Input/Input.insertText:那是「设值」,不产生按键事件,
// reCAPTCHA 判定为零交互,提交必回 400。
func humanType(page *rod.Page, selector, text string) error {
	el, err := page.Timeout(30 * time.Second).Element(selector)
	if err != nil {
		return fmt.Errorf("找不到输入框 %s: %w", selector, err)
	}
	if err := humanClick(page, el); err != nil {
		return err
	}
	for _, ch := range text {
		s := string(ch)
		code, vk, shift := keyStroke(ch)
		mods := 0
		if shift {
			mods = 8 // Alt=1 Ctrl=2 Meta=4 Shift=8
		}
		down := proto.InputDispatchKeyEvent{
			Type:                  proto.InputDispatchKeyEventTypeKeyDown,
			Text:                  s,
			UnmodifiedText:        s,
			Key:                   s,
			Code:                  code,
			WindowsVirtualKeyCode: vk,
			NativeVirtualKeyCode:  vk,
			Modifiers:             mods,
		}
		if err := down.Call(page); err != nil {
			return fmt.Errorf("键入失败: %w", err)
		}
		up := proto.InputDispatchKeyEvent{
			Type:                  proto.InputDispatchKeyEventTypeKeyUp,
			Key:                   s,
			Code:                  code,
			WindowsVirtualKeyCode: vk,
			NativeVirtualKeyCode:  vk,
			Modifiers:             mods,
		}
		if err := up.Call(page); err != nil {
			return fmt.Errorf("键入失败: %w", err)
		}
		time.Sleep(humanDelay())
	}
	return nil
}

// hardenFingerprintJS 抹平无头浏览器的常见特征。只做「让 navigator/WebGL 看起来像普通
// 桌面 Chrome」这一件事,不碰 reCAPTCHA 本身。
const hardenFingerprintJS = `(() => {
  const define = (obj, key, getter) => {
    try { Object.defineProperty(obj, key, { get: getter, configurable: true }); } catch (e) {}
  };
  define(navigator, 'plugins', () => [1, 2, 3, 4, 5]);
  define(navigator, 'mimeTypes', () => [1, 2]);
  define(navigator, 'languages', () => ['en-US', 'en']);
  define(navigator, 'hardwareConcurrency', () => 8);
  define(navigator, 'deviceMemory', () => 8);
  if (!window.chrome) {
    window.chrome = { runtime: {}, loadTimes: () => {}, csi: () => {} };
  }
  const patch = (proto) => {
    if (!proto || !proto.getParameter) return;
    const orig = proto.getParameter;
    proto.getParameter = function (p) {
      if (p === 37445) return 'Intel Inc.';
      if (p === 37446) return 'Intel Iris OpenGL Engine';
      return orig.apply(this, [p]);
    };
  };
  patch(window.WebGLRenderingContext && WebGLRenderingContext.prototype);
  patch(window.WebGL2RenderingContext && WebGL2RenderingContext.prototype);
})();`

// watchLoginTraffic 登录调试(LOGIN_DEBUG=1):打印 /user/token 请求里 recaptcha 的长度与响应码。
// 「400 且 recaptcha 长度是 0」= token 没生成(out 在等页面 ready);「400 且长度几千」= 分数不够。
func watchLoginTraffic(page *rod.Page) {
	if os.Getenv("LOGIN_DEBUG") != "1" {
		return
	}
	if err := (proto.NetworkEnable{}).Call(page); err != nil {
		logf("[登录调试] 开启网络监听失败: %v", err)
		return
	}
	go page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			if !strings.Contains(e.Request.URL, "/user/token") {
				return
			}
			var body map[string]any
			_ = json.Unmarshal([]byte(e.Request.PostData), &body)
			rec, _ := body["recaptcha"].(string)
			pw, _ := body["password"].(string)
			logf("[登录调试] 请求 %s:recaptcha=%d 密码长度=%d postData=%d 字节",
				e.RequestID, len(rec), len(pw), len(e.Request.PostData))
		},
		func(e *proto.NetworkResponseReceived) {
			if !strings.Contains(e.Response.URL, "/user/token") {
				return
			}
			body, err := proto.NetworkGetResponseBody{RequestID: e.RequestID}.Call(page)
			shape := ""
			if err == nil && body != nil {
				var m map[string]any
				if json.Unmarshal([]byte(body.Body), &m) == nil {
					keys := make([]string, 0, len(m))
					for k := range m {
						keys = append(keys, k)
					}
					shape = " 字段=" + strings.Join(keys, ",")
					for _, k := range []string{"status", "message"} {
						if v, ok := m[k]; ok {
							shape += fmt.Sprintf(" %s=%v", k, v)
						}
					}
					if v, ok := m["token"].(string); ok {
						shape += fmt.Sprintf(" token长度=%d", len(v))
					}
				}
			}
			postLen := -1
			if pd, err := (proto.NetworkGetRequestPostData{RequestID: e.RequestID}).Call(page); err == nil && pd != nil {
				postLen = len(pd.PostData)
			}
			logf("[登录调试] 响应 %s: %d%s 请求体=%d", e.RequestID, e.Response.Status, shape, postLen)
		},
	)()
}

// pollState 读取当前 token(localStorage 没有就看同名 cookie;配置目录里留下的过期旧 token 不算)与页面错误提示。
func pollState(page *rod.Page) (token string, errText string) {
	res, err := page.Eval(fmt.Sprintf(
		`() => { const m = document.body.innerText.match(new RegExp(%q, "i"));
		         const c = document.cookie.match(/(?:^|; )token=([^;]*)/);
		         return { token: localStorage.getItem('token') || (c ? decodeURIComponent(c[1]) : ''), err: m ? m[0] : '' }; }`,
		errTextRe))
	if err != nil || res == nil {
		return "", ""
	}
	token = res.Value.Get("token").Str()
	if exp := jwtExp(token); exp != 0 && exp < float64(time.Now().Unix()) {
		token = ""
	}
	return token, res.Value.Get("err").Str()
}

// injectBanner 交互模式时在页面上放一条提示横幅。
func injectBanner(page *rod.Page, a Account) {
	tip := "密码 / Google / GitHub / Apple 均可"
	if a.Provider != "" {
		tip = "请点「" + a.Provider + "」登录,以后到期会用它自动续期"
	}
	msg, _ := json.Marshal("Fish Audio 账号「" + a.Name + "」登录窗口:请在页面中完成登录(" + tip + "),成功后本窗口会自动关闭。")
	_, _ = page.Eval(fmt.Sprintf(`() => {
		if (document.getElementById('__fa_login_banner')) return;
		const d = document.createElement('div');
		d.id = '__fa_login_banner';
		d.style.cssText = 'position:fixed;top:0;left:0;right:0;z-index:2147483647;background:#1f6feb;color:#fff;padding:14px 24px;font:15px/1.5 system-ui;text-align:center;box-shadow:0 2px 8px rgba(0,0,0,.35)';
		d.textContent = %s;
		document.body.appendChild(d);
	}`, string(msg)))
}

// loginViaBrowser 统一入口,都在账号自己的配置目录里跑:
//   - interactive=true:弹出窗口由用户手动登录(任何方式),只等 token 出现;
//   - 账号设了 Provider(github/google):无头浏览器重新走一遍 OAuth 登录;
//   - 否则:无头浏览器按「真人节奏」填邮箱/密码提交(三个条件见文件头)。
func loginViaBrowser(a Account, interactive bool) (string, error) {
	// 自动登录一律无头:容器里没有显示器,而指纹与输入节奏做对之后无头也能过评分。
	// 只有排查风控问题时才用 LOGIN_HEADED=1 临时改有头。
	headless := !interactive && os.Getenv("LOGIN_HEADED") != "1"
	eg := egressOf(&WebCred{Account: &a})
	b, cleanup, err := newBrowser(profileDir(a.Name), headless, false, a.Identity, eg)
	if err != nil {
		return "", err
	}
	defer cleanup()

	// 先建空白页 → 伪装指纹 → 再导航:页面加载时 JS 读到的必须已经是伪装后的指纹。
	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		return "", err
	}

	// 绑定了身份的账号走统一的身份外壳(UA/时区/语言/视口/WebGL);
	// 未绑定的继续用旧的 spoofChrome + harden 逻辑，行为不变。
	if a.Identity != nil {
		if err := applyIdentity(page, a.Identity); err != nil {
			logf("[登录] 账号「%s」身份注入失败(继续尝试): %v", a.Name, err)
		}
	}

	if interactive { // 配置目录里已有有效 token(上次登录过)的话,第一轮轮询就直接拿到
		if err := page.Navigate(authURL); err != nil {
			return "", err
		}
		injectBanner(page, a)
		timeout := time.Duration(interactiveTimeout) * time.Second
		deadline := time.Now().Add(timeout)
		logf("[交互登录] 浏览器窗口已打开,请在窗口里完成账号「%s」的登录(%d 秒内)", a.Name, int(timeout.Seconds()))
		for time.Now().Before(deadline) {
			token, _ := pollState(page)
			if token != "" && tokenOK(token) {
				logf("[交互登录] 已收割到账号「%s」的 token", a.Name)
				return token, nil
			}
			// 原标签页被关掉时找回 fish.audio 标签页;整个浏览器被关掉就不用等到超时了
			if info, e := page.Info(); e != nil || !strings.HasPrefix(info.URL, "https://fish.audio") {
				pages, e := b.Pages()
				if e != nil {
					return "", errors.New("浏览器窗口已被关闭,登录取消")
				}
				if p2, e := pages.FindByURL(`^https://fish\.audio`); e == nil {
					page = p2
				}
			}
			time.Sleep(1 * time.Second)
		}
		return "", fmt.Errorf("%d 秒内未检测到登录成功(未在 localStorage 找到 token)", interactiveTimeout)
	}

	if a.Identity == nil {
		if err := spoofChrome(page); err != nil {
			logf("[登录] 指纹伪装失败(继续尝试): %v", err)
		}
		// 无头 Linux 的浏览器特征(空 plugins、无 window.chrome、SwiftShader 的 WebGL vendor)
		// 会拉低 reCAPTCHA 评分,与 UA/brands 一起补齐成普通桌面 Chrome 的样子。
		if _, err := page.EvalOnNewDocument(hardenFingerprintJS); err != nil {
			logf("[登录] 注入指纹补丁失败(继续尝试): %v", err)
		}
	}
	if err := page.Navigate(authURL); err != nil {
		return "", fmt.Errorf("打开登录页失败: %w", err)
	}
	watchLoginTraffic(page)
	logf("[登录] 账号「%s」已打开登录页(无头=%v),开始填表", a.Name, headless)

	if a.Provider != "" {
		return loginViaOAuth(b, page, a)
	}

	// ---------- 密码登录:必须逐字符键入,不能设值 ----------
	// fill / Input() 只改 value、不产生按键事件,reCAPTCHA 判零交互 → 400;
	// 先随便动几下鼠标再逐字符键入,同一环境即可 200(实测对照见文件头)。
	if os.Getenv("LOGIN_DEBUG") == "1" {
		if fp, err := page.Eval(`() => JSON.stringify({
			ua: navigator.userAgent,
			webdriver: navigator.webdriver,
			plugins: navigator.plugins.length,
			languages: navigator.languages,
			platform: navigator.platform,
			hc: navigator.hardwareConcurrency,
			dm: navigator.deviceMemory,
			chrome: !!window.chrome,
			brands: (navigator.userAgentData||{}).brands,
			platformHint: (navigator.userAgentData||{}).platform,
			outer: [window.outerWidth, window.outerHeight],
			screen: [screen.width, screen.height],
			tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
			webgl: (() => { try { const c=document.createElement('canvas').getContext('webgl');
				const d=c.getExtension('WEBGL_debug_renderer_info');
				return [c.getParameter(d.UNMASKED_VENDOR_WEBGL), c.getParameter(d.UNMASKED_RENDERER_WEBGL)]; } catch(e) { return String(e); } })(),
		})`); err == nil {
			logf("[登录调试] 指纹: %s", fp.Value.Str())
		}
	}
	humanWander(page)
	if err := humanType(page, `input[type="email"]`, a.Email); err != nil {
		return "", fmt.Errorf("填写邮箱失败: %w", err)
	}
	if err := humanType(page, `input[type="password"]`, a.Password); err != nil {
		return "", fmt.Errorf("填写密码失败: %w", err)
	}
	pwdEl, err := page.Element(`input[type="password"]`)
	if err != nil {
		return "", fmt.Errorf("定位密码输入框失败: %w", err)
	}
	// ElementR 的正则是 JS RegExp,不支持 (?i) 内联标志,用字符类做大小写兼容
	btn, err := page.Timeout(10*time.Second).ElementR("button", `[Ll]og\s*[Ii]n|登录`)
	if err != nil {
		// 找不到按钮时兜底:聚焦密码框按回车提交表单
		logf("未匹配到登录按钮(%v),改用回车提交", err)
		if err := humanClick(page, pwdEl); err != nil {
			return "", fmt.Errorf("定位登录按钮失败且回车提交也失败: %w", err)
		}
		if err := page.Keyboard.Press(input.Enter); err != nil {
			return "", err
		}
	} else if err := humanClick(page, btn); err != nil {
		return "", err
	}
	logf("[登录] 账号「%s」已提交表单,等 token", a.Name)

	// 提交后可能有两笔 /user/token:页面自己先带 token 提交一次(200),再补一发不带 token 的
	// (400 reCAPTCHA verification failed)。实测 200 已经拿到了 token,所以这里以「token 出现」
	// 为唯一成功判据,错误提示只作为兜底,且给 6 秒宽限等 200 那笔的 token 落地。
	deadline := time.Now().Add(time.Duration(loginTimeout) * time.Second)
	var lastErr string
	var failAt time.Time
	for time.Now().Before(deadline) {
		token, errText := pollState(page)
		if token != "" && tokenOK(token) {
			return token, nil
		}
		if errText != "" && lastErr == "" {
			lastErr, failAt = errText, time.Now().Add(6*time.Second)
			logf("[登录] 账号「%s」页面报错(%s),再等 6 秒看是否已拿到 token", a.Name, errText)
		}
		if lastErr != "" && time.Now().After(failAt) {
			return "", fmt.Errorf("登录被拒绝: %s", lastErr)
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 超时:截图存档便于排查(登录页当时的状态)
	if shot, serr := page.Screenshot(true, nil); serr == nil {
		_ = os.WriteFile("login-debug.png", shot, 0o644)
		logf("登录超时,页面截图已存 login-debug.png")
	}
	return "", fmt.Errorf("%d 秒内未拿到 token(reCAPTCHA 可能拦截了自动化浏览器,可改用交互登录)", loginTimeout)
}

// loginViaOAuth 在账号自己的配置目录里重新走一遍 GitHub/Google 登录拿新 token:
// 先清掉 fish.audio 的登录态(否则页面直接当已登录,不会再发 token),再点登录按钮,等 OAuth 跳转回来。
func loginViaOAuth(b *rod.Browser, page *rod.Page, a Account) (string, error) {
	old, _ := pollState(page)
	if err := clearFishSession(page); err != nil {
		return "", fmt.Errorf("清理旧登录态失败: %w", err)
	}
	if err := page.Navigate(authURL); err != nil {
		return "", err
	}
	// JS RegExp 没有 (?i),首字母用字符类兼容 Github/github、Google/google
	p := a.Provider
	providerBtnRe := "[" + strings.ToUpper(p[:1]) + strings.ToLower(p[:1]) + "]" + p[1:]
	btn, err := page.Timeout(30*time.Second).ElementR("button", providerBtnRe)
	if err != nil {
		return "", fmt.Errorf("登录页上没找到 %s 按钮: %w", a.Provider, err)
	}
	if err := btn.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return "", err
	}
	deadline := time.Now().Add(time.Duration(loginTimeout) * time.Second)
	for time.Now().Before(deadline) {
		if token, _ := pollState(page); token != "" && token != old && tokenOK(token) {
			logf("[自动续期] 账号「%s」通过 %s 拿到新 token", a.Name, a.Provider)
			return token, nil
		}
		if a.Provider == "google" {
			pickGoogleAccount(b, a.Email)
		}
		time.Sleep(1 * time.Second)
	}
	return "", fmt.Errorf("%d 秒内没拿到新 token:%s 的登录态可能已失效,请用「弹窗登录」重新登录一次", loginTimeout, a.Provider)
}

// clearFishSession 清掉 fish.audio 域的 localStorage 和 cookie(登录态会镜像到 cookie),不动 GitHub/Google 的。
func clearFishSession(page *rod.Page) error {
	if _, err := page.Eval(`() => { localStorage.clear(); sessionStorage.clear(); }`); err != nil {
		return err
	}
	cookies, err := page.Cookies([]string{"https://fish.audio"})
	if err != nil {
		return err
	}
	for _, c := range cookies {
		_ = proto.NetworkDeleteCookies{Name: c.Name, Domain: c.Domain, Path: c.Path}.Call(page)
	}
	return nil
}

// pickGoogleAccount Google 登录会弹一个选账号的小窗口,在里面点和账号邮箱一致的那一项(没有就点第一项)。
func pickGoogleAccount(b *rod.Browser, email string) {
	pages, err := b.Pages()
	if err != nil {
		return
	}
	p, err := pages.FindByURL(`accounts\.google\.com`)
	if err != nil {
		return
	}
	el, err := p.Timeout(3 * time.Second).Element(fmt.Sprintf(`[data-identifier="%s"]`, email))
	if err != nil {
		if el, err = p.Timeout(2 * time.Second).Element(`[data-identifier]`); err != nil {
			return
		}
	}
	_ = el.Click(proto.InputMouseButtonLeft, 1)
}

// 请求日志的类型标签与进出站 IP 的回归测试。
//
// 要锁死的契约:
//   - 生图/生视频按「有没有参考图」分成文生图/图生图、文生视频/图生视频,
//     mode 缺省时按模型参数表补(原生入口可以不传 mode);
//   - 每次请求记下入站 IP(调用方)与出站 IP(出口公网 IP),运行日志每行都带;
//   - 未绑定出口 = 直连,不能把空 IP 写成某个出口;
//   - REQUEST_LOG_LINE=0 能关掉逐条日志(高频部署不想刷屏)。
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestRequestKind(t *testing.T) {
	cases := []struct {
		name          string
		ep, model     string
		mode, variant string
		hasImage      bool
		audioURL      string
		want          string
	}{
		{"生图-无参考图", "media", "gpt-image-2", "image", "t2i", false, "", "文生图"},
		{"生图-带参考图", "media", "gpt-image-2", "image", "edit", true, "", "图生图"},
		{"生图-只给了 edit 变体", "media", "seedream-5-0", "image", "edit", false, "", "图生图"},
		{"生视频-无参考图", "media", "seedance-1.5", "video", "t2v", false, "", "文生视频"},
		{"生视频-带首帧", "media", "seedance-1.5", "video", "i2v", true, "", "图生视频"},
		{"mode 缺省按参数表补(视频模型)", "media", "gemini-omni-flash", "", "", false, "", "文生视频"},
		{"mode 缺省按参数表补(图像模型)", "media", "gpt-image-2", "", "", false, "", "文生图"},
		{"fish- 前缀也要能查到参数表", "media", "fish-gpt-image-2", "", "", false, "", "文生图"},
		{"合成", "web", "drama-3", "", "", false, "", "语音合成"},
		{"合成带克隆", "openai", "drama-3", "", "", false, "https://x/a.mp3", "克隆合成"},
		{"官方 API", "api", "s2.1-pro", "", "", false, "", "语音合成"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := requestKind(c.ep, c.model, c.mode, c.variant, c.hasImage, c.audioURL); got != c.want {
				t.Fatalf("requestKind = %q,想要 %q", got, c.want)
			}
		})
	}
}

func TestHasImageField(t *testing.T) {
	for raw, want := range map[string]bool{
		``:                        false,
		`null`:                    false,
		`[]`:                      false,
		`""`:                      false,
		`"https://a/b.png"`:       true,
		`["https://a/b.png","x"]`: true,
		`  [ ]  `:                 false,
	} {
		if got := hasImageField(json.RawMessage(raw)); got != want {
			t.Fatalf("hasImageField(%q) = %v,想要 %v", raw, got, want)
		}
	}
}

// 一次真实走中间件的请求:类型、入站 IP、出口 IP 都要落到记录与运行日志里。
func TestLoggedRecordsKindAndInOutIP(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("REQUEST_LOG_LINE", "1")

	oldStore := store
	store = NewAccountStore()
	store.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok", EgressID: "eg1", Plan: "plus"}}
	t.Cleanup(func() { store = oldStore })

	// 出口:固定公网 IP(带探测时间,记录里要能看出这条 IP 何时验过)
	egresses.mu.Lock()
	oldItems := egresses.Items
	egresses.Items = []*Egress{{ID: "eg1", Proxy: "http://user:pass@127.0.0.1:28080", ExitIP: "203.0.113.7", LastCheck: 1730000000, Enabled: true, Healthy: true}}
	egresses.mu.Unlock()
	t.Cleanup(func() {
		egresses.mu.Lock()
		egresses.Items = oldItems
		egresses.mu.Unlock()
	})

	// 请求记录落地到临时文件
	reqLog.mu.Lock()
	oldPath, oldItems2, oldNext, oldLines := reqLog.path, reqLog.items, reqLog.next, reqLog.lines
	reqLog.mu.Unlock()
	t.Cleanup(func() {
		reqLog.mu.Lock()
		reqLog.path, reqLog.items, reqLog.next, reqLog.lines = oldPath, oldItems2, oldNext, oldLines
		reqLog.mu.Unlock()
	})
	reqLog.load(filepath.Join(t.TempDir(), "requests.jsonl"))

	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(io.MultiWriter(&logBuf, oldOut))
	t.Cleanup(func() { log.SetOutput(oldOut) })

	h := logged("media", func(w http.ResponseWriter, r *http.Request) {
		if _, err := resolveCred(r, false, false, ""); err != nil {
			t.Errorf("选号失败: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	})
	body := `{"model":"gpt-image-2","prompt":"把背景改成蓝色","image":["https://a/b.png"]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body))
	req.RemoteAddr = "198.51.100.23:54321"
	h(httptest.NewRecorder(), req)

	reqLog.mu.Lock()
	if len(reqLog.items) == 0 {
		reqLog.mu.Unlock()
		t.Fatal("请求记录没落盘")
	}
	rec := reqLog.items[len(reqLog.items)-1]
	reqLog.mu.Unlock()

	if rec.Kind != "图生图" {
		t.Fatalf("类型应为图生图,得到 %q", rec.Kind)
	}
	if rec.IP != "198.51.100.23" {
		t.Fatalf("入站 IP 应记调用方地址,得到 %q", rec.IP)
	}
	if rec.Egress != "eg1" || rec.ExitIP != "203.0.113.7" {
		t.Fatalf("出站应记出口与公网 IP,得到 egress=%q exit_ip=%q", rec.Egress, rec.ExitIP)
	}
	// 出口线路与探测时间一起落库:只记一个 IP,过两天就分不清它是不是探针当年的值。
	if rec.EgressProxy != "http://redacted@127.0.0.1:28080" {
		t.Fatalf("出口代理地址应脱敏后记录,得到 %q", rec.EgressProxy)
	}
	if rec.ExitChecked != 1730000000000 {
		t.Fatalf("出口 IP 探测时间应为毫秒时间戳,得到 %d", rec.ExitChecked)
	}
	if rec.IPSrc != "remote" {
		t.Fatalf("没有 XFF 时来源应记 remote,得到 %q", rec.IPSrc)
	}

	line := logBuf.String()
	for _, want := range []string{"[图生图]", "入站=198.51.100.23", "出站=eg1(203.0.113.7)", "账号=a"} {
		if !strings.Contains(line, want) {
			t.Fatalf("运行日志应包含 %q,实际: %s", want, line)
		}
	}
}

// 经反代进来:XFF 第一跳是调用方,整条链留在 ip_chain;多跳时日志要标出来。
func TestLoggedIPChainAcrossProxy(t *testing.T) {
	var got *reqRecord
	h := logged("web", func(w http.ResponseWriter, r *http.Request) {
		got = recOf(r)
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/web/tts", strings.NewReader(`{"text":"hi"}`))
	req.RemoteAddr = "10.0.0.2:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.23, 10.0.0.2, 172.16.0.9")
	h(httptest.NewRecorder(), req)

	if got == nil {
		t.Fatal("中间件没把记录放进 context")
	}
	if got.IP != "198.51.100.23" || got.IPSrc != "xff" {
		t.Fatalf("入站应取 XFF 第一跳并标明来源,得到 ip=%q src=%q", got.IP, got.IPSrc)
	}
	if got.IPChain != "198.51.100.23, 10.0.0.2, 172.16.0.9" {
		t.Fatalf("完整转发链应原样保留,得到 %q", got.IPChain)
	}

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	logRequest(got)
	if out := buf.String(); !strings.Contains(out, "入站=198.51.100.23(xff 3 跳)") {
		t.Fatalf("多跳应在日志里标出跳数,实际: %s", out)
	}
}

// 三种「没走代理」的原因必须能分开:命中缓存根本没出站、没绑出口是直连、绑了出口但还没探到 IP。
func TestLogRequestDistinguishesNoEgressCases(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	logRequest(&reqRecord{Kind: "语音合成", Ep: "web", Status: 200, Cache: true, Egress: "eg1", ExitIP: "203.0.113.7"})
	logRequest(&reqRecord{Kind: "文生图", Ep: "media", Status: 200, Egress: "eg1"})
	logRequest(&reqRecord{Kind: "文生图", Ep: "media", Status: 200})

	out := buf.String()
	for _, want := range []string{"出站=未出站(缓存)", "出站=eg1(IP 未探到)", "出站=直连"} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志应包含 %q,实际: %s", want, out)
		}
	}
}

// 未绑定出口:日志写"直连",不能凭空编一个出口 IP。
func TestLogRequestDirectWhenNoEgress(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	logRequest(&reqRecord{Kind: "文生图", Ep: "media", Status: 200, Ms: 12, IP: "198.51.100.9", Model: "gpt-image-2"})
	out := buf.String()
	if !strings.Contains(out, "出站=直连") {
		t.Fatalf("未绑出口应写直连,实际: %s", out)
	}
	if strings.Contains(out, "203.0.113.7") {
		t.Fatalf("不该出现别的出口 IP: %s", out)
	}
}

// 失败请求要带状态与错误原因,方便直接 grep。
func TestLogRequestFailureCarriesError(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	logRequest(&reqRecord{Kind: "图生图", Ep: "media", Status: 429, Ms: 3, IP: "198.51.100.9", Err: "RATE_LIMITED: slow down"})
	out := buf.String()
	if !strings.Contains(out, "失败 429") || !strings.Contains(out, "错误=RATE_LIMITED") {
		t.Fatalf("失败行应带状态与错误,实际: %s", out)
	}
}

// REQUEST_LOG_LINE=0:逐条请求日志可以关掉(其它日志不受影响)。
func TestLogRequestCanBeDisabled(t *testing.T) {
	t.Setenv("REQUEST_LOG_LINE", "0")
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	logRequest(&reqRecord{Kind: "文生图", Ep: "media", Status: 200})
	if buf.Len() != 0 {
		t.Fatalf("关掉后不该输出,实际: %s", buf.String())
	}
}

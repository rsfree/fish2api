package main

// 身份（Identity）：一个账号固定的设备身份。
//
// P0 实测（2026-12-01）给出的硬约束：
//   - token 不绑 IP，可以跨出口用；
//   - 登录能不能过 reCAPTCHA，取决于「浏览器身份是否连续」，而不是 IP：
//     冷 profile + 新 IP 必 400；把原 profile 原样迁到新 IP，登录 200、TTS 200。
//
// 所以这里把身份拆成两层：
//   - 本体：`browser-profile/<账号>`，登录态、cookie、历史都在里面，迁移时必须原样搬；
//   - 外壳：UA、client hints、platform、viewport、时区、语言、WebGL、硬件参数。
//     外壳必须内部自洽，并且和出口 IP 的地理位置一致；生成一次就固定，不逐请求随机。
//
// 反模式：给每个账号随机一套罕见指纹。越独特越容易被单独记住；这里从少量
// 真实桌面模板里按账号哈希取一套，保证「稳定 + 常见 + 自洽」。
import (
	"context"
	"fmt"
	"hash/fnv"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// Identity 是账号的设备外壳。JSON 落盘在 accounts.json 的账号对象里，
// 一旦生成就不再变化；换出口只允许调整地理字段（时区/语言）。
type Identity struct {
	ID             string  `json:"id"`
	Platform       string  `json:"platform"`     // Windows / macOS
	NavPlatform    string  `json:"nav_platform"` // Win32 / MacIntel
	PlatformVer    string  `json:"platform_ver"` // client hints 的 platformVersion
	Arch           string  `json:"arch"`         // x86 / arm
	UA             string  `json:"ua"`
	UAMajor        string  `json:"ua_major"`
	AcceptLanguage string  `json:"accept_language"`
	Timezone       string  `json:"timezone"`
	Locale         string  `json:"locale"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	DPR            float64 `json:"dpr"`
	Cores          int     `json:"cores"`
	Memory         int     `json:"memory"`
	WebGLVendor    string  `json:"webgl_vendor"`
	WebGLRenderer  string  `json:"webgl_renderer"`
}

var chromeVersionRe = regexp.MustCompile(`(\d+\.\d+\.\d+\.\d+)`)

var (
	chromeVerOnce sync.Once
	chromeVerFull string
)

// installedChromeVersion 读一次真实浏览器版本并缓存；读不到就退回编译期常量。
// 身份里的 UA 版本必须和容器里跑的 Chrome 一致，否则「请求头说 136、页面报 158」
// 本身就是一条矛盾指纹（P0 探针日志里就抓到过）。
func installedChromeVersion() string {
	chromeVerOnce.Do(func() {
		chromeVerFull = chromeBuild
		if browserBin == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, browserBin, "--version").Output()
		if err != nil {
			return
		}
		if m := chromeVersionRe.FindStringSubmatch(string(out)); len(m) == 2 {
			chromeVerFull = m[1]
		}
	})
	return chromeVerFull
}

func uaMajorOf(full string) string {
	if i := strings.IndexByte(full, '.'); i > 0 {
		return full[:i]
	}
	return full
}

// egressGeo 从出口配置推地理身份。出口是 San Jose 就只能是美西时区 + en-US；
// 出口和时区打架比「没有身份」更容易被风控记住。
func egressGeo(eg *Egress) (timezone, locale string) {
	if eg == nil {
		return "", ""
	}
	timezone = strings.TrimSpace(eg.Timezone)
	locale = strings.TrimSpace(eg.Locale)
	if timezone != "" && locale != "" {
		return timezone, locale
	}
	region := strings.ToLower(strings.TrimSpace(eg.Region))
	switch {
	case strings.HasPrefix(region, "us-ca"), strings.HasPrefix(region, "us-west"),
		strings.Contains(region, "san jose"), strings.Contains(region, "los angeles"):
		return "America/Los_Angeles", "en-US"
	case strings.HasPrefix(region, "us-ny"), strings.HasPrefix(region, "us-east"):
		return "America/New_York", "en-US"
	case strings.HasPrefix(region, "jp"), strings.Contains(region, "tokyo"):
		return "Asia/Tokyo", "ja-JP"
	case strings.HasPrefix(region, "hk"), strings.Contains(region, "hong kong"):
		return "Asia/Hong_Kong", "zh-HK"
	case strings.HasPrefix(region, "sg"), strings.Contains(region, "singapore"):
		return "Asia/Singapore", "en-SG"
	case strings.HasPrefix(region, "gb"), strings.HasPrefix(region, "uk"):
		return "Europe/London", "en-GB"
	default:
		return "America/Los_Angeles", "en-US"
	}
}

func acceptLanguageOf(locale string) string {
	switch strings.ToLower(locale) {
	case "en-us", "":
		return "en-US,en;q=0.9"
	case "ja-jp":
		return "ja-JP,ja;q=0.9,en;q=0.8"
	case "zh-hk":
		return "zh-HK,zh;q=0.9,en;q=0.8"
	case "en-gb":
		return "en-GB,en;q=0.9"
	case "en-sg":
		return "en-SG,en;q=0.9"
	default:
		base := locale
		if i := strings.IndexByte(base, '-'); i > 0 {
			base = base[:i]
		}
		return locale + "," + base + ";q=0.9,en;q=0.8"
	}
}

func fnv64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// newIdentity 按账号名确定性地生成一套桌面身份。同一个名字永远得到同一套参数；
// 平台/机型只是从常见模板里取，不做无上限随机。
func newIdentity(name string, eg *Egress) *Identity {
	seed := fnv64(name)
	full := installedChromeVersion()
	major := uaMajorOf(full)
	tz, locale := egressGeo(eg)

	id := &Identity{
		Timezone:       tz,
		Locale:         locale,
		AcceptLanguage: acceptLanguageOf(locale),
		UAMajor:        major,
	}
	if seed%10 < 3 { // 约三成 macOS，其余 Windows；常见度比独特性重要
		id.Platform = "macOS"
		id.NavPlatform = "MacIntel"
		id.PlatformVer = "15.3.0"
		id.Arch = "arm"
		id.UA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + full + " Safari/537.36"
		renderers := []string{
			"ANGLE (Apple, Apple M1, OpenGL 4.1 Metal - 88)",
			"ANGLE (Apple, Apple M2, OpenGL 4.1 Metal - 88)",
			"ANGLE (Apple, Apple M3, OpenGL 4.1 Metal - 88)",
		}
		id.WebGLVendor = "Google Inc. (Apple)"
		id.WebGLRenderer = renderers[seed%uint64(len(renderers))]
	} else {
		id.Platform = "Windows"
		id.NavPlatform = "Win32"
		id.PlatformVer = "15.0.0"
		id.Arch = "x86"
		id.UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + full + " Safari/537.36"
		renderers := []string{
			"ANGLE (NVIDIA, NVIDIA GeForce RTX 3060 Direct3D11 vs_5_0 ps_5_0, D3D11)",
			"ANGLE (NVIDIA, NVIDIA GeForce GTX 1660 SUPER Direct3D11 vs_5_0 ps_5_0, D3D11)",
			"ANGLE (Intel, Intel(R) UHD Graphics 630 Direct3D11 vs_5_0 ps_5_0, D3D11)",
			"ANGLE (AMD, AMD Radeon RX 6600 Direct3D11 vs_5_0 ps_5_0, D3D11)",
		}
		id.WebGLVendor = "Google Inc. (NVIDIA)"
		if strings.Contains(renderers[seed%uint64(len(renderers))], "Intel") {
			id.WebGLVendor = "Google Inc. (Intel)"
		} else if strings.Contains(renderers[seed%uint64(len(renderers))], "AMD") {
			id.WebGLVendor = "Google Inc. (AMD)"
		}
		id.WebGLRenderer = renderers[seed%uint64(len(renderers))]
	}
	viewports := [][2]int{{1440, 900}, {1512, 982}, {1920, 1080}, {1536, 864}}
	vp := viewports[(seed>>4)%uint64(len(viewports))]
	id.Width, id.Height = vp[0], vp[1]
	id.DPR = 1
	if (seed>>7)%2 == 0 {
		id.DPR = 2
	}
	cores := []int{8, 12, 16}
	id.Cores = cores[(seed>>9)%uint64(len(cores))]
	mem := []int{8, 16}
	id.Memory = mem[(seed>>11)%uint64(len(mem))]
	id.ID = fmt.Sprintf("id-%08x", seed&0xffffffff)
	return id
}

// refreshGeolocation 换出口时只改地理字段，设备本体（UA/机型/WebGL）保持不变。
func (id *Identity) refreshGeolocation(eg *Egress) {
	if id == nil {
		return
	}
	tz, locale := egressGeo(eg)
	if tz != "" {
		id.Timezone = tz
	}
	if locale != "" {
		id.Locale = locale
		id.AcceptLanguage = acceptLanguageOf(locale)
	}
}

// brandsHeader 与浏览器 CDP 里注入的 brands 必须同源，否则请求头和页面互相打架。
func (id *Identity) brandsHeader() string {
	major := id.UAMajor
	if major == "" {
		major = chromeMajor
	}
	return `"Chromium";v="` + major + `", "Google Chrome";v="` + major + `", "Not?A_Brand";v="24"`
}

// headers 返回该身份在 HTTP 请求上应带的头。与浏览器侧使用同一组值。
func (id *Identity) headers() map[string]string {
	if id == nil {
		return nil
	}
	return map[string]string{
		"User-Agent":         id.UA,
		"Accept-Language":    id.AcceptLanguage,
		"sec-ch-ua":          id.brandsHeader(),
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"` + id.Platform + `"`,
	}
}

// validateIdentity 检查一套身份内部是否自洽。绑定出口、面板保存、测试都用它。
func validateIdentity(id *Identity, eg *Egress) error {
	if id == nil {
		return nil
	}
	if id.UA == "" || id.UAMajor == "" {
		return fmt.Errorf("身份 %s 缺少 UA", id.ID)
	}
	if !strings.Contains(id.UA, "Chrome/"+id.UAMajor+".") {
		return fmt.Errorf("身份 %s 的 UA 版本与 ua_major 不一致", id.ID)
	}
	switch id.Platform {
	case "Windows":
		if !strings.Contains(id.UA, "Windows NT") || id.NavPlatform != "Win32" {
			return fmt.Errorf("身份 %s 自称 Windows，但 UA/navigator.platform 不一致", id.ID)
		}
	case "macOS":
		if !strings.Contains(id.UA, "Macintosh") || id.NavPlatform != "MacIntel" {
			return fmt.Errorf("身份 %s 自称 macOS，但 UA/navigator.platform 不一致", id.ID)
		}
	default:
		return fmt.Errorf("身份 %s 的平台 %q 不在模板范围内", id.ID, id.Platform)
	}
	if id.Timezone == "" || id.Locale == "" {
		return fmt.Errorf("身份 %s 缺少时区/语言", id.ID)
	}
	if eg != nil {
		wantTZ, wantLoc := egressGeo(eg)
		if wantTZ != "" && id.Timezone != wantTZ {
			return fmt.Errorf("身份 %s 的时区 %s 与出口 %s 的 %s 不一致", id.ID, id.Timezone, eg.ID, wantTZ)
		}
		if wantLoc != "" && !strings.EqualFold(id.Locale, wantLoc) {
			return fmt.Errorf("身份 %s 的语言 %s 与出口 %s 的 %s 不一致", id.ID, id.Locale, eg.ID, wantLoc)
		}
	}
	if id.Width < 1280 || id.Height < 720 || id.DPR <= 0 {
		return fmt.Errorf("身份 %s 的视口参数不合法", id.ID)
	}
	if id.Cores <= 0 || id.Memory <= 0 {
		return fmt.Errorf("身份 %s 的硬件参数不合法", id.ID)
	}
	return nil
}

// fingerprintJS 在页面脚本执行前注入：platform / 语言 / 硬件 / WebGL。
// 只覆写会在真实桌面 Chrome 上产生差异的项，不碰 reCAPTCHA 自身。
func (id *Identity) fingerprintJS() string {
	langs := `['` + id.Locale + `', '` + langBase(id.Locale) + `']`
	return fmt.Sprintf(`(() => {
  const define = (obj, key, getter) => { try { Object.defineProperty(obj, key, {get: getter, configurable: true}); } catch (e) {} };
  define(navigator, 'platform', () => %q);
  define(navigator, 'languages', () => %s);
  define(navigator, 'hardwareConcurrency', () => %d);
  define(navigator, 'deviceMemory', () => %d);
  define(navigator, 'plugins', () => [1, 2, 3, 4, 5]);
  define(navigator, 'mimeTypes', () => [1, 2]);
  if (!window.chrome) window.chrome = { runtime: {}, loadTimes: () => {}, csi: () => {} };
  const patch = (proto) => {
    if (!proto || !proto.getParameter) return;
    const orig = proto.getParameter;
    proto.getParameter = function (p) {
      if (p === 37445 || p === 7936) return %q;
      if (p === 37446 || p === 7937) return %q;
      return orig.apply(this, [p]);
    };
  };
  patch(window.WebGLRenderingContext && WebGLRenderingContext.prototype);
  patch(window.WebGL2RenderingContext && WebGL2RenderingContext.prototype);
})();`, id.NavPlatform, langs, id.Cores, id.Memory, id.WebGLVendor, id.WebGLRenderer)
}

func langBase(locale string) string {
	if i := strings.IndexByte(locale, '-'); i > 0 {
		return locale[:i]
	}
	return locale
}

// identityOf 取某个凭证绑定的身份；未绑定返回 nil，调用方退回旧的全局指纹。
func identityOf(cred *WebCred) *Identity {
	if cred == nil {
		return nil
	}
	if cred.Identity != nil {
		return cred.Identity
	}
	if cred.Account != nil {
		return cred.Account.Identity
	}
	return nil
}

// egressOf 取某个凭证绑定的出口；未绑定返回 nil。
func egressOf(cred *WebCred) *Egress {
	if cred == nil {
		return nil
	}
	id := cred.EgressID
	if id == "" && cred.Account != nil {
		id = cred.Account.EgressID
	}
	if id == "" {
		return nil
	}
	return egresses.Get(id)
}

// identityDigest 给请求记录/面板用的短描述，不含任何可反推的随机种子。
func identityDigest(id *Identity) string {
	if id == nil {
		return ""
	}
	return fmt.Sprintf("%s/%s/%s", id.Platform, id.UAMajor, id.Timezone)
}

// fullVersionOf 从 UA 里取完整版本号，给 client hints 的 FullVersion 用。
func fullVersionOf(ua string) string {
	if m := chromeVersionRe.FindStringSubmatch(ua); len(m) == 2 {
		return m[1]
	}
	return installedChromeVersion()
}

// applyIdentity 把身份外壳注入浏览器：时区、语言、视口、UA/client hints，以及
// 新文档执行前的 JS 补丁（platform / 硬件 / WebGL）。必须在导航之前调用。
func applyIdentity(page *rod.Page, id *Identity) error {
	if id == nil {
		return nil
	}
	if err := (proto.EmulationSetTimezoneOverride{TimezoneID: id.Timezone}).Call(page); err != nil {
		return fmt.Errorf("设置时区失败: %w", err)
	}
	if err := (proto.EmulationSetLocaleOverride{Locale: id.Locale}).Call(page); err != nil {
		return fmt.Errorf("设置语言失败: %w", err)
	}
	w, h := id.Width, id.Height
	if err := (proto.EmulationSetDeviceMetricsOverride{
		Width: w, Height: h, ScreenWidth: &w, ScreenHeight: &h,
		DeviceScaleFactor: id.DPR, Mobile: false,
	}).Call(page); err != nil {
		return fmt.Errorf("设置视口失败: %w", err)
	}
	major := id.UAMajor
	if major == "" {
		major = chromeMajor
	}
	full := fullVersionOf(id.UA)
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
		Platform:        id.Platform,
		PlatformVersion: id.PlatformVer,
		Architecture:    id.Arch,
		Mobile:          false,
	}
	if err := (proto.EmulationSetUserAgentOverride{
		UserAgent:         id.UA,
		AcceptLanguage:    id.AcceptLanguage,
		Platform:          id.NavPlatform,
		UserAgentMetadata: meta,
	}).Call(page); err != nil {
		return fmt.Errorf("覆写 UA/client hints 失败: %w", err)
	}
	if _, err := page.EvalOnNewDocument(id.fingerprintJS()); err != nil {
		return fmt.Errorf("注入身份脚本失败: %w", err)
	}
	return nil
}

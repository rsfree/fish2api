// 人机验证(reCAPTCHA Enterprise)token 的收割与缓存。
//
// 2026-10 起网页合成 POST /task 每次都必须带 recaptcha 字段(缺失 400 "Missing reCAPTCHA
// Enterprise",伪造 400 "reCAPTCHA verification failed")。网页前端的流程是在页面里跑
// grecaptcha.enterprise.execute(SITEKEY, {action:"playground"}) 拿 token 再随请求提交。
//
// 因此这里用 rod 在无头浏览器里打开一个 fish.audio 页面,执行同一段脚本收割 token。
//
// 2026-12-01 起按「身份」分桶(P0 实测):全局单 token + 单 _recaptcha profile 会把所有
// 账号的收割行为绑在同一台“设备”上,是上游做账号关联的现成入口。现在每个身份
// (账号绑定出口时生成)有独立的收割 profile、独立浏览器、独立 token 缓存,并且浏览器
// 自身也走该账号的出口;未绑定身份的账号继续共用 default 桶,保持旧行为。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const (
	recaptchaSitekey = "6LfR4RwqAAAAAEvptRw9zohw7HeDU6NCqtAnJk1i" // fish.audio 全站同一个 key
	recaptchaAction  = "playground"                               // 网页合成用的 action(前端 beta 代码里 Va("playground"))
)

// 缓存时长:官方有效期约 120s,默认保守用 100s;可用 RECAPTCHA_TTL_SECONDS 调小做测试(面板里能改,所以现读)。
func recaptchaTTL() time.Duration {
	return time.Duration(envInt("RECAPTCHA_TTL_SECONDS", 100)) * time.Second
}

// recaptchaProfile 默认(未绑定身份)收割浏览器的持久化配置目录。
// 注意(Windows 特有):Chromium 用全新配置目录首次启动时,会拿空密码试登一次 Windows 账户,
// 账户有密码就会在安全日志里记一条 4625 登录失败;结果缓存在配置目录里,之后不再试。
// 所以这里用固定目录而不是每次临时目录,把这件事限制在只发生一次;Linux/容器没有这个行为。
var recaptchaDir = filepath.Join(profileRoot, "_recaptcha")

// harvestSession 一个身份一套收割浏览器 + token 缓存。
type harvestSession struct {
	mu       sync.Mutex
	key      string
	ident    *Identity
	eg       *Egress
	browser  *rod.Browser // 常驻收割浏览器；页面坏了只换页，浏览器本身不可用才重建
	page     *rod.Page
	kill     func()
	token    string
	at       time.Time
	lastUsed atomic.Int64 // unix nano，LRU 用；不放 s.mu 里，避免巡检被收割卡住
}

var harvestPool = struct {
	mu sync.Mutex
	m  map[string]*harvestSession
}{m: map[string]*harvestSession{}}

// recaptchaToken 默认桶的旧入口，Warmup / 未绑定身份的账号继续用。
func recaptchaToken(force bool) (string, error) { return recaptchaTokenFor(nil, force) }

// recaptchaTokenFor 返回该凭证对应身份的可用 token;force=true 强制重新收割。
// token 与「身份 + 出口」绑定缓存:身份换了出口必须重建浏览器，否则页面还在旧 IP 上。
func recaptchaTokenFor(cred *WebCred, force bool) (string, error) {
	ident := identityOf(cred)
	eg := egressOf(cred)
	key := recaptchaKeyFor(cred)
	s := harvestSessionFor(key, ident, eg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed.Store(time.Now().UnixNano())
	if !force && s.token != "" && time.Since(s.at) < recaptchaTTL() {
		return s.token, nil
	}
	headed := os.Getenv("RECAPTCHA_HEADED") == "1"
	tok, err := s.harvest(headed)
	if err != nil { // 页面/浏览器可能被导航或关掉了,重建一次再试
		logf("[recaptcha] 身份 %s 收割失败,重建: %v", key, err)
		s.resetLocked()
		if tok, err = s.harvest(headed); err != nil {
			return "", err
		}
	}
	s.token, s.at = tok, time.Now()
	return tok, nil
}

// recaptchaKeyFor 收割桶的键：身份 + 出口。身份决定浏览器指纹，出口决定收割时的源 IP，
// 两者任一变化都必须重建浏览器，不能复用旧会话里的 token。
func recaptchaKeyFor(cred *WebCred) string {
	ident := identityOf(cred)
	eg := egressOf(cred)
	if ident == nil {
		return "default"
	}
	if eg == nil {
		return ident.ID
	}
	return ident.ID + "@" + eg.ID
}

func harvestSessionFor(key string, ident *Identity, eg *Egress) *harvestSession {
	harvestPool.mu.Lock()
	defer harvestPool.mu.Unlock()
	if s := harvestPool.m[key]; s != nil {
		return s
	}
	s := &harvestSession{key: key, ident: ident, eg: eg}
	s.lastUsed.Store(time.Now().UnixNano())
	harvestPool.m[key] = s
	evictHarvestLocked(key)
	return s
}

// evictHarvestLocked 控制常驻浏览器数量:14 个身份全常驻约 4~6GB,
// 小机器扛不住。默认最多 6 个,超出后关掉最久没用的;正在收割的那个不受影响,
// 被误关的那个下次请求会自己重建,只是一次冷启动。
func evictHarvestLocked(keep string) {
	maxN := envInt("RECAPTCHA_POOL_MAX", 6)
	if maxN <= 0 || len(harvestPool.m) <= maxN {
		return
	}
	type entry struct {
		k string
		t int64
	}
	var list []entry
	for k, v := range harvestPool.m {
		if k != keep {
			list = append(list, entry{k, v.lastUsed.Load()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].t < list[j].t })
	for len(harvestPool.m) > maxN && len(list) > 0 {
		victim := list[0]
		list = list[1:]
		s := harvestPool.m[victim.k]
		delete(harvestPool.m, victim.k)
		logf("[recaptcha] 收割池超过 %d 个，回收最久未用的身份 %s", maxN, victim.k)
		go s.close()
	}
}

func (s *harvestSession) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (s *harvestSession) resetLocked() {
	if s.kill != nil {
		s.kill()
		s.kill = nil
	}
	s.browser = nil
	s.page = nil
	s.token = ""
}

// harvest 在常驻页面里执行 reCAPTCHA;页面救不回来先在同一个浏览器里新开页收割,
// 浏览器本身不可用才整个重建。调用方持 s.mu。
func (s *harvestSession) harvest(headed bool) (string, error) {
	if s.page != nil {
		// 常驻页面不能挂在建页时那个 150s 硬超时 ctx 上(过期后所有复用都会失败),每次复用重新绑定到新 context。
		page := s.page.Context(context.Background())
		if info, e := page.Info(); e == nil && info != nil {
			t0 := time.Now()
			tok, err := execRecaptcha(page)
			if err == nil {
				logf("reCAPTCHA token 收割成功(%.1fs,长度 %d,身份 %s)", time.Since(t0).Seconds(), len(tok), s.key)
				return tok, nil
			}
			logf("复用收割页面失败(%.1fs,身份 %s): %v", time.Since(t0).Seconds(), s.key, err)
			// 复用页面的 grecaptcha 状态可能已失效(ready 报 Invalid listener argument):
			// 先在同一浏览器里重载收割页重试,能救回就不用重建浏览器(重建要冷启动并产生内存峰值与孤儿进程)。
			if rerr := reloadHarvestPage(page); rerr != nil {
				logf("重载收割页失败(%.1fs,身份 %s): %v", time.Since(t0).Seconds(), s.key, rerr)
			} else if tok, err = execRecaptcha(page); err == nil {
				logf("重载收割页后收割成功(%.1fs,长度 %d,身份 %s)", time.Since(t0).Seconds(), len(tok), s.key)
				return tok, nil
			} else {
				logf("重载收割页后仍失败(%.1fs,身份 %s): %v", time.Since(t0).Seconds(), s.key, err)
			}
		} else {
			logf("收割页面已不可用(身份 %s): %v", s.key, e)
		}
	}
	// 页面救不回来:先复用浏览器,在它里面开一个新页重新收割(Chrome 冷启动才是大开销)。
	if s.browser != nil {
		t0 := time.Now()
		page, tok, err := s.harvestNewPage(s.browser)
		if err == nil {
			s.replacePageLocked(page)
			logf("同浏览器重建收割页后成功(%.1fs,长度 %d,身份 %s)", time.Since(t0).Seconds(), len(tok), s.key)
			return tok, nil
		}
		logf("复用浏览器失败,将重建(%.1fs,身份 %s): %v", time.Since(t0).Seconds(), s.key, err)
	}
	s.resetLocked()
	if !hasBrowser && !downloadBrowser() {
		return "", errors.New(
			"网页合成每次都要 reCAPTCHA 人机验证,需要在无头浏览器里自动获取,但没有找到浏览器;" +
				"安装 Chrome/Edge/Chromium,或设 RECAPTCHA_ALLOW_DOWNLOAD=1 允许 rod 自动下载无头内核," +
				"或改用 API key 模式(/api/tts)")
	}
	b, cleanup, dir, err := openHarvestBrowser(s.key, s.ident, s.eg, headed)
	if err != nil {
		return "", err
	}
	page, tok, err := s.harvestNewPage(b)
	if err != nil {
		cleanup()
		removeTempHarvestDir(dir)
		return "", err
	}
	s.browser = b
	s.page = page
	s.kill = func() {
		cleanup()
		removeTempHarvestDir(dir)
	}
	return tok, nil
}

// harvestNewPage 在指定浏览器里开一个新页并完成一次收割。
// 返回的页面绑定到不会过期的 context,供后续复用;调用方负责关闭旧页或整个浏览器。
func (s *harvestSession) harvestNewPage(b *rod.Browser) (*rod.Page, string, error) {
	// 整条收割链路 150 秒硬超时:CDP 调用在浏览器抽风时可能永远不返回,必须兜住
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	// 先建空白页 → 指纹/时区/语言/出口都就位 → 再导航,页面加载时读到的必须已是目标身份。
	// 建页必须用 background 绑定的 browser:page.browser 会一直持有它,挂上 150s 超时 ctx 的话
	// 一旦 defer cancel() 或超时,之后 page.Info() 永远返回 context canceled,复用必失败。
	page, err := b.Context(context.Background()).Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, "", fmt.Errorf("创建收割页面失败: %w", err)
	}
	page = page.Context(ctx)
	if s.ident != nil {
		if err := applyIdentity(page, s.ident); err != nil {
			logf("[recaptcha] 身份 %s 注入失败(继续): %v", s.key, err)
		}
	} else {
		normalizeUA(page) // 无头 Chrome 的 UA 带 "HeadlessChrome",抹掉这个明显标记
	}

	harvestPages := []string{"https://fish.audio/robots.txt", "https://fish.audio/auth/"}
	var tok string
	var lastErr error
	for _, u := range harvestPages {
		if err := page.Navigate(u); err != nil {
			lastErr = fmt.Errorf("页面加载失败(%s): %w", u, err)
			continue
		}
		if _, err := page.Timeout(20 * time.Second).Element("body"); err != nil {
			lastErr = fmt.Errorf("页面加载失败(%s): %w", u, err)
			continue
		}
		tok, err = execRecaptcha(page)
		if err != nil {
			lastErr = fmt.Errorf("收割失败(%s): %w", u, err)
			if shot, serr := page.Screenshot(true, nil); serr == nil {
				_ = os.WriteFile(filepath.Join(profileRoot, "recaptcha-debug.png"), shot, 0o644)
			}
			continue
		}
		logf("[recaptcha] 收割页:%s(身份 %s)", u, s.key)
		break
	}
	if tok == "" {
		return nil, "", lastErr
	}
	// 常驻页面不绑定会过期的建页 ctx:之后每次复用都靠 page.Timeout 各自限时。
	return page.Context(context.Background()), tok, nil
}

// replacePageLocked 用新收割页替换旧页,并关掉旧页释放渲染进程内存。
func (s *harvestSession) replacePageLocked(page *rod.Page) {
	if old := s.page; old != nil && old.TargetID != page.TargetID {
		_ = old.Context(context.Background()).Timeout(5 * time.Second).Close()
	}
	s.page = page
}

// removeTempHarvestDir 删除一次性临时配置目录;持久化目录(含 default)保留给下次复用。
func removeTempHarvestDir(dir string) {
	if dir == "" || dir == recaptchaDir || strings.Contains(dir, string(filepath.Separator)+"_harvest"+string(filepath.Separator)) {
		return
	}
	_ = os.RemoveAll(dir)
}

// reloadHarvestPage 重新加载收割页,把页面里失效的 grecaptcha 状态刷回干净状态。
func reloadHarvestPage(page *rod.Page) error {
	if err := page.Timeout(20 * time.Second).Navigate("https://fish.audio/robots.txt"); err != nil {
		return err
	}
	if _, err := page.Timeout(20 * time.Second).Element("body"); err != nil {
		return err
	}
	return nil
}

// harvestProfileDir 每个身份一个收割配置目录。default 沿用旧的 _recaptcha，
// 保证升级后未绑定身份的账号不用重新建立收割浏览器。
func harvestProfileDir(key string) string {
	if key == "default" || key == "" {
		return recaptchaDir
	}
	return filepath.Join(profileRoot, "_harvest", unsafePath.ReplaceAllString(key, "_"))
}

// openHarvestBrowser 打开收割浏览器:优先持久化目录;目录被强杀残留的孤儿进程锁住时
// 清掉重建(丢一次空密码检查的缓存);实在不行退回一次性临时目录。
func openHarvestBrowser(key string, ident *Identity, eg *Egress, headed bool) (b *rod.Browser, cleanup func(), dir string, err error) {
	dir = harvestProfileDir(key)
	if b, cleanup, err = newBrowser(dir, !headed, true, ident, eg); err == nil {
		return b, cleanup, dir, nil
	}
	firstErr := err
	_ = os.RemoveAll(dir) // 锁也可能来自目录里的残留文件,能删多少删多少
	if b, cleanup, err = newBrowser(dir, !headed, true, ident, eg); err == nil {
		logf("recaptcha 配置目录曾被锁住(疑似强杀残留),已重建: %v", firstErr)
		return b, cleanup, dir, nil
	}
	// 最后的退路:临时目录(这次运行结束删掉,下次启动会再触发一次空密码检查)
	tmp, terr := os.MkdirTemp("", "fish-recaptcha-")
	if terr != nil {
		return nil, nil, "", firstErr
	}
	if b, cleanup, err = newBrowser(tmp, !headed, true, ident, eg); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, nil, "", err
	}
	logf("recaptcha 持久目录不可用,本次退回临时目录: %v", firstErr)
	return b, cleanup, tmp, nil
}

// normalizeUA 把无头浏览器的 User-Agent 改成正常 Chrome 的(去掉 Headless 字样),
// 降低 reCAPTCHA 风控的可见特征。浏览器内核版本号保持一致,不会出现版本撒谎的破绽。
func normalizeUA(page *rod.Page) {
	v, err := proto.BrowserGetVersion{}.Call(page)
	if err != nil {
		return
	}
	ua := strings.Replace(v.Product, "Headless", "", 1)
	_ = proto.EmulationSetUserAgentOverride{UserAgent: ua}.Call(page)
}

// execRecaptcha 在页面上下文里执行 reCAPTCHA,拆成四步各自限时 + 日志:
// reCAPTCHA 的 execute 在异常环境里可能永远不 resolve,没有超时就会把整个请求挂死。
// 用显式渲染(render=explicit + enterprise.render)而不是 render=<sitekey> 的自动渲染:
// 自动渲染在 Alpine 的 Chromium 里曾稳定出现 "Invalid site key or not loaded"(widget 未注册)。
func execRecaptcha(page *rod.Page) (string, error) {
	loaded, err := page.Timeout(15 * time.Second).Eval(`() => !!(window.grecaptcha && window.grecaptcha.enterprise)`)
	if err != nil {
		return "", fmt.Errorf("探测 grecaptcha 失败: %w", err)
	}
	if !loaded.Value.Bool() {
		logf("[recaptcha] 注入 enterprise.js")
		if _, err := page.Timeout(40 * time.Second).Eval(`async () => {
			await new Promise((res, rej) => {
				const s = document.createElement('script');
				s.src = 'https://www.recaptcha.net/recaptcha/enterprise.js?render=explicit';
				s.onload = res; s.onerror = () => rej(new Error('recaptcha script load failed'));
				document.head.appendChild(s);
			});
		}`); err != nil {
			return "", fmt.Errorf("reCAPTCHA 脚本加载失败: %w", err)
		}
	} else {
		logf("[recaptcha] grecaptcha 已存在,跳过注入")
	}
	if _, err := page.Timeout(30 * time.Second).Eval(`async () => { await grecaptcha.enterprise.ready(); }`); err != nil {
		return "", fmt.Errorf("等待 reCAPTCHA ready 失败: %w", err)
	}
	// 诊断:转储 enterprise 命名空间的形态,降级/残缺加载时一眼可见
	if dbg, derr := page.Timeout(10 * time.Second).Eval(`() => {
		const e = window.grecaptcha.enterprise;
		return {
			methods: Object.getOwnPropertyNames(e).slice(0, 30),
			clients: Object.keys((window.___grecaptcha_cfg || {}).clients || {}),
			scripts: [...document.scripts].filter(s => s.src.includes('recaptcha')).map(s => s.src.split('?')[0]),
			ua: navigator.userAgent,
		};
	}`); derr == nil {
		logf("[recaptcha] 环境诊断: methods=%v clients=%v scripts=%v ua=%s",
			dbg.Value.Get("methods").String(), dbg.Value.Get("clients").String(),
			dbg.Value.Get("scripts").String(), dbg.Value.Get("ua").String())
	}
	logf("[recaptcha] ready,等待完整 API 并渲染执行")
	// ready() 只代表引导层就位,render/execute 是 payload 异步加载后才挂上的(数据中心到
	// gstatic 可能要好几秒),必须轮询等完整 API,否则 render 直接 "not a function"。
	res, err := page.Timeout(60 * time.Second).Eval(fmt.Sprintf(`async () => {
		const SITEKEY = %q;
		for (let i = 0; i < 60; i++) {
			if (typeof grecaptcha.enterprise.render === 'function' && typeof grecaptcha.enterprise.execute === 'function') break;
			await new Promise(r => setTimeout(r, 500));
		}
		if (typeof grecaptcha.enterprise.render !== 'function') throw new Error('reCAPTCHA enterprise 完整 API 30 秒未加载完');
		let holder = document.getElementById('__fa_rc_holder');
		if (!holder) {
			holder = document.createElement('div');
			holder.id = '__fa_rc_holder';
			document.body.appendChild(holder);
		}
		if (window.__fa_rc_widget === undefined) {
			window.__fa_rc_widget = grecaptcha.enterprise.render(holder, {
				sitekey: SITEKEY,
				size: 'invisible',
				'error-callback': (e) => { window.__fa_rc_error = String(e); },
			});
		}
		if (window.__fa_rc_error) throw new Error('widget 渲染出错: ' + window.__fa_rc_error);
		return await grecaptcha.enterprise.execute(window.__fa_rc_widget, {action: %q});
	}`, recaptchaSitekey, recaptchaAction))
	if err != nil {
		return "", fmt.Errorf("reCAPTCHA execute 失败: %w", err)
	}
	token := res.Value.Str()
	if token == "" {
		return "", errors.New("reCAPTCHA 返回了空 token")
	}
	return token, nil
}

// resetRecaptcha 关闭所有收割会话(测试/退出用)。
func resetRecaptcha() {
	harvestPool.mu.Lock()
	sessions := make([]*harvestSession, 0, len(harvestPool.m))
	for _, s := range harvestPool.m {
		sessions = append(sessions, s)
	}
	harvestPool.m = map[string]*harvestSession{}
	harvestPool.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
}

// Warmup 启动预热:拉起默认收割浏览器并先取一个 token,让首个合成请求免付冷启动
// (浏览器启动 + 页面加载 + reCAPTCHA payload 加载,冷启动要 50 秒以上)。
// RECAPTCHA_KEEPWARM=1 时还会按缓存周期持续换新 token,首请求永远零等待;
// 代价是每 TTL-10s 打一次 reCAPTCHA 接口,持续跑可能引来风控关注,默认关闭(面板里能随时开关,每轮现读)。
// defaultBucketNeeded 默认桶只服务没有身份的可用账号(未绑定出口/未生成身份)。
// 全部账号都绑定了出口和身份时,预热默认桶只会白占一个常驻 Chrome(约 230MB)和一个池槽位;
// 真出现未绑定身份的账号时,它的首个请求会按需冷启动默认桶。
func defaultBucketNeeded() bool {
	for _, a := range store.Usable() {
		if a.Identity == nil && !a.Quarantine {
			return true
		}
	}
	return false
}

func Warmup() {
	if !hasBrowser && !downloadBrowser() {
		return
	}
	go func() {
		time.Sleep(2 * time.Second) // 等主服务先起稳
		if !defaultBucketNeeded() {
			logf("[recaptcha] 所有可用账号都已绑定身份,跳过默认桶预热(未绑定账号首个请求再按需冷启动)")
			return
		}
		if _, err := recaptchaToken(false); err != nil {
			logf("[recaptcha] 启动预热失败(不影响运行,首个请求会自动重试): %v", err)
			return
		}
		logf("[recaptcha] 启动预热完成,收割浏览器已常驻")
	}()
	go func() {
		for {
			time.Sleep(max(recaptchaTTL()-10*time.Second, 10*time.Second))
			if os.Getenv("RECAPTCHA_KEEPWARM") != "1" || !defaultBucketNeeded() {
				continue
			}
			if _, err := recaptchaToken(true); err != nil {
				logf("[recaptcha] keepwarm 换新失败: %v", err)
			}
		}
	}()
}

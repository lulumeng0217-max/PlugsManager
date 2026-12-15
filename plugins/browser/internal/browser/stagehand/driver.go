// Package stagehand 是 browser.Driver 的 Stagehand v4 实现。
//
// 它是整个仓库唯一 import Stagehand SDK 的地方；Manager、工具和安全策略都只依赖
// agent/browser 里的窄接口，因此以后换 Browserbase / 别的 CDP 驱动不用动上层。
package stagehand

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	sh "github.com/browserbase/stagehand/packages/sdk-go/v4"

	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

// Options 配置驱动。
type Options struct {
	Logger *slog.Logger
}

// Driver 使用 Stagehand v4 启动一个可见的本地 Chrome。
type Driver struct {
	logger *slog.Logger
}

var _ browser.Driver = (*Driver)(nil)

// wrapErr 把 SDK 的“CDP 连接已断开”归到 browser.ErrRuntimeGone。
//
// 用户手动关掉 Chrome 窗口后，SDK 会把底层 WebSocket 判死在
// ErrCDPConnectionClosed 上，之后每个调用都只会返回这个错误。
// 只有这一类错误说明“整个浏览器没了”；交给 Manager 去丢弃运行时并重新启动，
// 其余错误仍然当普通失败上报。
func wrapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sh.ErrCDPConnectionClosed) || errors.Is(err, sh.ErrCDPClientClosed) {
		return fmt.Errorf("%w: %v", browser.ErrRuntimeGone, err)
	}
	return err
}

// NewDriver 创建 Stagehand 驱动。
func NewDriver(opts Options) *Driver {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Driver{logger: logger}
}

// Launch 建立浏览器运行时。
//
// Mode=local 启动独立 Chrome；Mode=electron 只 attach 桌面壳的 Dock；
// Mode=auto（默认）宿主提供浏览器能力(在桌面壳里)就只 attach，接管失败直接报错；
// 没有宿主浏览器能力(CLI / 无壳)才用独立 Chrome。
func (d *Driver) Launch(ctx context.Context, cfg browser.LaunchConfig) (browser.Runtime, error) {
	if cfg.Generate == nil {
		return nil, errors.New("stagehand: 未配置模型回调（browser.Deps.Generate），无法启动")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "auto"
	}
	if mode != "local" {
		if cfg.Host == nil {
			if mode == "electron" {
				return nil, errors.New("stagehand: mode=electron 但宿主没有提供浏览器能力（要在桌面壳里运行，或给插件授予 browser 服务）")
			}
		} else if sess, err := cfg.Host.Session(ctx); err != nil {
			// 宿主提供了浏览器能力就说明在桌面壳里:Dock 是唯一的浏览器,
			// 不再静默回退独立 Chrome(用户看不到的第二个窗口比明确的报错更糟)。
			return nil, fmt.Errorf("stagehand: 接管桌面壳 Dock 失败: %w", err)
		} else {
			return d.launchAttached(ctx, cfg, sess)
		}
	}
	return d.launchLocal(ctx, cfg)
}

// launchLocal 启动独立 Chrome（原有行为）。
func (d *Driver) launchLocal(ctx context.Context, cfg browser.LaunchConfig) (browser.Runtime, error) {
	// Chrome 对相对 --user-data-dir 的处理是“启动但不可用”：不写 profile、
	// 不开调试端口。提前报清楚的错误，避免白等一轮超时。
	if cfg.UserDataDir != "" && !filepath.IsAbs(cfg.UserDataDir) {
		return nil, fmt.Errorf("stagehand: userDataDir 必须是绝对路径（Chrome 会忽略相对路径）: %q", cfg.UserDataDir)
	}

	launchOpts := &sh.LocalBrowserLaunchOptions{
		ExecutablePath:      cfg.ExecutablePath,
		Headless:            cfg.Headless,
		UserDataDir:         cfg.UserDataDir,
		PreserveUserDataDir: cfg.PreserveUserDataDir,
		Args:                cfg.Args,
	}
	if cfg.DownloadsDir != "" {
		launchOpts.DownloadsPath = cfg.DownloadsDir
		accept := cfg.AcceptDownloads
		launchOpts.AcceptDownloads = &accept
	}

	bs, err := sh.LaunchLocalBrowser(ctx, launchOpts)
	if err != nil {
		return nil, fmt.Errorf("stagehand: 启动 Chrome 失败（可用 executablePath 指定 Chrome/Edge，或用 headless=true 排查）: %w", err)
	}

	client, err := sh.Create(ctx, d.createOptions(cfg, bs))
	if err != nil {
		_ = bs.Close(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("stagehand: 初始化失败: %w", err)
	}

	bc, err := bs.Context()
	if err != nil {
		_ = client.Close(context.WithoutCancel(ctx))
		_ = bs.Close(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("stagehand: 取浏览器上下文失败: %w", err)
	}

	return &runtime{
		client:          client,
		browser:         bs,
		ctx:             bc,
		logger:          d.logger,
		gen:             cfg.Generate,
		maxExtractChars: cfg.MaxExtractChars,
		includeIframes:  cfg.IncludeIframes,
	}, nil
}

// launchAttached 接管桌面壳（Electron）里的 Dock 浏览器。
//
// 与本地模式的区别都集中在「页面从哪来」：
//   - 扩展归宿主管：壳里没有这个插件的扩展时，把 SDK 内嵌的那份交给宿主装进去
//     （壳拷进自己的目录、重启还在、插件卸载时按实例 id 收掉），扩展 ID 由宿主给；
//   - 新标签由壳建 WebContentsView，插件只认领 targetId；
//   - Close 只断开 SDK 客户端，绝不发 Browser.close（那会退出整个 Electron）。
func (d *Driver) launchAttached(ctx context.Context, cfg browser.LaunchConfig, sess browser.HostSession) (browser.Runtime, error) {
	extensionID := strings.TrimSpace(sess.ExtensionID)
	extensionVersion := sess.ExtensionVersion
	pluginVersion := bundledExtensionVersion()
	if extensionID == "" {
		// 宿主自己装、自己记归属；插件只把目录递过去。装完壳有自己的副本，
		// 源目录当场删掉，插件之后升级/挪动/被删都不影响已装的那份。
		id, version, err := d.publishBundledExtension(ctx, cfg.Host)
		if err != nil {
			return nil, err
		}
		extensionID, extensionVersion = id, version
		d.logger.Info("Stagehand 扩展已装进壳的扩展仓库", "extensionId", id, "version", version)
	}
	if extensionVersion != "" {
		if hint := extensionMismatch(extensionVersion, pluginVersion); hint != "" {
			// 小版本差异协议可能仍兼容，所以只告警，真正失败时再把原因拼进错误。
			d.logger.Warn("Stagehand 扩展版本不一致", "shell", extensionVersion, "plugin", pluginVersion, "hint", hint)
		}
	}
	if sess.CDPURL == "" {
		return nil, fmt.Errorf("%w: 宿主没有给出 CDP 端点", browser.ErrRuntimeGone)
	}

	cdpURL := sess.CDPURL
	// 壳里多台浏览器共用一个 CDP 端点、一个扩展 id，service worker 只能靠它所在的
	// 浏览器上下文分辨。拿这台浏览器里的一个页面当锚点（没有就让壳开一个空白标签）。
	anchor, anchorTab, err := d.anchorTarget(ctx, cfg, sess)
	if err != nil {
		return nil, err
	}
	bs, client, err := d.initAttached(ctx, cfg, cdpURL, extensionID, anchor)
	if err != nil && extensionStuck(err) {
		// 扩展里的运行时是单例：上一次初始化卡住、或上一个插件进程没关就退出了，
		// 之后每次都会立刻报错。让宿主重启扩展再试一次（同一个目录，ID 不变）。
		d.logger.Warn("Stagehand 扩展状态异常，重新加载扩展后重试", "err", err)
		next, rerr := cfg.Host.ReloadExtension(ctx, extensionID)
		if rerr != nil {
			return nil, fmt.Errorf("%w；重新加载扩展也失败了: %v", err, rerr)
		}
		if next != "" {
			extensionID = next
		}
		bs, client, err = d.initAttached(ctx, cfg, cdpURL, extensionID, anchor)
	}
	if err != nil {
		d.dropAnchor(ctx, cfg, anchorTab)
		return nil, fmt.Errorf("%w%s", withExtensionHint(err, extensionVersion, pluginVersion), describeTargets(ctx, cdpURL))
	}
	bc, err := bs.Context()
	if err != nil {
		_ = client.Close(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("stagehand: 取浏览器上下文失败: %w", err)
	}

	d.logger.Info("已接管桌面壳 Dock 浏览器", "extensionId", extensionID, "extensionVersion", extensionVersion, "cdp", cdpURL)
	return &runtime{
		client:          client,
		browser:         bs,
		ctx:             bc,
		logger:          d.logger,
		gen:             cfg.Generate,
		maxExtractChars: cfg.MaxExtractChars,
		includeIframes:  cfg.IncludeIframes,
		attach:          true,
		host:            cfg.Host,
		anchorTab:       anchorTab,
		targetToTab:     make(map[string]string),
		pinnedTabs:      make(map[string]bool),
	}, nil
}

// createOptions 是本地与 attach 共用的 Stagehand 客户端参数。
func (d *Driver) createOptions(cfg browser.LaunchConfig, bs *sh.Browser) sh.CreateOptions {
	opts := sh.CreateOptions{
		Browser:  bs,
		Generate: wrapGenerate(cfg.Generate),
		Logging: &sh.StagehandClientLoggingConfig{
			Level: sh.StagehandClientLogLevelWarn,
		},
	}
	// selfHeal 是实例级开关：回放的 Action 选择器失效时，Stagehand 重新推理
	// 一次再重试。flow 自己有 fallback.act 兜底，这条主要给 browser_act
	// 的 selector 确定性路径用（否则页面小改一次就是硬失败）。
	selfHeal := cfg.SelfHeal
	opts.SelfHeal = &selfHeal
	if cfg.DOMSettleTimeout > 0 {
		ms := int(cfg.DOMSettleTimeout / time.Millisecond)
		opts.DOMSettleTimeoutMs = &ms
	}
	return opts
}

// publishBundledExtension 把 SDK 内嵌的扩展解到临时目录，交给宿主装进壳的扩展仓库。
//
// 临时目录不承担持久化：壳会拷进它自己的 `<userData>/extensions/`，装完就能删。
// 这样插件升级、被移走、甚至删掉源码目录，都不影响已经装好的那份。
func (d *Driver) publishBundledExtension(ctx context.Context, host browser.Host) (string, string, error) {
	if host == nil {
		return "", "", errors.New("stagehand: 宿主没有提供浏览器能力，装不了扩展")
	}
	dir, err := os.MkdirTemp("", "goagent-stagehand-ext-")
	if err != nil {
		return "", "", fmt.Errorf("stagehand: 建扩展临时目录失败: %w", err)
	}
	defer os.RemoveAll(dir)
	extDir, err := extractExtensionArchive(dir)
	if err != nil {
		return "", "", err
	}
	id, version, err := host.PublishExtension(ctx, extDir)
	if err != nil {
		return "", "", fmt.Errorf("stagehand: 把扩展装进壳失败: %w", err)
	}
	return id, version, nil
}

// attachInitTimeout 限制一次接管的初始化时长。SDK 自己的上限是 60s，和工具超时一样长：
// 卡住时工具直接超时，看不到原因，扩展还会一直停在「初始化中」。这里留出重试一次的余量。
const attachInitTimeout = 20 * time.Second

// initAttached 连接壳的 CDP 并在扩展里初始化 Stagehand，整体限时 attachInitTimeout。
// anchorTarget 返回这台浏览器里一个页面的 CDP target id，供 SDK 挑对 service worker。
// 浏览器里已经有网页标签就直接用；没有就让壳开一个空白标签（返回它，接管失败时收掉）。
func (d *Driver) anchorTarget(ctx context.Context, cfg browser.LaunchConfig, sess browser.HostSession) (string, *browser.HostTab, error) {
	for _, tab := range sess.Tabs {
		if tab.TargetID != "" {
			return tab.TargetID, nil, nil
		}
	}
	tab, err := cfg.Host.OpenTab(ctx, "about:blank", "", "")
	if err != nil {
		return "", nil, fmt.Errorf("stagehand: 给这台浏览器开锚点标签失败: %w", err)
	}
	if tab.TargetID == "" {
		_ = cfg.Host.CloseTab(context.WithoutCancel(ctx), tab.ID)
		return "", nil, fmt.Errorf("stagehand: 壳没有给出锚点标签的 CDP target")
	}
	return tab.TargetID, &tab, nil
}

// dropAnchor 接管失败时收掉自己开的锚点标签；成功时它就是这台浏览器的第一个标签，留着。
func (d *Driver) dropAnchor(ctx context.Context, cfg browser.LaunchConfig, tab *browser.HostTab) {
	if tab == nil || cfg.Host == nil {
		return
	}
	if err := cfg.Host.CloseTab(context.WithoutCancel(ctx), tab.ID); err != nil {
		d.logger.Warn("收锚点标签失败", "tab", tab.ID, "err", err)
	}
}

func (d *Driver) initAttached(ctx context.Context, cfg browser.LaunchConfig, cdpURL, extensionID, pageTargetID string) (*sh.Browser, *sh.Stagehand, error) {
	initCtx, cancel := context.WithTimeout(ctx, attachInitTimeout)
	defer cancel()
	bs, err := sh.ConnectLocalBrowser(initCtx, sh.LocalBrowserConnectOptions{
		CDPURL: cdpURL, ExtensionID: extensionID, PageTargetID: pageTargetID,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("stagehand: 连接桌面壳 CDP 失败（扩展 %s）: %w", extensionID, err)
	}
	client, err := sh.Create(initCtx, d.createOptions(cfg, bs))
	if err != nil {
		if errors.Is(initCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, nil, fmt.Errorf("stagehand: 初始化超过 %s 没有完成: %w", attachInitTimeout, errInitTimeout)
		}
		return nil, nil, fmt.Errorf("stagehand: 初始化失败: %w", err)
	}
	return bs, client, nil
}

var errInitTimeout = errors.New("init timed out")

// extensionStuck 判断是不是扩展里的单例运行时卡住了（重启扩展能恢复）。
func extensionStuck(err error) bool {
	if errors.Is(err, errInitTimeout) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "initialization is already in progress") ||
		strings.Contains(msg, "instance is already initialized")
}

// describeTargets 在接管失败时列出壳里的页面目标，方便判断是哪个页面让初始化卡住。
func describeTargets(ctx context.Context, cdpURL string) string {
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cdpURL+"/json/list", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var targets []struct {
		Type  string `json:"type"`
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if json.NewDecoder(resp.Body).Decode(&targets) != nil || len(targets) == 0 {
		return ""
	}
	parts := make([]string, 0, len(targets))
	for _, t := range targets {
		parts = append(parts, fmt.Sprintf("%s %q %s", t.Type, truncate(t.Title, 40), truncate(t.URL, 80)))
	}
	return "（壳里的目标：" + strings.Join(parts, "；") + "）"
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

type runtime struct {
	client          *sh.Stagehand
	browser         *sh.Browser
	ctx             *sh.BrowserContext
	logger          *slog.Logger
	gen             browser.GenerateFunc
	maxExtractChars int
	includeIframes  bool

	// attach 表示接管的是桌面壳 Dock；页面来自壳，Close 不能关浏览器。
	attach bool
	host   browser.Host
	// anchorTab 是接管时自己为锚点开的 about:blank 标签（浏览器里本来就有页面时为空）；
	// 运行时关闭时收掉，免得每个会话都留一个空白标签。
	anchorTab *browser.HostTab

	mu          sync.Mutex
	activeID    string
	targetToTab map[string]string
	// owners 是最近一次从壳同步到的标签归属（targetId → 会话 / label）。
	owners map[string]tabOwner
	// pinnedTabs 是本运行时通过 pin 接口保护过的 Dock 标签；
	// 运行时关闭时只释放自己 pin 的，避免误伤别的会话。
	pinnedTabs map[string]bool
	newPageMu  sync.Mutex
}

var _ browser.Runtime = (*runtime)(nil)

func (r *runtime) NewPage(ctx context.Context, url string) (browser.Page, error) {
	if r.attach {
		return r.newAttachedPage(ctx, url)
	}
	var (
		p   *sh.Page
		err error
	)
	if url == "" {
		p, err = r.ctx.NewPage(ctx)
	} else {
		p, err = r.ctx.NewPage(ctx, url)
	}
	if err != nil {
		return nil, wrapErr(err)
	}
	return r.wrap(p), nil
}

// newAttachedPage 让壳开一个 Dock 标签，再在 SDK 的页面列表里认领它。
//
// targetId 是壳建 view 时认领到的 CDP target；实测 Stagehand 的 page_id 就是
// targetId，所以直接按它匹配。壳偶尔拿不到 targetId 时退回「新出现的唯一页面」。
func (r *runtime) newAttachedPage(ctx context.Context, rawURL string) (browser.Page, error) {
	r.newPageMu.Lock()
	defer r.newPageMu.Unlock()

	before := map[string]bool{}
	if pages, err := r.ctx.Pages(ctx); err == nil {
		for _, p := range pages {
			before[p.PageID()] = true
		}
	}

	url := strings.TrimSpace(rawURL)
	if url == "" {
		url = "about:blank"
	}
	tab, err := r.host.OpenTab(ctx, url, "", "")
	if err != nil {
		return nil, wrapErr(err)
	}
	r.remember(tab.TargetID, tab.ID)

	deadline := time.Now().Add(15 * time.Second)
	for {
		pages, err := r.ctx.Pages(ctx)
		if err != nil {
			return nil, wrapErr(err)
		}
		if tab.TargetID != "" {
			for _, p := range pages {
				if p.PageID() == tab.TargetID {
					// 自动化正在用这个标签：让壳的 LRU 不要休眠它。
					r.pinTab(ctx, tab.ID, true)
					r.setActive(p.PageID())
					return r.wrap(p), nil
				}
			}
		} else {
			fresh := make([]*sh.Page, 0, 1)
			for _, p := range pages {
				if !before[p.PageID()] {
					fresh = append(fresh, p)
				}
			}
			if len(fresh) == 1 {
				r.remember(fresh[0].PageID(), tab.ID)
				r.pinTab(ctx, tab.ID, true)
				r.setActive(fresh[0].PageID())
				return r.wrap(fresh[0]), nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"stagehand: Dock 标签已打开（tab=%s target=%s），但 SDK 没有看到对应的页面；"+
					"检查扩展是否加载、页面是否被策略拦截",
				tab.ID, tab.TargetID)
		}
		select {
		case <-ctx.Done():
			return nil, wrapErr(ctx.Err())
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func (r *runtime) remember(targetID, tabID string) {
	if targetID == "" || tabID == "" {
		return
	}
	r.mu.Lock()
	if r.targetToTab == nil {
		r.targetToTab = make(map[string]string)
	}
	r.targetToTab[targetID] = tabID
	r.activeID = targetID
	r.mu.Unlock()
}

func (r *runtime) setActive(targetID string) {
	r.mu.Lock()
	r.activeID = targetID
	r.mu.Unlock()
}

// pinTab 给 Dock 标签打 / 撤「自动化在用」标记。失败不影响主流程：
// 旧壳没有这个接口时，LRU 只会更保守地不动刚用过的标签。
func (r *runtime) pinTab(ctx context.Context, tabID string, pinned bool) {
	if !r.attach || r.host == nil || tabID == "" {
		return
	}
	if err := r.host.PinTab(context.WithoutCancel(ctx), tabID, pinned); err != nil {
		return
	}
	r.mu.Lock()
	if r.pinnedTabs == nil {
		r.pinnedTabs = make(map[string]bool)
	}
	if pinned {
		r.pinnedTabs[tabID] = true
	} else {
		delete(r.pinnedTabs, tabID)
	}
	r.mu.Unlock()
}

type tabOwner struct{ session, label string }

var _ browser.TabOwners = (*runtime)(nil)

// PageOwner 实现 browser.TabOwners：只在 Dock 模式下有记录。
func (r *runtime) PageOwner(pageID string) (string, string, bool) {
	if !r.attach {
		return "", "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.owners[pageID]
	return o.session, o.label, ok
}

// SetPageOwner 实现 browser.TabOwners：把归属写进壳，壳负责落盘。
func (r *runtime) SetPageOwner(ctx context.Context, pageID, session, label string) error {
	if !r.attach || r.host == nil {
		return nil
	}
	tabID := r.tabFor(pageID)
	if tabID == "" {
		return fmt.Errorf("stagehand: 页面 %s 不是 Dock 标签", pageID)
	}
	if err := r.host.LabelTab(ctx, tabID, session, label); err != nil {
		return wrapErr(err)
	}
	r.mu.Lock()
	if r.owners == nil {
		r.owners = make(map[string]tabOwner)
	}
	if session == "" {
		delete(r.owners, pageID)
	} else {
		r.owners[pageID] = tabOwner{session: session, label: label}
	}
	r.mu.Unlock()
	return nil
}

func (r *runtime) tabFor(targetID string) string {
	r.mu.Lock()
	tabID := r.targetToTab[targetID]
	r.mu.Unlock()
	if tabID != "" {
		return tabID
	}
	if r.host == nil {
		return ""
	}
	tabs, err := r.host.Tabs(context.Background())
	if err != nil {
		return ""
	}
	for _, tab := range tabs {
		if tab.TargetID == targetID {
			r.remember(targetID, tab.ID)
			return tab.ID
		}
	}
	return ""
}

func (r *runtime) wrap(p *sh.Page) browser.Page {
	return &page{
		p:               p,
		client:          r.client,
		rt:              r,
		gen:             r.gen,
		maxExtractChars: r.maxExtractChars,
		includeIframes:  r.includeIframes,
	}
}

func (r *runtime) Pages(ctx context.Context) ([]browser.Page, error) {
	pages, err := r.ctx.Pages(ctx)
	if err != nil {
		return nil, wrapErr(err)
	}
	if r.attach {
		// 只把 Dock 里的网页标签交给 Manager。Electron 的聊天 UI、顶栏、
		// 扩展 offscreen 页也在 target 列表里，不挡掉的话模型会去点应用自己。
		tabs, err := r.host.Tabs(ctx)
		if err != nil {
			return nil, wrapErr(err)
		}
		allowed := make(map[string]string, len(tabs))
		owners := make(map[string]tabOwner, len(tabs))
		for _, tab := range tabs {
			if tab.TargetID != "" {
				allowed[tab.TargetID] = tab.ID
				if tab.Owner != "" {
					owners[tab.TargetID] = tabOwner{session: tab.Owner, label: tab.Label}
				}
			}
		}
		r.mu.Lock()
		r.targetToTab = allowed
		r.owners = owners
		r.mu.Unlock()

		out := make([]browser.Page, 0, len(pages))
		for _, p := range pages {
			if _, ok := allowed[p.PageID()]; ok {
				out = append(out, r.wrap(p))
			}
		}
		return out, nil
	}
	out := make([]browser.Page, 0, len(pages))
	for _, p := range pages {
		if p == nil {
			continue
		}
		out = append(out, r.wrap(p))
	}
	return out, nil
}

func (r *runtime) ActivePage(ctx context.Context) (browser.Page, error) {
	if r.attach {
		pages, err := r.Pages(ctx)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		active := r.activeID
		r.mu.Unlock()
		for _, p := range pages {
			if p.ID() == active {
				return p, nil
			}
		}
		if len(pages) > 0 {
			return pages[0], nil
		}
		return nil, nil
	}
	p, err := r.ctx.ActivePage(ctx)
	if err != nil {
		return nil, wrapErr(err)
	}
	if p == nil {
		return nil, nil
	}
	return r.wrap(p), nil
}

func (r *runtime) SetActivePage(ctx context.Context, p browser.Page) error {
	sp, ok := p.(*page)
	if !ok {
		return errors.New("stagehand: SetActivePage 收到非本驱动的 page")
	}
	if r.attach {
		r.setActive(sp.p.PageID())
		if tabID := r.tabFor(sp.p.PageID()); tabID != "" {
			return wrapErr(r.host.ActivateTab(ctx, tabID))
		}
		return nil
	}
	return wrapErr(r.ctx.SetActivePage(ctx, sp.p))
}

// Metrics 返回 Stagehand 自己累计的模型用量。
// 关浏览器时顺手打一行，方便回答“这个会话的浏览器花了多少 token”。
func (r *runtime) Metrics(ctx context.Context) (browser.Metrics, error) {
	m, err := r.client.Metrics(ctx)
	if err != nil {
		return browser.Metrics{}, wrapErr(err)
	}
	return browser.Metrics{
		PromptTokens:      int(m.TotalPromptTokens),
		CompletionTokens:  int(m.TotalCompletionTokens),
		CachedInputTokens: int(m.TotalCachedInputTokens),
	}, nil
}

// SetDomainPolicy 在浏览器上下文层设置域名策略。
//
// 这是网络级策略（实测：allowed 列表会让不在列表里的主机上的 CSS/图片直接加载失败，
// 导航也会被拦成 chrome-error 页），因此允许列表只适合完全可信的单站场景；
// Manager 默认只用 blocked 列表。
func (r *runtime) SetDomainPolicy(ctx context.Context, allowed, blocked []string) error {
	if r.attach {
		// attach 模式共用 Electron 的浏览器进程，网络级策略会连带影响聊天 UI
		// 和扩展本身；导航层校验（Policy.Check）仍然生效，这里不动全局。
		return nil
	}
	if len(allowed) == 0 && len(blocked) == 0 {
		return wrapErr(r.ctx.SetDomainPolicy(ctx, nil))
	}
	return wrapErr(r.ctx.SetDomainPolicy(ctx, &sh.DomainPolicy{
		AllowedDomains: allowed,
		BlockedDomains: blocked,
	}))
}

func (r *runtime) Close(ctx context.Context) error {
	if r.logger != nil && r.client != nil {
		// 关闭过程本身可能已经失败，用量只是诊断信息，读不到就算了。
		if m, err := r.Metrics(context.WithoutCancel(ctx)); err == nil {
			r.logger.Info("浏览器模型用量",
				"prompt_tokens", m.PromptTokens,
				"completion_tokens", m.CompletionTokens,
				"cached_input_tokens", m.CachedInputTokens,
			)
		}
	}
	if r.attach {
		// 运行时销毁：先释放自己 pin 过的标签，之后它们可以正常参与 LRU。
		r.mu.Lock()
		pinned := make([]string, 0, len(r.pinnedTabs))
		for tabID := range r.pinnedTabs {
			pinned = append(pinned, tabID)
		}
		r.mu.Unlock()
		for _, tabID := range pinned {
			r.pinTab(ctx, tabID, false)
		}
		if r.anchorTab != nil && r.host != nil {
			if err := r.host.CloseTab(context.WithoutCancel(ctx), r.anchorTab.ID); err != nil && r.logger != nil {
				r.logger.Warn("收锚点标签失败", "tab", r.anchorTab.ID, "err", err)
			}
			r.anchorTab = nil
		}
		// 只断开 SDK 客户端。Browser.Close 会发 Browser.close，直接退出整个 Electron，
		// 标签的生命周期归壳，绝不能在插件里关浏览器。
		if r.client != nil {
			return wrapErr(r.client.Close(ctx))
		}
		return nil
	}
	var errs []error
	if r.client != nil {
		if err := r.client.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if r.browser != nil {
		if err := r.browser.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return wrapErr(errors.Join(errs...))
}

// Attached 报告这个运行时是否接管桌面壳的 Dock（Manager 用它决定关闭语义）。
func (r *runtime) Attached() bool { return r.attach }

type page struct {
	p      *sh.Page
	client *sh.Stagehand
	rt     *runtime
	gen    browser.GenerateFunc

	maxExtractChars int
	includeIframes  bool
}

var _ browser.Page = (*page)(nil)

func (p *page) ID() string { return p.p.PageID() }

func (p *page) URL(ctx context.Context) (string, error) {
	u, err := p.p.URL(ctx)
	return u, wrapErr(err)
}

func (p *page) Title(ctx context.Context) (string, error) {
	t, err := p.p.Title(ctx)
	return t, wrapErr(err)
}

func (p *page) Goto(ctx context.Context, url string) error {
	if p.rt != nil && p.rt.attach && p.rt.host != nil {
		// Dock 里的标签是壳的 WebContentsView：SDK 的 Page.Goto 在上面会卡在
		// waitForMainLoadState 直到超时（页面其实能打开）。导航交给壳，
		// 它直接 loadURL 并等加载结束；找不到对应标签再退回 SDK。
		if tabID := p.rt.tabFor(p.p.PageID()); tabID != "" {
			if err := p.rt.host.Navigate(ctx, tabID, url); err != nil {
				return wrapErr(err)
			}
			return p.checkErrorPage(ctx, url)
		}
	}
	if _, err := p.p.Goto(ctx, url, nil); err != nil {
		return wrapErr(err)
	}
	return p.checkErrorPage(ctx, url)
}

func (p *page) checkErrorPage(ctx context.Context, url string) error {
	// 域名策略拦截、DNS 失败、拒绝连接时，Chrome 会停在 chrome-error:// 错误页，
	// 而 Goto 本身不报错。补一次检查，避免把错误页当成正常页面继续点击/抽取。
	if u, err := p.p.URL(ctx); err == nil && strings.HasPrefix(strings.ToLower(u), "chrome-error://") {
		return fmt.Errorf("浏览器打不开 %s：页面停在 chrome-error（地址不可达，或被 allowedDomains / blockedDomains 拦截）", url)
	}
	return nil
}

func (p *page) Reload(ctx context.Context) error {
	_, err := p.p.Reload(ctx, nil)
	return wrapErr(err)
}

func (p *page) GoBack(ctx context.Context) error {
	_, err := p.p.GoBack(ctx, nil)
	return wrapErr(err)
}

func (p *page) GoForward(ctx context.Context) error {
	_, err := p.p.GoForward(ctx, nil)
	return wrapErr(err)
}

// scopeOptions 把作用域翻译成 SDK 的 Locator / IgnoreLocators。
//
// 文档里这是最快的省 token 手段：只快照一个容器、剔除噪声子树。
// 它同时会让这次调用跳过 Stagehand 的服务端缓存，但本地 Chrome
// 本来就没有服务端缓存（要求 Browserbase 浏览器），所以对这里没有代价。
func (p *page) scopeOptions(scope browser.Scope) (*sh.PageLocator, []*sh.PageLocator) {
	var locator *sh.PageLocator
	if within := strings.TrimSpace(scope.Within); within != "" {
		locator = p.p.Locator(browser.NormalizeSelector(within))
	}
	ignore := make([]*sh.PageLocator, 0, len(scope.Ignore))
	for _, sel := range scope.Ignore {
		if sel = strings.TrimSpace(sel); sel == "" {
			continue
		}
		ignore = append(ignore, p.p.Locator(browser.NormalizeSelector(sel)))
	}
	return locator, ignore
}

func (p *page) Act(ctx context.Context, req browser.ActRequest) (browser.ActOutcome, error) {
	// attach 模式先把标签带到前台：隐藏的 view 没有渲染帧，Stagehand 的
	// 稳定性等待 / 动画判断会卡住（截图更是会一直不返回）。
	if err := p.ensureTabActive(ctx); err != nil {
		return browser.ActOutcome{}, err
	}
	instruction := strings.TrimSpace(req.Instruction)
	opts := &sh.StagehandClientActOptions{Page: p.p}
	if len(req.Variables) > 0 {
		opts.Variables = toVariables(req.Variables)
	}
	if req.Timeout > 0 {
		// Stagehand 的 timeout 单位是毫秒（不是秒）。
		ms := float64(req.Timeout) / float64(time.Millisecond)
		opts.Timeout = &ms
	}
	opts.Locator, opts.IgnoreLocators = p.scopeOptions(req.Scope)

	res, err := p.client.Act(ctx, sh.ActInstruction(instruction), opts)
	if err == nil && res.Data.Success {
		return browser.ActOutcome{
			Success:     true,
			Message:     res.Data.Message,
			Description: res.Data.ActionDescription,
			Actions:     fromActions(res.Data.Actions),
			Usage:       fromResultUsage(res.Metadata.Usage),
			CacheStatus: string(res.Metadata.Cache.Status),
		}, nil
	}

	// Act 失败时退回「observe + 确定性执行」。模型偶尔选不出动作，
	// 但 observe 往往能给出选择器；这一步不会扩大权限（仍在用户确认之后）。
	if outcome, ok := p.actFallback(ctx, instruction, res.Data.Message, req.Scope); ok {
		return outcome, nil
	}
	if err != nil {
		return browser.ActOutcome{}, wrapErr(err)
	}
	return browser.ActOutcome{
		Success:     res.Data.Success,
		Message:     res.Data.Message,
		Description: res.Data.ActionDescription,
		Actions:     fromActions(res.Data.Actions),
		Usage:       fromResultUsage(res.Metadata.Usage),
		CacheStatus: string(res.Metadata.Cache.Status),
	}, nil
}

// actFallback 用 observe 的结果执行第一个可确定的动作。
//
// 只在结果唯一时兜底：observe 返回多个候选时，随手点第一个很容易“点了别的东西
// 却报告成功”（例如想点展开箭头，却点中整行，只是选中没有展开）。这种时候
// 把 Act 的失败原样交回模型，让它带上 selector 精确重试，比猜一个更安全。
func (p *page) actFallback(ctx context.Context, instruction, reason string, scope browser.Scope) (browser.ActOutcome, bool) {
	actions, err := p.Observe(ctx, browser.ObserveRequest{Instruction: instruction, Scope: scope})
	if err != nil {
		return browser.ActOutcome{}, false
	}
	candidates := make([]browser.ObserveAction, 0, len(actions))
	for _, a := range actions {
		if a.Selector != "" {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) != 1 {
		return browser.ActOutcome{}, false
	}
	a := candidates[0]
	if err := p.Exec(ctx, a); err != nil {
		return browser.ActOutcome{}, false
	}
	msg := "已执行：" + firstNonEmpty(a.Description, instruction)
	if reason != "" {
		msg += "（Act 未找到动作，已用 observe 结果执行）"
	}
	return browser.ActOutcome{
		Success:     true,
		Message:     msg,
		Description: a.Description,
		Actions:     actions,
	}, true
}

// Exec 直接执行 observe 给出的选择器动作，绕过 Stagehand 的动作模型。
//
// 这是 browser_observe → browser_act(selector=...) 这条确定性路径的落点：
// 模型已经拿到了具体元素，就不该再让 Stagehand 重新“理解”一遍 instruction。
func (p *page) Exec(ctx context.Context, a browser.ObserveAction) error {
	a.Selector = browser.NormalizeSelector(a.Selector)
	return p.execAction(ctx, a)
}

// ── 确定性层：flow runner 直接调用，不经过动作模型 ──────────────

// locatorOpts 把 duration 转成 SDK 的毫秒超时选项；<=0 表示用 SDK 默认值。
func locatorOpts(timeout time.Duration) []*sh.LocatorOptions {
	if timeout <= 0 {
		return nil
	}
	ms := float64(timeout) / float64(time.Millisecond)
	return []*sh.LocatorOptions{{Timeout: &ms}}
}

func clickOpts(timeout time.Duration) *sh.LocatorClickOptions {
	if timeout <= 0 {
		return nil
	}
	ms := float64(timeout) / float64(time.Millisecond)
	return &sh.LocatorClickOptions{Timeout: &ms}
}

func typeOpts(timeout time.Duration) *sh.LocatorTypeOptions {
	if timeout <= 0 {
		return nil
	}
	ms := float64(timeout) / float64(time.Millisecond)
	return &sh.LocatorTypeOptions{Timeout: &ms}
}

// 确定性层同样要经过 wrapErr：用户中途关掉 Chrome 时，它返回的是同一个
// “CDP 连接已关闭”，只有包成 ErrRuntimeGone，Manager 才会丢弃运行时重启。
func (p *page) Click(ctx context.Context, selector string, timeout time.Duration) error {
	return wrapErr(p.p.Locator(browser.NormalizeSelector(selector)).Click(ctx, clickOpts(timeout)))
}

func (p *page) DblClick(ctx context.Context, selector string, timeout time.Duration) error {
	opts := clickOpts(timeout)
	if opts == nil {
		opts = &sh.LocatorClickOptions{}
	}
	count := 2
	opts.ClickCount = &count
	return wrapErr(p.p.Locator(browser.NormalizeSelector(selector)).Click(ctx, opts))
}

func (p *page) Hover(ctx context.Context, selector string, timeout time.Duration) error {
	return wrapErr(p.p.Locator(browser.NormalizeSelector(selector)).Hover(ctx, locatorOpts(timeout)...))
}

func (p *page) Fill(ctx context.Context, selector, value string, timeout time.Duration) error {
	return wrapErr(p.p.Locator(browser.NormalizeSelector(selector)).Fill(ctx, value, locatorOpts(timeout)...))
}

func (p *page) Type(ctx context.Context, selector, text string, timeout time.Duration) error {
	return wrapErr(p.p.Locator(browser.NormalizeSelector(selector)).Type(ctx, text, typeOpts(timeout)))
}

func (p *page) Press(ctx context.Context, selector, key string, timeout time.Duration) error {
	// SDK 没有 locator.press；先用 JS 聚焦目标（不点击，避免触发副作用），再发按键。
	if strings.TrimSpace(selector) != "" {
		selJSON, _ := json.Marshal(browser.NormalizeSelector(selector))
		expr := fmt.Sprintf(`(() => { const el = %s; if (el) el.focus(); return !!el; })()`, selectorExpr(selJSON))
		if _, err := p.p.Evaluate(ctx, expr); err != nil {
			return wrapErr(err)
		}
	}
	return p.p.KeyPress(ctx, key, nil)
}

func (p *page) Select(ctx context.Context, selector string, values []string, timeout time.Duration) error {
	_, err := p.p.Locator(browser.NormalizeSelector(selector)).SelectOption(ctx, sh.StringList(values), locatorOpts(timeout)...)
	return wrapErr(err)
}

// WaitFor 等待选择器进入指定状态。
//
// SDK 的超时不是错误：Page.WaitForSelector 超时返回 (false, nil)。这里必须把
// matched=false 翻成错误，否则 flow 的 waitfor 步骤会在条件没满足时报告成功。
func (p *page) WaitFor(ctx context.Context, selector, state string, timeout time.Duration) error {
	opts := &sh.PageWaitForSelectorOptions{}
	if timeout > 0 {
		ms := int(timeout / time.Millisecond)
		opts.Timeout = &ms
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "visible":
		v := sh.PageWaitForSelectorOptionsStateVisible
		opts.State = &v
	case "attached":
		v := sh.PageWaitForSelectorOptionsStateAttached
		opts.State = &v
	case "hidden":
		v := sh.PageWaitForSelectorOptionsStateHidden
		opts.State = &v
	case "detached":
		v := sh.PageWaitForSelectorOptionsStateDetached
		opts.State = &v
	default:
		return fmt.Errorf("waitFor: 不支持的状态 %q（visible/attached/hidden/detached）", state)
	}
	matched, err := p.p.WaitForSelector(ctx, browser.NormalizeSelector(selector), opts)
	if err != nil {
		return wrapErr(err)
	}
	if !matched {
		waited := ""
		if timeout > 0 {
			waited = "，" + timeout.String()
		}
		return fmt.Errorf("waitFor: 等待 %s 进入 %q 超时%s", selector, firstNonEmpty(state, "visible"), waited)
	}
	return nil
}

func (p *page) Count(ctx context.Context, selector string, timeout time.Duration) (int, error) {
	n, err := p.p.Locator(browser.NormalizeSelector(selector)).Count(ctx, locatorOpts(timeout)...)
	return n, wrapErr(err)
}

func (p *page) IsVisible(ctx context.Context, selector string, timeout time.Duration) (bool, error) {
	v, err := p.p.Locator(browser.NormalizeSelector(selector)).IsVisible(ctx, locatorOpts(timeout)...)
	return v, wrapErr(err)
}

func (p *page) InnerText(ctx context.Context, selector string, timeout time.Duration) (string, error) {
	t, err := p.p.Locator(browser.NormalizeSelector(selector)).InnerText(ctx, locatorOpts(timeout)...)
	return t, wrapErr(err)
}

// InnerTexts 读取所有匹配元素的文本。
//
// 逐个 Nth().InnerText() 会产生 N 次 CDP 往返，几百行的列表就是几百倍延迟；
// 这里先用一次 Evaluate 取全部文本。Locator 会自动穿透 shadow DOM，而
// querySelectorAll 不会，所以数量对不上（或 text= 选择器）时退回逐个读取，
// 保证结果和 Locator 语义一致。
func (p *page) InnerTexts(ctx context.Context, selector string, timeout time.Duration) ([]string, error) {
	sel := browser.NormalizeSelector(selector)
	base := p.p.Locator(sel)
	n, err := base.Count(ctx, locatorOpts(timeout)...)
	if err != nil {
		return nil, wrapErr(err)
	}
	if n > 2000 {
		n = 2000
	}
	if n == 0 {
		return nil, nil
	}
	if !strings.HasPrefix(strings.ToLower(sel), "text=") {
		if texts, ok := p.innerTextsBulk(ctx, sel, n); ok {
			return texts, nil
		}
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		loc, err := base.Nth(i)
		if err != nil {
			return nil, wrapErr(err)
		}
		text, err := loc.InnerText(ctx, locatorOpts(timeout)...)
		if err != nil {
			return nil, wrapErr(err)
		}
		out = append(out, text)
	}
	return out, nil
}

// innerTextsBulk 一次取回全部匹配元素的 innerText；数量与 n 不一致时返回 false。
func (p *page) innerTextsBulk(ctx context.Context, selector string, n int) ([]string, bool) {
	selJSON, _ := json.Marshal(selector)
	expr := fmt.Sprintf(`(() => {
  const s = %s;
  let els = [];
  try {
    if (s.startsWith('xpath=')) {
      const r = document.evaluate(s.slice(6), document, null, XPathResult.ORDERED_NODE_SNAPSHOT_TYPE, null);
      for (let i = 0; i < r.snapshotLength; i++) els.push(r.snapshotItem(i));
    } else {
      els = Array.from(document.querySelectorAll(s));
    }
  } catch (e) { return []; }
  return els.slice(0, 2000).map(e => e ? (e.innerText || e.textContent || '') : '');
})()`, string(selJSON))
	raw, err := p.p.Evaluate(ctx, expr)
	if err != nil {
		return nil, false
	}
	var texts []string
	if err := json.Unmarshal(raw, &texts); err != nil || len(texts) != n {
		return nil, false
	}
	return texts, true
}

func (p *page) LocatorValue(ctx context.Context, selector string, timeout time.Duration) (string, error) {
	v, err := p.p.Locator(browser.NormalizeSelector(selector)).InputValue(ctx, locatorOpts(timeout)...)
	return v, wrapErr(err)
}

func (p *page) Attr(ctx context.Context, selector, name string, timeout time.Duration) (string, error) {
	// SDK 的 Locator 没有属性 getter；用页面内 JS 读，兼容 xpath= / text= / css。
	selJSON, _ := json.Marshal(browser.NormalizeSelector(selector))
	nameJSON, _ := json.Marshal(name)
	expr := fmt.Sprintf(`(() => { const el = %s; return el ? (el.getAttribute(%s) || '') : ''; })()`,
		selectorExpr(selJSON), nameJSON)
	raw, err := p.p.Evaluate(ctx, expr)
	if err != nil {
		return "", wrapErr(err)
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("attr: 解析返回值失败: %w", err)
	}
	return out, nil
}

// selectorExpr 是一段返回元素（或 null）的 JS 表达式，兼容 css / xpath= / text=。
func selectorExpr(selJSON []byte) string {
	return fmt.Sprintf(`(() => {
  const s = %s;
  try {
    if (s.startsWith('xpath=')) {
      return document.evaluate(s.slice(6), document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue;
    }
    if (s.startsWith('text=')) {
      const t = s.slice(5);
      return Array.from(document.querySelectorAll('*')).find(e => (e.textContent || '').includes(t)) || null;
    }
    return document.querySelector(s);
  } catch (e) { return null; }
})()`, string(selJSON))
}

// Replay 按顺序把记录的动作交给 Stagehand 的 ObservedAction 回放：
// 跳过推理、页面快照和 DOM settle；任意一步失败就整体失败，由调用方回落 fallback.act。
func (p *page) Replay(ctx context.Context, actions []browser.ObserveAction) error {
	if err := p.ensureTabActive(ctx); err != nil {
		return err
	}
	for _, a := range actions {
		selector := browser.NormalizeSelector(a.Selector)
		if selector == "" {
			return errors.New("replay: 动作缺少 selector")
		}
		method := strings.ToLower(strings.TrimSpace(a.Method))
		action := sh.Action{
			Selector:    selector,
			Description: a.Description,
			Arguments:   a.Arguments,
		}
		if method != "" {
			action.Method = &method
		}
		res, err := p.client.Act(ctx, sh.ObservedAction(action), &sh.StagehandClientActOptions{Page: p.p})
		if err != nil {
			return wrapErr(err)
		}
		if !res.Data.Success {
			return fmt.Errorf("replay %s %s: %s", firstNonEmpty(method, "action"), selector, firstNonEmpty(res.Data.Message, "未成功"))
		}
	}
	return nil
}

func (p *page) execAction(ctx context.Context, a browser.ObserveAction) error {
	loc := p.p.Locator(a.Selector)
	// observe 返回的 method 是 camelCase（doubleClick / scrollTo / nextChunk），
	// 记录下来的 flow 用的是下划线写法，这里统一去掉分隔符再比较，
	// 避免同一个动作因为写法不同被判成“不支持的动作”。
	switch method := strings.ToLower(actionMethodKey(a.Method)); method {
	case "click":
		return wrapErr(loc.Click(ctx, nil))
	case "doubleclick":
		count := 2
		return wrapErr(loc.Click(ctx, &sh.LocatorClickOptions{ClickCount: &count}))
	case "hover":
		return wrapErr(loc.Hover(ctx))
	case "fill":
		if len(a.Arguments) == 0 {
			return errors.New("fill 缺少参数")
		}
		return wrapErr(loc.Fill(ctx, a.Arguments[0]))
	case "type":
		if len(a.Arguments) == 0 {
			return errors.New("type 缺少参数")
		}
		return wrapErr(loc.Type(ctx, a.Arguments[0], nil))
	case "select", "selectoption", "selectoptionfromdropdown":
		if len(a.Arguments) == 0 {
			return errors.New("select 缺少参数")
		}
		_, err := loc.SelectOption(ctx, sh.StringList(a.Arguments))
		return wrapErr(err)
	case "press":
		if len(a.Arguments) == 0 {
			return errors.New("press 缺少参数")
		}
		return p.Press(ctx, a.Selector, a.Arguments[0], 0)
	case "scrollto", "scroll":
		if percent, ok := parseScrollPercent(a.Arguments); ok {
			return wrapErr(loc.ScrollTo(ctx, percent))
		}
		// 没给具体位置时把它滚进视口，而不是按 0% 滚到容器顶部。
		selJSON, _ := json.Marshal(a.Selector)
		_, err := p.p.Evaluate(ctx, fmt.Sprintf(
			`(() => { const el = %s; if (el) el.scrollIntoView({block: 'center'}); return !!el; })()`, selectorExpr(selJSON)))
		return wrapErr(err)
	case "nextchunk":
		_, err := p.p.Evaluate(ctx, "window.scrollBy(0, Math.round(window.innerHeight * 0.9))")
		return wrapErr(err)
	case "prevchunk":
		_, err := p.p.Evaluate(ctx, "window.scrollBy(0, -Math.round(window.innerHeight * 0.9))")
		return wrapErr(err)
	case "drag", "dragto", "draganddrop":
		return p.execDrag(ctx, a)
	default:
		return fmt.Errorf("不支持的动作 method: %q", a.Method)
	}
}

// execDrag 处理 drag / dragTo / dragAndDrop：
// arguments 只有一个值时当目标选择器，两个值时当落点坐标。
func (p *page) execDrag(ctx context.Context, a browser.ObserveAction) error {
	if strings.TrimSpace(a.Selector) == "" {
		return errors.New("drag 缺少起点 selector")
	}
	if len(a.Arguments) == 0 {
		return errors.New("drag 缺少落点：arguments[0] 写目标 selector，或传两个数字当落点坐标")
	}
	req := browser.DragRequest{From: a.Selector}
	if len(a.Arguments) >= 2 {
		x, errX := strconv.ParseFloat(strings.TrimSpace(a.Arguments[0]), 64)
		y, errY := strconv.ParseFloat(strings.TrimSpace(a.Arguments[1]), 64)
		if errX != nil || errY != nil {
			return fmt.Errorf("drag 落点坐标不是数字: %q, %q", a.Arguments[0], a.Arguments[1])
		}
		req.ToPoint = &browser.Point{X: x, Y: y}
	} else {
		req.To = a.Arguments[0]
	}
	return p.Drag(ctx, req)
}

// actionMethodKey 把 method 归一成比较用的键：转小写并去掉 - _ 空格，
// 让 doubleClick / double_click / double-click 落到同一个分支。
func actionMethodKey(method string) string {
	return strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(method)))
}

// parseScrollPercent 把 "50" / "50%" 转成 Stagehand 的 ScrollPercent。
func parseScrollPercent(args []string) (sh.ScrollPercent, bool) {
	if len(args) == 0 {
		return sh.ScrollPercent{}, false
	}
	raw := strings.TrimSpace(args[0])
	if raw == "" {
		return sh.ScrollPercent{}, false
	}
	if strings.HasSuffix(raw, "%") {
		if _, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(raw, "%")), 64); err != nil {
			return sh.ScrollPercent{}, false
		}
		return sh.NamedScrollPercent(raw), true
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return sh.ScrollPercent{}, false
	}
	return sh.NumericScrollPercent(v), true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (p *page) Observe(ctx context.Context, req browser.ObserveRequest) ([]browser.ObserveAction, error) {
	instruction := strings.TrimSpace(req.Instruction)
	opts := &sh.StagehandClientObserveOptions{Page: p.p}
	opts.Locator, opts.IgnoreLocators = p.scopeOptions(req.Scope)
	res, err := p.client.Observe(ctx, &instruction, opts)
	if err != nil {
		return nil, wrapErr(err)
	}
	actions := fromActions(res.Data)
	p.enrichActions(ctx, actions)
	return actions, nil
}

// enrichActions 给 observe 结果补可访问名和 disabled，帮助模型认图标按钮。
//
// 为什么值得多做一次 DOM 查询：
//   - Stagehand 的 observe 是模型调用，对无文字按钮只能写「Unlabeled … likely …」；
//   - 模型为了确认，只能 hover → extract tooltip，一个按钮两轮、十几到二十几秒；
//   - 这里每条 action 只跑一次几毫秒的 page.evaluate，零模型 token。
//
// 查询失败（iframe 内元素、页面已跳走）就跳过，不影响 observe 本身。
func (p *page) enrichActions(ctx context.Context, actions []browser.ObserveAction) {
	const maxEnrich = 60
	for i := range actions {
		if i >= maxEnrich {
			return
		}
		selector := strings.TrimSpace(actions[i].Selector)
		if selector == "" {
			continue
		}
		selJSON, err := json.Marshal(selector)
		if err != nil {
			continue
		}
		expr := fmt.Sprintf(`(() => {
  const el = %s;
  if (!el) return null;
  const text = (v) => (v == null ? '' : String(v)).replace(/\s+/g, ' ').trim();
  const name = text(el.getAttribute('aria-label')) ||
    text(el.getAttribute('title')) ||
    text(el.getAttribute('placeholder')) ||
    text(el.getAttribute('name')) ||
    text(el.innerText) ||
    text(el.textContent) ||
    text(el.value);
  const disabled = !!(el.disabled || el.getAttribute('aria-disabled') === 'true');
  return { name: name.slice(0, 160), disabled };
})()`, selectorExpr(selJSON))
		evalCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		raw, evalErr := p.p.Evaluate(evalCtx, expr)
		cancel()
		if evalErr != nil || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var info struct {
			Name     string `json:"name"`
			Disabled bool   `json:"disabled"`
		}
		if err := json.Unmarshal(raw, &info); err != nil {
			continue
		}
		if info.Name != "" {
			actions[i].Name = info.Name
		}
		actions[i].Disabled = info.Disabled
	}
}

func (p *page) Extract(ctx context.Context, req browser.ExtractRequest) (json.RawMessage, error) {
	instruction := strings.TrimSpace(req.Instruction)
	locator, ignore := p.scopeOptions(req.Scope)

	if len(req.Schema) == 0 {
		// 没给 schema 时沿用 Stagehand 自己的通用抽取。
		opts := &sh.StagehandClientExtractOptions{Page: p.p, Locator: locator, IgnoreLocators: ignore}
		if req.Visual {
			on := true
			opts.Screenshot = &on
		}
		res, err := sh.Extract[map[string]any](ctx, p.client, instruction, opts)
		if err != nil {
			return nil, wrapErr(err)
		}
		return json.Marshal(res.Data)
	}

	// 给了 schema 时由我们自己完成“页面快照 + schema 约束 + 校验修复”。
	// 这样嵌套对象、数组、required/enum 都由标准 JSON Schema 保证，
	// 不受 Go SDK 只能按 Go 类型推导 schema 的限制。
	if p.gen == nil {
		return nil, errors.New("stagehand: 抽取需要模型回调，但 Generate 未配置")
	}
	content, err := p.extractContext(ctx, req.Scope)
	if err != nil {
		return nil, wrapErr(err)
	}
	parts := []browser.GeneratePart{{Type: "text", Text: "Instruction:\n" + instruction + "\n\nPage content:\n" + content}}
	if req.Visual {
		// 视觉抽取：把当前视口一起交给模型，读图表、canvas、颜色角标这类
		// 空间树里没有的信息。截图失败不阻断抽取，退化成纯文本。
		if shot, shotErr := p.Screenshot(ctx, false); shotErr == nil && len(shot) > 0 {
			parts = append(parts, browser.GeneratePart{
				Type:       "image",
				MIMEType:   "image/png",
				DataBase64: base64.StdEncoding.EncodeToString(shot),
			})
		}
	}
	resp, err := p.gen(ctx, browser.GenerateRequest{
		System: "You extract structured data from a web page (accessibility-tree snapshot or extracted text, " +
			"plus an optional screenshot of the viewport). " +
			"Use only facts present in the provided content. Return JSON that matches the given schema exactly. " +
			"Use null for missing scalar values and omit fields only when the schema allows it.",
		Messages: []browser.GenerateMessage{{
			Role:  "user",
			Parts: parts,
		}},
		Schema:     req.Schema,
		SchemaName: "extraction",
	})
	if err != nil {
		return nil, err
	}
	if len(resp.Structured) == 0 {
		return nil, errors.New("stagehand: 抽取模型没有返回结构化 JSON")
	}
	return resp.Structured, nil
}

// extractContext 取页面可读内容。优先用 Stagehand 的可访问性树快照，
// 失败时退回 document.body.innerText。
//
// 带作用域时改用页面内脚本取子树文本：自定义 schema 的抽取不经过 SDK 的
// extract，拿不到 Locator/IgnoreLocators 选项，只能在内容侧做裁剪。
// Within 匹配不到时直接报错，而不是悄悄退回整页（否则模型会以为裁剪生效了）。
func (p *page) extractContext(ctx context.Context, scope browser.Scope) (string, error) {
	var text string
	if within := strings.TrimSpace(scope.Within); within != "" {
		scoped, err := p.scopedText(ctx, scope)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(scoped) == "" {
			return "", fmt.Errorf("stagehand: within=%q 没有匹配到可读文本（检查选择器，或用 browser_observe 确认）", within)
		}
		text = scoped
	} else if len(scope.Ignore) > 0 {
		if scoped, err := p.scopedText(ctx, scope); err == nil {
			text = scoped
		}
	}
	if strings.TrimSpace(text) == "" {
		if snap, err := p.p.Snapshot(ctx, &sh.PageSnapshotOptions{IncludeIframes: boolPtr(p.includeIframes)}); err == nil {
			text = snap.FormattedTree
		}
	}
	if strings.TrimSpace(text) == "" {
		raw, err := p.p.Evaluate(ctx, "document.body ? document.body.innerText : ''")
		if err != nil {
			return "", fmt.Errorf("stagehand: 读取页面内容失败: %w", err)
		}
		_ = json.Unmarshal(raw, &text)
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("stagehand: 页面没有可抽取的文本内容")
	}
	if max := p.maxExtractChars; max > 0 && len(text) > max {
		text = text[:max] + "\n\n[内容已截断]"
	}
	if u, err := p.p.URL(ctx); err == nil && u != "" {
		text = "URL: " + u + "\n\n" + text
	}
	return text, nil
}

// scopedText 只取作用域内的可见文本。
//
// 遍历时跳过 Ignore 命中的元素及其后代，也跳过 display:none / visibility:hidden
// 和 script/style 一类不可见内容。返回纯文本而非可访问性树：作用域化的目的就是
// 省 token，结构信息在列表/详情抽取里通常用不上。
func (p *page) scopedText(ctx context.Context, scope browser.Scope) (string, error) {
	withinJSON, _ := json.Marshal(strings.TrimSpace(scope.Within))
	ignoreJSON, _ := json.Marshal(scope.Ignore)
	expr := fmt.Sprintf(`(() => {
  const within = %s;
  const ignore = %s;
  const resolve = (s) => {
    if (!s) return [];
    try {
      if (s.startsWith('xpath=')) {
        const r = document.evaluate(s.slice(6), document, null, XPathResult.ORDERED_NODE_SNAPSHOT_TYPE, null);
        const out = [];
        for (let i = 0; i < r.snapshotLength; i++) out.push(r.snapshotItem(i));
        return out;
      }
      if (s.startsWith('text=')) {
        const t = s.slice(5);
        return Array.from(document.querySelectorAll('*')).filter(e => (e.textContent || '').includes(t));
      }
      return Array.from(document.querySelectorAll(s));
    } catch (e) { return []; }
  };
  const root = within ? resolve(within)[0] : document.body;
  if (!root) return '';
  const skip = new Set();
  for (const s of ignore) for (const el of resolve(s)) skip.add(el);
  const out = [];
  const walk = (node) => {
    if (node.nodeType === 3) {
      const t = (node.nodeValue || '').trim();
      if (t) out.push(t);
      return;
    }
    if (node.nodeType !== 1 || skip.has(node)) return;
    const tag = node.tagName;
    if (tag === 'SCRIPT' || tag === 'STYLE' || tag === 'NOSCRIPT' || tag === 'TEMPLATE') return;
    const style = window.getComputedStyle(node);
    if (style.display === 'none' || style.visibility === 'hidden') return;
    const block = !/^(inline|inline-block|contents)$/.test(style.display);
    if (block) out.push('\n');
    for (const child of node.childNodes) walk(child);
    if (node.shadowRoot) for (const child of node.shadowRoot.childNodes) walk(child);
    if (block) out.push('\n');
  };
  walk(root);
  return out.join(' ').replace(/\s*\n\s*/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
})()`, string(withinJSON), string(ignoreJSON))
	raw, err := p.p.Evaluate(ctx, expr)
	if err != nil {
		return "", wrapErr(err)
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", fmt.Errorf("stagehand: 解析作用域文本失败: %w", err)
	}
	return text, nil
}

func boolPtr(v bool) *bool { return &v }

func strPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func (p *page) Screenshot(ctx context.Context, fullPage bool) ([]byte, error) {
	// Electron 的隐藏 WebContentsView 没有可捕获的画面：CDP 的
	// Page.captureScreenshot 不是报错，而是一直不返回（实测会拖到工具超时）。
	// 所以截图前先把标签带到前台；本地 Chrome 不受影响。
	if err := p.ensureTabActive(ctx); err != nil {
		return nil, err
	}
	out, err := p.p.Screenshot(ctx, &sh.ScreenshotOptions{FullPage: &fullPage})
	return out, wrapErr(err)
}

// ensureTabActive 在 attach 模式下把页面所在的 Dock 标签切到前台。
func (p *page) ensureTabActive(ctx context.Context) error {
	if p.rt == nil || !p.rt.attach || p.rt.host == nil {
		return nil
	}
	tabID := p.rt.tabFor(p.p.PageID())
	if tabID == "" {
		return nil
	}
	return wrapErr(p.rt.host.ActivateTab(ctx, tabID))
}

// PDF 走 Chrome 打印管线导出当前文档；比整页长截图更适合做交付物。
func (p *page) PDF(ctx context.Context, opts browser.PDFOptions) ([]byte, error) {
	out, err := p.p.PDF(ctx, &sh.PagePDFOptions{
		Landscape:       &opts.Landscape,
		PrintBackground: &opts.PrintBackground,
		PageRanges:      strPtr(opts.PageRanges),
	})
	return out, wrapErr(err)
}

// WaitForLoad 等页面进入某个加载状态。
func (p *page) WaitForLoad(ctx context.Context, state string, timeout time.Duration) error {
	var st sh.LoadState
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "load":
		st = sh.LoadStateLoad
	case "domcontentloaded", "dom", "interactive":
		st = sh.LoadStateDOMContentLoaded
	case "networkidle", "idle":
		st = sh.LoadStateNetworkIdle
	default:
		return fmt.Errorf("waitForLoad: 不支持的状态 %q（load/domcontentloaded/networkidle）", state)
	}
	var ms *int
	if timeout > 0 {
		v := int(timeout / time.Millisecond)
		ms = &v
	}
	return wrapErr(p.p.WaitForLoadState(ctx, st, ms))
}

// waitPollInterval 是 WaitForFunction 在页面里重算表达式的间隔（毫秒）。
const waitPollInterval = 200

// WaitForFunction 在页面里轮询一段 JS 表达式，直到它返回真值。
//
// 轮询发生在浏览器内，导航后会自动恢复；比“固定 sleep 再截图”可靠得多。
//
// 用定时轮询而不是默认的 requestAnimationFrame：Dock 里不在栏位上显示的标签
// （flow 在后台开的标签、用户切走的标签）不出帧，rAF 永远不触发，等待只会超时。
func (p *page) WaitForFunction(ctx context.Context, expression string, timeout time.Duration) error {
	polling := sh.IntervalPolling(waitPollInterval)
	opts := &sh.PageWaitForFunctionOptions{Polling: &polling}
	if timeout > 0 {
		v := int(timeout / time.Millisecond)
		opts.Timeout = &v
	}
	_, err := p.p.WaitForFunction(ctx, strings.TrimSpace(expression), opts)
	return wrapErr(err)
}

// SetFiles 给 <input type=file> 挂上本地文件。
func (p *page) SetFiles(ctx context.Context, selector string, paths []string, timeout time.Duration) error {
	files := make([]sh.FileInput, 0, len(paths))
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		files = append(files, sh.FilePath(path))
	}
	loc := p.p.Locator(browser.NormalizeSelector(selector))
	return wrapErr(loc.SetInputFiles(ctx, files, locatorOpts(timeout)...))
}

// SetViewport 设置当前标签页的视口尺寸（CSS 像素）。
//
// 它是页级设置、会一直生效，直到再次修改或标签页关闭；响应式页面（CMS 列表在窄屏
// 会变成汉堡菜单）和“截图尺寸固定”的场景都靠它。
//
// Dock（attach）模式下视口归壳管：壳按这个尺寸布局并缩放进栏位，这里只转交给宿主，
// 不自己发 CDP 的设备尺寸覆盖（那会和壳的缩放互相打架）；deviceScaleFactor 由壳决定。
func (p *page) SetViewport(ctx context.Context, width, height int, deviceScaleFactor float64) error {
	if p.rt != nil && p.rt.attach && p.rt.host != nil {
		tabID := p.rt.tabFor(p.p.PageID())
		if tabID == "" {
			return fmt.Errorf("setViewport: 找不到页面 %s 对应的 Dock 标签", p.p.PageID())
		}
		return wrapErr(p.rt.host.SetViewport(ctx, tabID, width, height))
	}
	opts := &sh.PageSetViewportSizeOptions{}
	if deviceScaleFactor > 0 {
		v := deviceScaleFactor
		opts.DeviceScaleFactor = &v
	}
	return wrapErr(p.p.SetViewportSize(ctx, width, height, opts))
}

// Drag 在两个元素之间拖拽（可排序列表、拖拽上传区）。
//
// SDK 的 DragAndDrop 只接受坐标，所以先用 locator.centroid 把两端换算成视口坐标。
// 鼠标事件只能落在视口内，因此两端都先滚进屏幕；滚动可能把另一端挤出去，
// 这种情况直接报错让调用方先手工调整，而不是拖到一个错的位置。
func (p *page) Drag(ctx context.Context, req browser.DragRequest) error {
	from := strings.TrimSpace(req.From)
	to := strings.TrimSpace(req.To)
	if from == "" {
		return errors.New("drag: 缺少起点 selector")
	}
	if to == "" && req.ToPoint == nil {
		return errors.New("drag: 缺少落点（to 选择器或 to_x/to_y 坐标）")
	}

	start, err := p.dragPoint(ctx, from, req.Timeout)
	if err != nil {
		return err
	}
	var drop browser.Point
	if to != "" {
		if drop, err = p.dragPoint(ctx, to, req.Timeout); err != nil {
			return err
		}
	} else {
		drop = *req.ToPoint
	}

	if vp, err := p.viewportSize(ctx); err == nil && (!inViewport(start, vp) || !inViewport(drop, vp)) {
		return fmt.Errorf("drag: 两端没有同时落在视口内（起点 %.0f,%.0f 落点 %.0f,%.0f，视口 %.0f×%.0f）；先把两个元素滚到相邻位置再拖",
			start.X, start.Y, drop.X, drop.Y, vp.X, vp.Y)
	}

	opts := &sh.PageDragAndDropOptions{}
	if req.Steps > 0 {
		steps := req.Steps
		opts.Steps = &steps
	}
	return wrapErr(p.p.DragAndDrop(ctx, start.X, start.Y, drop.X, drop.Y, opts))
}

// dragPoint 把元素滚进视口后取它的中心坐标。
func (p *page) dragPoint(ctx context.Context, selector string, timeout time.Duration) (browser.Point, error) {
	if err := p.ensureVisible(ctx, selector); err != nil {
		return browser.Point{}, err
	}
	c, err := p.p.Locator(browser.NormalizeSelector(selector)).Centroid(ctx, locatorOpts(timeout)...)
	if err != nil {
		return browser.Point{}, wrapErr(err)
	}
	return browser.Point{X: c.X, Y: c.Y}, nil
}

// ensureVisible 把元素滚进视口；已经完整可见就不动（避免把另一端挤出屏幕）。
func (p *page) ensureVisible(ctx context.Context, selector string) error {
	selJSON, _ := json.Marshal(browser.NormalizeSelector(selector))
	expr := fmt.Sprintf(`(() => {
  const el = %s;
  if (!el) return 'missing';
  const r = el.getBoundingClientRect();
  const w = window.innerWidth, h = window.innerHeight;
  if (r.width > 0 && r.height > 0 && r.top >= 0 && r.left >= 0 && r.bottom <= h && r.right <= w) return 'ok';
  el.scrollIntoView({block: 'center', inline: 'center'});
  return 'scrolled';
})()`, selectorExpr(selJSON))
	raw, err := p.p.Evaluate(ctx, expr)
	if err != nil {
		return wrapErr(err)
	}
	var status string
	_ = json.Unmarshal(raw, &status)
	if status == "missing" {
		return fmt.Errorf("找不到元素 %s", selector)
	}
	return nil
}

// viewportSize 读当前视口尺寸，用来判断拖拽坐标是否落在可交互区域内。
func (p *page) viewportSize(ctx context.Context) (browser.Point, error) {
	raw, err := p.p.Evaluate(ctx, `[window.innerWidth, window.innerHeight]`)
	if err != nil {
		return browser.Point{}, wrapErr(err)
	}
	var v []float64
	if err := json.Unmarshal(raw, &v); err != nil || len(v) != 2 {
		return browser.Point{}, errors.New("读取视口尺寸失败")
	}
	return browser.Point{X: v[0], Y: v[1]}, nil
}

func inViewport(pt, vp browser.Point) bool {
	return pt.X >= 0 && pt.Y >= 0 && pt.X <= vp.X && pt.Y <= vp.Y
}

func (p *page) Close(ctx context.Context) error {
	if p.rt != nil && p.rt.attach {
		tabID := p.rt.tabFor(p.p.PageID())
		if tabID == "" {
			// 标签已经被用户关掉（或壳重启过），没有可关的东西。
			return nil
		}
		return wrapErr(p.rt.host.CloseTab(ctx, tabID))
	}
	return wrapErr(p.p.Close(ctx))
}

func toVariables(in map[string]string) sh.Variables {
	out := make(sh.Variables, len(in))
	for k, v := range in {
		out[k] = sh.PrimitiveVariable(sh.StringVariable(v))
	}
	return out
}

func fromActions(actions []sh.Action) []browser.ObserveAction {
	out := make([]browser.ObserveAction, 0, len(actions))
	for _, a := range actions {
		method := ""
		if a.Method != nil {
			method = *a.Method
		}
		out = append(out, browser.ObserveAction{
			Selector:    a.Selector,
			Description: a.Description,
			Method:      method,
			Arguments:   a.Arguments,
		})
	}
	return out
}

func fromResultUsage(u sh.StagehandResultUsage) llm.Usage {
	return llm.Usage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens,
		CacheReadTokens:  u.CachedInputTokens,
		ReasoningTokens:  u.ReasoningTokens,
	}
}

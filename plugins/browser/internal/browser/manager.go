package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

// 页表相关错误；工具层会映射成 not_found / invalid_args / internal。
var (
	ErrClosed       = errors.New("browser: manager closed")
	ErrPageNotFound = errors.New("browser: page not found")
	ErrPageClosed   = errors.New("browser: page closed")
	ErrTooManyPages = errors.New("browser: too many pages")

	// ErrInvalidSlot 表示请求的浏览器槽位不在 1..MaxBrowsers 内。
	ErrInvalidSlot = errors.New("browser: invalid slot")
	// ErrTooManyBrowsers 表示本任务已开满 MaxBrowsers 个槽位。
	ErrTooManyBrowsers = errors.New("browser: too many browsers")

	// ErrRuntimeGone 表示底层浏览器已经不存在，而不是这一次操作失败。
	// 典型场景是用户手动关掉了 Chrome 窗口：驱动会把 CDP 连接断开包装成它，
	// Manager 收到后丢弃这个运行时，下一次调用重新拉起一个浏览器，
	// 而不是一直对着死连接报 "CDP connection closed"。
	ErrRuntimeGone = errors.New("browser: runtime gone")
)

// Manager 按「任务会话 + 槽位」持有浏览器运行时，并按 page_id 管理页面。
//
// 生命周期：
//   - 第一次 browser_* 调用时才 Launch，懒启动；
//   - 同一会话的同一槽位共享一个 Chrome；不同槽位是独立进程、独立 profile；
//   - 空闲超过 IdleTimeout 自动关闭；
//   - 浏览器被用户手动关掉（或进程崩溃）时，下一次调用会自动丢弃死连接并重新 Launch；
//   - Close 关闭全部运行时。
type Manager struct {
	cfg    Config
	deps   Deps
	logger *slog.Logger
	policy *Policy
	now    func() time.Time
	// actCache 是 browser_act 自然语言动作的本地缓存；nil 表示关闭。
	// 和 flow lock 分开：flow 按 step id，act 按 instruction + 页面。
	actCache *actCache
	// host 是宿主的浏览器能力（桌面壳 Dock）；nil 表示没有壳，走独立 Chrome。
	host Host

	launchMu sync.Mutex
	mu       sync.Mutex
	runtimes map[string]*userRuntime
	// sessionSlots 记录每个会话最近使用的槽位：工具省略 page_id 时按它定位。
	sessionSlots map[string]int
	closed       bool

	stopReaper chan struct{}
	reaperDone chan struct{}

	// busy 是每台浏览器当前未释放的页面句柄数(会话 → 浏览器名):>0 = 正在操作。
	// runBusyHeartbeat 周期性把它报给壳(BusyReporter),状态一变立刻报一次。
	busy     map[string]busyEntry
	busyKick chan struct{}
	stopBusy chan struct{}
	busyDone chan struct{}
}

type busyEntry struct {
	count int
	key   string
}

const (
	busyHeartbeatInterval = 2 * time.Second
	busyHeartbeatTimeout  = 2 * time.Second
)

type userRuntime struct {
	// key 是 Chrome profile 目录（工作区 + 槽位）：同一个 profile 只能有一个 Chrome 进程，
	// 所以同一工作区的会话 / 子 Agent 共用这一个浏览器（共享登录态），标签页按会话隔离。
	key       string
	workspace string
	slot      int
	rt        Runtime
	lastUsed  time.Time
	inflight  int
	// attach 表示这个运行时接管的是桌面壳的 Dock（客户端断开不等于标签关闭）。
	attach bool

	pages map[string]*pageState
	order []string
	// active 是每个会话各自的活跃标签（会话 → page id）。
	active map[string]string
	// gate 串行化这个浏览器上的模型层动作，让 Stagehand 回调能找回调用方（见 model_gate.go）。
	gate *modelGate
}

// visibleTo 报告页面对会话是否可见：自己的标签，或还没有归属的标签（用户手动开的）。
func (ps *pageState) visibleTo(session string) bool {
	return ps.sessionID == "" || ps.sessionID == session
}

type pageState struct {
	mu    sync.Mutex
	page  Page
	label string
	// sessionID 是标签的归属会话；空 = 无归属（浏览器初始页之外、用户手动开的标签），
	// 第一个用到它的会话认领。
	sessionID string
	slot      int
	closed    bool
}

// PageHandle 是一次已加锁的页面访问。调用方必须 defer handle.Release()。
type PageHandle struct {
	ID    string
	Label string
	Slot  int

	m       *Manager
	ur      *userRuntime
	ps      *pageState
	session string
}

// Page 返回底层驱动页面；调用期间已持有该页面的锁。
// 模型层方法（Act / Observe / Extract）会先独占这个浏览器的模型 gate。
func (h *PageHandle) Page() Page {
	if h.ur == nil || h.ur.gate == nil {
		return h.ps.page
	}
	return gatedPage{Page: h.ps.page, gate: h.ur.gate}
}

// Release 解锁页面并归还运行时引用。
func (h *PageHandle) Release() {
	if h == nil || h.ps == nil {
		return
	}
	h.ps.mu.Unlock()
	if h.ur != nil {
		h.m.clearBusy(h.ur.slot)
	}
	h.m.release(h.ur)
}

// markBusy / clearBusy 维护「某台浏览器正在被操作」的句柄计数：拿到页面句柄 = 开始，
// Release = 结束。同一台可能被多个会话并发用(共享 main)，按浏览器聚合。
func (m *Manager) markBusy(slot int, session string) {
	if !m.UsesDock() {
		return
	}
	name := BrowserForSlot(slot)
	m.mu.Lock()
	entry := m.busy[name]
	entry.count++
	entry.key = session
	m.busy[name] = entry
	m.mu.Unlock()
	m.kickBusy()
}

func (m *Manager) clearBusy(slot int) {
	if !m.UsesDock() {
		return
	}
	name := BrowserForSlot(slot)
	m.mu.Lock()
	entry, ok := m.busy[name]
	if ok {
		entry.count--
		if entry.count <= 0 {
			delete(m.busy, name)
		} else {
			m.busy[name] = entry
		}
	}
	m.mu.Unlock()
	if ok {
		m.kickBusy()
	}
}

func (m *Manager) kickBusy() {
	select {
	case m.busyKick <- struct{}{}:
	default:
	}
}

// runBusyHeartbeat 把「正在操作」心跳报给壳：状态一变立刻报，之后每 2 秒续命；
// 空闲时发一次 busy=false。宿主不支持 BusyReporter 时什么也不做(退回壳的时间近似)。
func (m *Manager) runBusyHeartbeat() {
	defer close(m.busyDone)
	reporter, _ := m.deps.Host.(BusyReporter)
	reported := make(map[string]string) // browser → 最后一次上报用的会话 key
	flush := func() {
		if reporter == nil || !m.UsesDock() {
			return
		}
		active := make(map[string]busyEntry)
		m.mu.Lock()
		for name, entry := range m.busy {
			if entry.count > 0 {
				active[name] = entry
			}
		}
		m.mu.Unlock()
		for name, entry := range active {
			ctx, cancel := context.WithTimeout(context.Background(), busyHeartbeatTimeout)
			if err := reporter.ReportBusy(ctx, entry.key, name, true); err != nil {
				m.logger.Debug("浏览器操作心跳失败", "browser", name, "err", err)
			}
			cancel()
			reported[name] = entry.key
		}
		for name, key := range reported {
			if _, ok := active[name]; ok {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), busyHeartbeatTimeout)
			if err := reporter.ReportBusy(ctx, key, name, false); err != nil {
				m.logger.Debug("清除浏览器操作心跳失败", "browser", name, "err", err)
			}
			cancel()
			delete(reported, name)
		}
	}
	ticker := time.NewTicker(busyHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopBusy:
			return
		case <-m.busyKick:
			flush()
		case <-ticker.C:
			flush()
		}
	}
}

// PageInfo 是 browser_tabs(list) 的展示结构。
type PageInfo struct {
	ID     string `json:"id"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
	Label  string `json:"label,omitempty"`
	Slot   int    `json:"slot"`
	Active bool   `json:"active"`
	Closed bool   `json:"closed,omitempty"`
}

// New 创建 Manager。cfg 会先补齐默认值。
func New(cfg Config, deps Deps) (*Manager, error) {
	cfg = cfg.withDefaults()
	if !cfg.Enabled {
		return nil, errors.New("browser: disabled")
	}
	if deps.Driver == nil {
		return nil, errors.New("browser: nil driver")
	}
	// flowsDir 统一转绝对路径：默认值 "flows" 是相对进程工作目录的，工具结果里
	// 直接回填这个相对路径会让模型以为它在工作区里（实际落在 userData/flows）。
	if abs, err := filepath.Abs(cfg.FlowsDir); err == nil {
		cfg.FlowsDir = abs
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		cfg:          cfg,
		deps:         deps,
		logger:       logger,
		policy:       NewPolicy(cfg.AllowedDomains, cfg.BlockedDomains, !cfg.AllowPrivateNetworks),
		now:          time.Now,
		runtimes:     make(map[string]*userRuntime),
		sessionSlots: make(map[string]int),
		stopReaper:   make(chan struct{}),
		reaperDone:   make(chan struct{}),
		busy:         make(map[string]busyEntry),
		busyKick:     make(chan struct{}, 1),
		stopBusy:     make(chan struct{}),
		busyDone:     make(chan struct{}),
	}
	if deps.Clock != nil {
		m.now = deps.Clock
	}
	if cfg.AttachMode() == "electron" && deps.Host == nil {
		logger.Warn("browser: mode=electron 但宿主没有提供浏览器能力，所有调用都会失败（可用 mode=local 或 auto 回退）")
	}
	if cfg.ActCacheEnabled() {
		dir := strings.TrimSpace(cfg.ActCacheDir)
		if dir == "" {
			dir = filepath.Join(cfg.FlowsDir, ".cache", "act")
		}
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		m.actCache = newActCache(dir, cfg.ActCacheTTL.D(), cfg.ActCacheMaxEntries, cfg.ActCacheMinHits, logger)
	}
	if cfg.IdleTimeout > 0 {
		go m.reapIdle()
	} else {
		close(m.reaperDone)
	}
	go m.runBusyHeartbeat()
	return m, nil
}

// Config 返回补齐默认值后的配置，供组合根记录日志。
func (m *Manager) Config() Config { return m.cfg }

// UsesDock 报告浏览器是不是宿主桌面壳的 Dock：有宿主浏览器能力且没有强制 mode=local。
// 为真时页面的打开 / 列出 / 关闭由宿主内置工具负责，插件只提供页面自动化。
func (m *Manager) UsesDock() bool {
	return m.deps.Host != nil && m.cfg.AttachMode() != "local"
}

// Policy 返回 URL 策略，工具层复用同一个实例。
func (m *Manager) policyCheck(raw string) error { return m.policy.Check(raw) }

// applyDomainPolicy 把配置里的域名策略下发到浏览器上下文（网络级）。
//
// blocked 列表总是下发：它拦掉统计/广告/客服浮窗一类第三方噪声，networkidle
// 更早到、快照更干净。allowed 默认只做导航层校验，只有 EnforceAllowedDomains
// 打开时才变成网络级白名单——实测网络级策略会连带拦掉非白名单主机上的 CSS/JS/图片。
func (m *Manager) applyDomainPolicy(ctx context.Context, rt Runtime) error {
	allowed := m.policy.AllowedDomains()
	if !m.cfg.EnforceAllowedDomains {
		allowed = nil
	}
	blocked := m.policy.BlockedDomains()
	if len(allowed) == 0 && len(blocked) == 0 {
		return nil
	}
	allowedPatterns, skipped := browserPatterns(allowed)
	blockedPatterns, skippedBlocked := browserPatterns(blocked)
	skipped = append(skipped, skippedBlocked...)
	if len(skipped) > 0 {
		m.logger.Warn("这些域名浏览器级策略不认（单标签主机，如 localhost），只在导航层生效",
			"domains", skipped)
	}
	if len(allowedPatterns) == 0 && len(blockedPatterns) == 0 {
		return nil
	}
	return rt.SetDomainPolicy(ctx, allowedPatterns, blockedPatterns)
}

// browserPatterns 把域名列表转成浏览器端认识的模式。
//
// 浏览器级策略是精确主机匹配：实测 blocked=[bar.localhost] 不会拦 x.bar.localhost，
// 要覆盖子域必须写 *.bar.localhost；而单标签主机（localhost）会被直接拒绝。
// 这里把每个域展开成「域 + *.域」，与 Policy.Check 的“域及其子域”语义对齐。
func browserPatterns(domains []string) (patterns, skipped []string) {
	for _, d := range domains {
		if !strings.Contains(d, ".") {
			skipped = append(skipped, d)
			continue
		}
		patterns = append(patterns, d)
		if net.ParseIP(d) == nil {
			patterns = append(patterns, "*."+d)
		}
	}
	return patterns, skipped
}

// launchConfig 生成某个槽位的启动参数：profile 目录按任务工作区 + 槽位解析，并确保目录存在。
// gate 是这个浏览器的模型 gate：Generate 回调经它找回当前调用方。
func (m *Manager) launchConfig(scope agent.RequestScope, slot int, gate *modelGate) LaunchConfig {
	// Chrome 会照常启动，但相对 --user-data-dir 不会创建 profile，也不会监听
	// 调试端口，Stagehand 只能等到超时（报“wait for Chrome debugging port”）。
	// 工作区、profileRoot、userDataDir 都可能是相对路径，这里统一转成绝对路径。
	profileDir := absolutePath(m.cfg.ProfileDir(scope.WorkspaceDir, slot))
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		m.logger.Warn("创建浏览器 profile 目录失败", "slot", slot, "dir", profileDir, "err", err)
	}
	return LaunchConfig{
		Mode: m.cfg.AttachMode(),
		// 每个 slot 对应壳里一台独立浏览器：Host 已绑定到它，驱动照旧调 Session / OpenTab。
		Host: hostFor(m.deps.Host, slot),

		ExecutablePath:      m.cfg.ExecutablePath,
		Headless:            m.cfg.Headless,
		UserDataDir:         profileDir,
		PreserveUserDataDir: m.cfg.PreserveUserDataDir,
		DownloadsDir:        absolutePath(m.cfg.DownloadsDir),
		AcceptDownloads:     m.cfg.AcceptDownloads,
		Args:                m.cfg.Args,
		DOMSettleTimeout:    m.cfg.DOMSettleTimeout.D(),
		SelfHeal:            m.cfg.SelfHealEnabled(),
		IncludeIframes:      m.cfg.ExtractIframesEnabled(),
		MaxExtractChars:     m.cfg.MaxExtractChars,
		Generate:            gate.generate(m.deps.Generate),
	}
}

// absolutePath 尽量把路径转成绝对路径；空串保持空串，失败时原样返回。
func absolutePath(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

func sessionKey(scope agent.RequestScope) string {
	if scope.SessionID != "" {
		return scope.SessionID
	}
	return "local"
}

// runtimeKey 是运行时表的键：Chrome profile 目录的绝对路径。
func (m *Manager) runtimeKey(scope agent.RequestScope, slot int) string {
	return absolutePath(m.cfg.ProfileDir(scope.WorkspaceDir, slot))
}

// workspaceKey 是 MaxBrowsers 计数与页面查找的范围：同一个 profile 根目录。
func (m *Manager) workspaceKey(scope agent.RequestScope) string {
	return absolutePath(m.cfg.profileBase(scope.WorkspaceDir))
}

// isActive 报告 handle 指向的页面是不是它所属会话的活跃标签。
func (m *Manager) isActive(h *PageHandle) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return h.ur.active[h.session] == h.ID
}

// pickActive 在会话可见的标签里挑第一个没关的作为活跃标签；调用方持有 m.mu。
func (ur *userRuntime) pickActive(session string) {
	delete(ur.active, session)
	for _, id := range ur.order {
		if ps, ok := ur.pages[id]; ok && !ps.closed && ps.sessionID == session {
			ur.active[session] = id
			return
		}
	}
}

// normalizeSlot 把 0 视为默认槽位 1。
func normalizeSlot(slot int) int {
	if slot <= 0 {
		return 1
	}
	return slot
}

func (m *Manager) checkSlot(slot int) error {
	if slot < 1 || slot > m.cfg.MaxBrowsers {
		return fmt.Errorf("%w: %d（范围 1..%d）", ErrInvalidSlot, slot, m.cfg.MaxBrowsers)
	}
	return nil
}

// acquireRuntime 取「工作区 + 槽位」对应的浏览器；没有就懒启动。
// 同一工作区最多 MaxBrowsers 个槽位，同工作区的会话共用。
func (m *Manager) acquireRuntime(ctx context.Context, scope agent.RequestScope, slot int) (*userRuntime, error) {
	slot = normalizeSlot(slot)
	if err := m.checkSlot(slot); err != nil {
		return nil, err
	}
	// Dock 模式下每个 slot 是壳里一台独立浏览器（独立分区 / 登录态）。宿主不支持多浏览器
	// （旧壳 / 测试里的内存宿主）时仍只有 slot=1。
	if slot > 1 && m.deps.Host != nil && m.cfg.AttachMode() != "local" && !supportsMultiBrowser(m.deps.Host) {
		return nil, fmt.Errorf("%w: %d（宿主不支持多浏览器，Dock 模式只支持 slot=1）", ErrInvalidSlot, slot)
	}
	key := m.runtimeKey(scope, slot)
	workspace := m.workspaceKey(scope)
	session := sessionKey(scope)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	if ur, ok := m.runtimes[key]; ok {
		ur.inflight++
		ur.lastUsed = m.now()
		m.sessionSlots[session] = slot
		m.mu.Unlock()
		return ur, nil
	}
	m.mu.Unlock()

	// 串行化启动，避免并发触发多个 Chrome。
	m.launchMu.Lock()
	defer m.launchMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	if ur, ok := m.runtimes[key]; ok {
		ur.inflight++
		ur.lastUsed = m.now()
		m.sessionSlots[session] = slot
		m.mu.Unlock()
		return ur, nil
	}
	count := 0
	for _, ur := range m.runtimes {
		if ur.workspace == workspace {
			count++
		}
	}
	if count >= m.cfg.MaxBrowsers {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: 已开 %d 个，上限 %d", ErrTooManyBrowsers, count, m.cfg.MaxBrowsers)
	}
	m.mu.Unlock()

	gate := &modelGate{}
	rt, err := m.deps.Driver.Launch(ctx, m.launchConfig(scope, slot, gate))
	if err != nil {
		return nil, fmt.Errorf("browser: launch: %w", err)
	}
	if err := m.applyDomainPolicy(ctx, rt); err != nil {
		// 下发失败不阻断启动：导航层的 policy.Check 仍然生效，
		// 只是少了网络级那一层（子资源与点击跳出不会被浏览器拦）。
		m.logger.Warn("下发浏览器域名策略失败（导航层校验仍然生效）", "slot", slot, "err", err)
	}

	ur := &userRuntime{
		key:       key,
		workspace: workspace,
		slot:      slot,
		rt:        rt,
		lastUsed:  m.now(),
		pages:     make(map[string]*pageState),
		active:    make(map[string]string),
		gate:      gate,
	}
	if attached, ok := rt.(interface{ Attached() bool }); ok && attached.Attached() {
		ur.attach = true
	}
	// 初始页面来自驱动；Stagehand 初始化后通常已有一个空白页。
	if pages, err := rt.Pages(ctx); err == nil {
		for _, p := range pages {
			if p == nil {
				continue
			}
			id := p.ID()
			if id == "" {
				continue
			}
			ps := &pageState{page: p, slot: slot}
			// 接管 Dock 时，宿主记着的归属优先：重启前属于哪个会话，现在还属于它。
			if owners, ok := rt.(TabOwners); ok {
				if owner, label, ok := owners.PageOwner(id); ok {
					ps.sessionID, ps.label = owner, label
				}
			}
			ur.pages[id] = ps
			ur.order = append(ur.order, id)
		}
	}
	// 启动它的会话认领浏览器自带的初始页（通常是一个空白页），其余初始页无归属。
	activeID := ""
	if active, err := rt.ActivePage(ctx); err == nil && active != nil {
		activeID = active.ID()
	}
	if _, ok := ur.pages[activeID]; !ok && len(ur.order) > 0 {
		activeID = ur.order[0]
	}
	// 已经归别的会话的标签不认领（Dock 的当前标签可能是另一个会话的）。
	if ps, ok := ur.pages[activeID]; ok && (ps.sessionID == "" || ps.sessionID == session) {
		if ps.sessionID == "" {
			ps.sessionID = session
			m.recordOwner(ur, activeID, session, ps.label)
		}
		ur.active[session] = activeID
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = rt.Close(context.WithoutCancel(ctx))
		return nil, ErrClosed
	}
	ur.inflight = 1
	m.runtimes[key] = ur
	m.sessionSlots[session] = slot
	m.mu.Unlock()

	m.logger.Info("浏览器已启动", "workspace", workspace, "session", session, "slot", slot, "pages", len(ur.order), "headless", m.cfg.Headless)
	return ur, nil
}

func (m *Manager) release(ur *userRuntime) {
	if ur == nil {
		return
	}
	m.mu.Lock()
	ur.inflight--
	ur.lastUsed = m.now()
	m.mu.Unlock()
}

// runtimeWithPages 取用户运行时并把页表同步到驱动的实时状态。
//
// 同步也是一次廉价的探活：如果探活发现浏览器已经没了（用户手动关了窗口、
// Chrome 崩溃），就丢掉这个死运行时并重新启动一次，让当前这次工具调用
// 直接落到新浏览器上，而不是把 CDP 断连错误甩给模型。
func (m *Manager) runtimeWithPages(ctx context.Context, scope agent.RequestScope, slot int) (*userRuntime, error) {
	ur, err := m.acquireRuntime(ctx, scope, slot)
	if err != nil {
		return nil, err
	}
	if err := m.syncPages(ctx, ur); err != nil {
		m.release(ur)
		if !errors.Is(err, ErrRuntimeGone) {
			return nil, err
		}
		m.dropRuntime(ur)
		ur, err = m.acquireRuntime(ctx, scope, slot)
		if err != nil {
			return nil, err
		}
		if err := m.syncPages(ctx, ur); err != nil {
			m.release(ur)
			return nil, err
		}
	}
	return ur, nil
}

// dropRuntime 把失联的运行时从表里摘掉（如果它还是当前那个），并尽量释放底层资源。
// 摘掉之后 acquireRuntime 会重新 Launch。
func (m *Manager) dropRuntime(ur *userRuntime) {
	if ur == nil {
		return
	}
	m.mu.Lock()
	if cur, ok := m.runtimes[ur.key]; ok && cur == ur {
		delete(m.runtimes, ur.key)
	}
	m.mu.Unlock()

	m.logger.Info("浏览器已失联，下次调用将重新启动", "workspace", ur.workspace, "slot", ur.slot)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ur.rt.Close(ctx)
}

// syncPages 把驱动侧的实时页面同步进页表：补上新标签，标记用户手动关掉的标签。
// 浏览器已经不存在时返回包装了 ErrRuntimeGone 的错误。
func (m *Manager) syncPages(ctx context.Context, ur *userRuntime) error {
	pages, err := ur.rt.Pages(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]Page, len(pages))
	for _, p := range pages {
		if p != nil && p.ID() != "" {
			live[p.ID()] = p
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range live {
		if _, ok := ur.pages[id]; ok {
			// 保留已有包装：它的 ref 会由我们自己的导航调用更新。
			// 这里替换会与正在执行的页面操作产生数据竞争。
			continue
		}
		ps := &pageState{page: p, slot: ur.slot}
		// 宿主（Dock）记着归属时按它恢复：插件 / 应用重启后，会话仍然认得自己的标签。
		if owners, ok := ur.rt.(TabOwners); ok {
			if session, label, ok := owners.PageOwner(id); ok {
				ps.sessionID, ps.label = session, label
			}
		}
		ur.pages[id] = ps
		ur.order = append(ur.order, id)
	}
	for id, ps := range ur.pages {
		if _, ok := live[id]; !ok {
			ps.closed = true
		}
	}
	for session, id := range ur.active {
		if ps, ok := ur.pages[id]; !ok || ps.closed {
			ur.pickActive(session)
		}
	}
	return nil
}

// resolvePage 在会话可见的标签里找页面；调用方必须持有 m.mu。
// ref 为空取会话的活跃标签（再退到它的第一个标签）；无归属的标签被用到时由该会话认领。
func (m *Manager) resolvePage(ur *userRuntime, ref, session string) *pageState {
	ps := m.findVisible(ur, ref, session)
	if ps != nil && ps.sessionID == "" {
		ps.sessionID = session
		m.recordOwner(ur, ps.page.ID(), session, ps.label)
	}
	return ps
}

// recordOwner 把标签归属写到宿主（只有 Dock 模式支持）。异步执行：调用方可能持有 m.mu，
// 写失败（旧壳没有接口、标签刚被关）只影响重启后的恢复，不影响这次工具调用。
func (m *Manager) recordOwner(ur *userRuntime, pageID, session, label string) {
	owners, ok := ur.rt.(TabOwners)
	if !ok || pageID == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := owners.SetPageOwner(ctx, pageID, session, label); err != nil {
			m.logger.Debug("browser: 记录标签归属失败", "page", pageID, "session", session, "err", err)
		}
	}()
}

func (m *Manager) findVisible(ur *userRuntime, ref, session string) *pageState {
	if ref == "" {
		if ps, ok := ur.pages[ur.active[session]]; ok && !ps.closed && ps.visibleTo(session) {
			return ps
		}
		// 隐式定位只落到自己的标签，不认领别人的 / 无归属的标签。
		for _, id := range ur.order {
			if ps, ok := ur.pages[id]; ok && !ps.closed && ps.sessionID == session {
				return ps
			}
		}
		return nil
	}
	if ps, ok := ur.pages[ref]; ok && !ps.closed && ps.visibleTo(session) {
		return ps
	}
	for _, id := range ur.order {
		if ps, ok := ur.pages[id]; ok && !ps.closed && ps.label == ref && ps.visibleTo(session) {
			return ps
		}
	}
	return nil
}

// AcquirePage 按 page_id / label / 当前会话最近槽位的活跃页取一个已加锁的页面。
func (m *Manager) AcquirePage(ctx context.Context, scope agent.RequestScope, ref string) (*PageHandle, error) {
	return m.AcquirePageIn(ctx, scope, ref, 0)
}

// AcquirePageIn 与 AcquirePage 相同，但 ref 为空时可以指定槽位；slot<=0 表示会话最近槽位。
// ref 非空时按 page_id / label 跨槽位查找，slot 被忽略。
func (m *Manager) AcquirePageIn(ctx context.Context, scope agent.RequestScope, ref string, slot int) (*PageHandle, error) {
	if strings.TrimSpace(ref) != "" {
		ur, ps, err := m.findPage(ctx, scope, ref)
		if err != nil {
			return nil, err
		}
		return m.lockPage(ur, ps, sessionKey(scope))
	}

	slot = m.resolveSlot(ctx, scope, slot)
	ur, err := m.runtimeWithPages(ctx, scope, slot)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	ps := m.resolvePage(ur, "", sessionKey(scope))
	m.mu.Unlock()
	if ps == nil {
		m.release(ur)
		return nil, ErrPageNotFound
	}
	return m.lockPage(ur, ps, sessionKey(scope))
}

// lockPage 锁定页面并返回 handle；handle 的 Release 负责解锁和归还运行时引用。
func (m *Manager) lockPage(ur *userRuntime, ps *pageState, session string) (*PageHandle, error) {
	ps.mu.Lock()
	if ps.closed {
		ps.mu.Unlock()
		m.release(ur)
		return nil, ErrPageClosed
	}
	m.markBusy(ur.slot, session)
	return &PageHandle{ID: ps.page.ID(), Label: ps.label, Slot: ps.slot, m: m, ur: ur, ps: ps, session: session}, nil
}

// findPage 在本会话自己的浏览器里按 page_id / label 找页面，并顺带探活。
// 自己的浏览器 = 绑定台 + 已经有本会话标签的槽位；别的会话的浏览器不查，
// 否则会把对方的 CDP 客户端卷进来同步，连接一抖就互相把运行时丢掉。
// 运行时不在表里（插件刚重启 / 连接断过）时先按绑定槽位接管宿主里还在的标签，
// 不能一律去接管 slot 1（否则 slot-2 的会话会抢走 main）。
func (m *Manager) findPage(ctx context.Context, scope agent.RequestScope, ref string) (*userRuntime, *pageState, error) {
	session := sessionKey(scope)
	urs, err := m.syncSessionRuntimes(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	for _, ur := range urs {
		m.mu.Lock()
		ps := m.resolvePage(ur, ref, session)
		if ps != nil {
			ur.inflight++
			ur.lastUsed = m.now()
			m.sessionSlots[session] = ur.slot
		}
		m.mu.Unlock()
		if ps != nil {
			return ur, ps, nil
		}
	}
	return nil, nil, ErrPageNotFound
}

// sessionCandidates 返回本会话可以查看/同步的运行时：绑定（或最近用）的槽位，
// 以及已经含有本会话标签的槽位。同工作区其他会话独占的浏览器不碰。
func (m *Manager) sessionCandidates(scope agent.RequestScope, preferred int) []*userRuntime {
	workspace := m.workspaceKey(scope)
	session := sessionKey(scope)
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*userRuntime, 0, len(m.runtimes))
	for _, ur := range m.runtimes {
		if ur.workspace != workspace {
			continue
		}
		if ur.slot == preferred {
			out = append(out, ur)
			continue
		}
		for _, ps := range ur.pages {
			if !ps.closed && ps.sessionID == session {
				out = append(out, ur)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].slot < out[j].slot })
	return out
}

func hasSlotRuntime(urs []*userRuntime, slot int) bool {
	for _, ur := range urs {
		if ur.slot == slot {
			return true
		}
	}
	return false
}

// syncSessionRuntimes 确保本会话绑定台的运行时存在并同步页表，返回可用的运行时。
// 绑定台还没接管（或探活发现失联）时按绑定槽位重新接管一次；含本会话旧标签的
// 其他槽位失联只丢弃，不主动抢别台的浏览器。
func (m *Manager) syncSessionRuntimes(ctx context.Context, scope agent.RequestScope) ([]*userRuntime, error) {
	preferred := m.resolveSlot(ctx, scope, 0)
	reattached := false
	for {
		urs := m.sessionCandidates(scope, preferred)
		if !hasSlotRuntime(urs, preferred) && !reattached {
			ur, err := m.runtimeWithPages(ctx, scope, preferred)
			if err != nil {
				return nil, err
			}
			m.release(ur)
			reattached = true
			continue
		}
		alive := make([]*userRuntime, 0, len(urs))
		droppedPreferred := false
		for _, ur := range urs {
			if err := m.syncPages(ctx, ur); err != nil {
				if errors.Is(err, ErrRuntimeGone) {
					m.dropRuntime(ur)
					if ur.slot == preferred {
						droppedPreferred = true
					}
					continue
				}
				return nil, err
			}
			alive = append(alive, ur)
		}
		if droppedPreferred && !reattached {
			ur, err := m.runtimeWithPages(ctx, scope, preferred)
			if err != nil {
				return nil, err
			}
			m.release(ur)
			reattached = true
			continue
		}
		return alive, nil
	}
}

// resolveSlot：显式槽位优先；Dock 模式下没指定就向壳要本会话绑定的那台浏览器（并发的会话
// 各拿到不同的，互不抢焦点）；否则用会话最近使用的槽位，最后回落到 1。
func (m *Manager) resolveSlot(ctx context.Context, scope agent.RequestScope, slot int) int {
	if slot > 0 {
		return slot
	}
	if s := m.boundSlot(ctx, scope); s > 0 {
		return s
	}
	m.mu.Lock()
	s := m.sessionSlots[sessionKey(scope)]
	m.mu.Unlock()
	if s <= 0 {
		return 1
	}
	return s
}

// boundSlot 问壳「这个会话该用哪台浏览器」，转成 slot。只在 Dock 模式且宿主支持绑定时生效；
// 问不到（旧壳 / 出错 / 认不出名字）返回 0，调用方退回原来的会话最近槽位。
// 子代理沿用根会话 id，所以同一棵会话树始终在同一台。
func (m *Manager) boundSlot(ctx context.Context, scope agent.RequestScope) int {
	if !m.UsesDock() {
		return 0
	}
	binder, ok := m.deps.Host.(SessionBinder)
	if !ok {
		return 0
	}
	name, _, err := binder.BindSession(ctx, sessionKey(scope))
	if err != nil {
		m.logger.Warn("向壳要会话绑定的浏览器失败，沿用最近槽位", "session", sessionKey(scope), "err", err)
		return 0
	}
	s := SlotOfBrowser(name)
	if s < 1 || s > m.cfg.MaxBrowsers {
		return 0
	}
	return s
}

// NewPage 在当前会话最近槽位新建标签页并设为活跃。
func (m *Manager) NewPage(ctx context.Context, scope agent.RequestScope, rawURL, label string) (*PageHandle, error) {
	return m.NewPageIn(ctx, scope, rawURL, label, 0)
}

// NewPageIn 在指定槽位新建标签页并设为活跃。返回的 handle 已加锁，调用方必须 Release。
func (m *Manager) NewPageIn(ctx context.Context, scope agent.RequestScope, rawURL, label string, slot int) (*PageHandle, error) {
	slot = m.resolveSlot(ctx, scope, slot)
	ur, err := m.runtimeWithPages(ctx, scope, slot)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	count := 0
	for _, ps := range ur.pages {
		if !ps.closed {
			count++
		}
	}
	if m.cfg.MaxPages > 0 && count >= m.cfg.MaxPages {
		m.mu.Unlock()
		m.release(ur)
		return nil, fmt.Errorf("%w: limit %d", ErrTooManyPages, m.cfg.MaxPages)
	}
	m.mu.Unlock()

	pg, err := ur.rt.NewPage(ctx, "")
	if err != nil {
		m.release(ur)
		return nil, err
	}
	// 先建空白页再显式导航：Stagehand 的 context.new_page(url) 是否等待加载
	// 取决于实现，显式 Goto 能保证返回时页面已经可读。
	if rawURL != "" {
		if gotoErr := pg.Goto(ctx, rawURL); gotoErr != nil {
			_ = pg.Close(context.WithoutCancel(ctx))
			m.release(ur)
			return nil, gotoErr
		}
	}
	session := sessionKey(scope)
	ps := &pageState{page: pg, label: label, sessionID: session, slot: slot}

	m.mu.Lock()
	ur.pages[pg.ID()] = ps
	ur.order = append(ur.order, pg.ID())
	ur.active[session] = pg.ID()
	m.sessionSlots[session] = slot
	m.recordOwner(ur, pg.ID(), session, label)
	m.mu.Unlock()

	ps.mu.Lock()
	m.markBusy(slot, session)
	return &PageHandle{ID: pg.ID(), Label: label, Slot: slot, m: m, ur: ur, ps: ps, session: session}, nil
}

// SetActive 把指定页面设为活跃页（都走一次驱动，保证 Chrome 标签也切过去）。
func (m *Manager) SetActive(ctx context.Context, scope agent.RequestScope, ref string) (PageInfo, error) {
	h, err := m.AcquirePage(ctx, scope, ref)
	if err != nil {
		return PageInfo{}, err
	}
	defer h.Release()

	if err := h.ur.rt.SetActivePage(ctx, h.Page()); err != nil {
		return PageInfo{}, err
	}
	m.mu.Lock()
	h.ur.active[h.session] = h.ID
	m.sessionSlots[h.session] = h.ur.slot
	m.mu.Unlock()

	return m.pageInfo(ctx, h.ps, true), nil
}

// List 返回会话自己的浏览器（绑定台 + 含本会话标签的槽位）里的页面；
// 会先从驱动同步一遍，用户手动开的标签也能看到。绑定台失联时按绑定槽位重新接管，
// 不落到别台的运行时上。
func (m *Manager) List(ctx context.Context, scope agent.RequestScope) ([]PageInfo, error) {
	session := sessionKey(scope)
	urs, err := m.syncSessionRuntimes(ctx, scope)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	type entry struct {
		ps     *pageState
		active bool
	}
	entries := make([]entry, 0, 8)
	for _, ur := range urs {
		if cur, ok := m.runtimes[ur.key]; !ok || cur != ur {
			continue
		}
		for _, id := range ur.order {
			ps, ok := ur.pages[id]
			// 只列本会话的标签与无归属标签；同工作区其他会话的标签不可见。
			if !ok || ps.closed || !ps.visibleTo(session) {
				continue
			}
			entries = append(entries, entry{ps: ps, active: id == ur.active[session]})
		}
	}
	m.mu.Unlock()

	out := make([]PageInfo, 0, len(entries))
	for _, e := range entries {
		out = append(out, m.pageInfo(ctx, e.ps, e.active))
	}
	return out, nil
}

func (m *Manager) pageInfo(ctx context.Context, ps *pageState, active bool) PageInfo {
	info := PageInfo{ID: ps.page.ID(), Label: ps.label, Slot: ps.slot, Active: active, Closed: ps.closed}
	if url, err := ps.page.URL(ctx); err == nil {
		info.URL = url
	}
	if title, err := ps.page.Title(ctx); err == nil {
		info.Title = title
	}
	return info
}

// ClosePage 关闭指定（或活跃）页面。
func (m *Manager) ClosePage(ctx context.Context, scope agent.RequestScope, ref string) (PageInfo, error) {
	h, err := m.AcquirePage(ctx, scope, ref)
	if err != nil {
		return PageInfo{}, err
	}
	info := m.pageInfo(ctx, h.ps, false)
	_ = h.Page().Close(ctx)

	h.ps.closed = true
	m.mu.Lock()
	delete(h.ur.pages, h.ID)
	for session, id := range h.ur.active {
		if id == h.ID {
			h.ur.pickActive(session)
		}
	}
	m.mu.Unlock()

	h.ps.mu.Unlock()
	m.clearBusy(h.ur.slot)
	m.release(h.ur)
	info.Closed = true
	return info, nil
}

// CloseSession 关闭当前会话的所有标签。
//
// 浏览器由同工作区的会话共用：只有当其他会话在这个浏览器里已经没有标签、也没有在途调用时，
// 才连浏览器一起关掉；否则只关本会话的标签，别人的页面和登录态不受影响。
func (m *Manager) CloseSession(ctx context.Context, scope agent.RequestScope) error {
	session := sessionKey(scope)
	var (
		closeRuntimes []*userRuntime
		closePages    []*pageState
	)

	m.mu.Lock()
	for key, ur := range m.runtimes {
		if ur.workspace != m.workspaceKey(scope) {
			continue
		}
		others := false
		for id, ps := range ur.pages {
			switch {
			case ps.closed:
			case ps.sessionID == session:
				closePages = append(closePages, ps)
				delete(ur.pages, id)
			case ps.sessionID != "":
				others = true
			}
		}
		delete(ur.active, session)
		// 在途调用只可能来自其他会话（本会话正在执行 browser_close）。
		if !others && ur.inflight == 0 {
			delete(m.runtimes, key)
			closeRuntimes = append(closeRuntimes, ur)
		}
	}
	delete(m.sessionSlots, session)
	m.mu.Unlock()
	m.releaseBinding(ctx, scope)

	var errs []error
	shut := make(map[*pageState]bool)
	for _, ur := range closeRuntimes {
		m.logger.Info("关闭浏览器", "workspace", ur.workspace, "slot", ur.slot, "attach", ur.attach)
		if err := ur.rt.Close(ctx); err != nil && !errors.Is(err, ErrRuntimeGone) {
			errs = append(errs, fmt.Errorf("slot %d: %w", ur.slot, err))
		}
		// attach 运行时只断开 SDK 客户端：标签是壳的，由下面的 closePages 逐个关。
		// 非 attach 的 Chrome 已经随进程关闭，页面不必再关。
		if !ur.attach {
			for _, ps := range closePages {
				if ps.slot == ur.slot {
					shut[ps] = true
				}
			}
		}
	}
	for _, ps := range closePages {
		ps.mu.Lock()
		if !shut[ps] {
			_ = ps.page.Close(ctx)
		}
		ps.closed = true
		ps.mu.Unlock()
	}
	return errors.Join(errs...)
}

// releaseBinding 会话结束时把它占的浏览器还给壳，别的会话马上就能拿到。失败只记日志：
// 租约到期壳也会自己回收。
func (m *Manager) releaseBinding(ctx context.Context, scope agent.RequestScope) {
	if !m.UsesDock() {
		return
	}
	binder, ok := m.deps.Host.(SessionBinder)
	if !ok {
		return
	}
	if err := binder.ReleaseSession(ctx, sessionKey(scope)); err != nil {
		m.logger.Warn("释放会话绑定的浏览器失败（壳会按租约回收）", "session", sessionKey(scope), "err", err)
	}
}

// Close 关闭所有运行时。可重复调用。
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	runtimes := m.runtimes
	m.runtimes = make(map[string]*userRuntime)
	close(m.stopReaper)
	close(m.stopBusy)
	m.mu.Unlock()

	<-m.reaperDone
	<-m.busyDone

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var errs []error
	for key, ur := range runtimes {
		// 插件退出时默认把 Dock 标签留给人看；配置打开才连标签一起关。
		if ur.attach && m.cfg.CloseTabsOnSessionEndEnabled() {
			for _, ps := range ur.pages {
				_ = ps.page.Close(ctx)
			}
		}
		if err := ur.rt.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// reapIdle 周期性关闭空闲运行时。
func (m *Manager) reapIdle() {
	defer close(m.reaperDone)
	interval := m.cfg.IdleTimeout.D() / 4
	if interval < time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopReaper:
			return
		case <-ticker.C:
			cutoff := m.now().Add(-m.cfg.IdleTimeout.D())
			var due []*userRuntime
			m.mu.Lock()
			for key, ur := range m.runtimes {
				// Dock 运行时只是一条 CDP 连接，不占浏览器进程；回收它只会让会话丢掉标签归属，
				// 下次调用又新开标签。长时间操作 / 隔一会儿再继续都要能接着用，所以不回收。
				if ur.attach {
					continue
				}
				if ur.inflight == 0 && ur.lastUsed.Before(cutoff) {
					delete(m.runtimes, key)
					due = append(due, ur)
				}
			}
			m.mu.Unlock()
			for _, ur := range due {
				m.logger.Info("回收空闲浏览器", "workspace", ur.workspace, "slot", ur.slot)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				_ = ur.rt.Close(ctx)
				cancel()
			}
		}
	}
}

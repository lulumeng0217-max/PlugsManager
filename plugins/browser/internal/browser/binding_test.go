package browser_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// bindHost 是支持多浏览器 + 会话绑定的内存宿主:按 key 分配 main / slot-N,记录调用。
type bindHost struct {
	fakeHost
	mu       sync.Mutex
	assigned map[string]string
	released []string
	fail     error
	opened   []string // 每次 ForBrowser 绑定的浏览器名
	// ReportBusy 的记录：key|browser|busy，用 channel 通知测试。
	busyReports []string
	busyCh      chan string
}

// ReportBusy 实现 browser.BusyReporter：壳忙闲心跳。
func (h *bindHost) ReportBusy(_ context.Context, key, browserName string, busy bool) error {
	line := key + "|" + browserName + "|" + map[bool]string{true: "true", false: "false"}[busy]
	h.mu.Lock()
	h.busyReports = append(h.busyReports, line)
	ch := h.busyCh
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- line:
		default:
		}
	}
	return nil
}

func newBindHost() *bindHost { return &bindHost{assigned: map[string]string{}} }

func (h *bindHost) ForBrowser(name string) browser.Host {
	h.mu.Lock()
	h.opened = append(h.opened, name)
	h.mu.Unlock()
	return h
}

func (h *bindHost) BindSession(_ context.Context, key string) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail != nil {
		return "", false, h.fail
	}
	if name, ok := h.assigned[key]; ok {
		return name, false, nil
	}
	name := browser.BrowserForSlot(len(h.assigned) + 1)
	h.assigned[key] = name
	return name, false, nil
}

func (h *bindHost) ReleaseSession(_ context.Context, key string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = append(h.released, key)
	delete(h.assigned, key)
	return nil
}

func (h *bindHost) lastOpened() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.opened) == 0 {
		return ""
	}
	return h.opened[len(h.opened)-1]
}

var (
	_ browser.HostFactory   = (*bindHost)(nil)
	_ browser.SessionBinder = (*bindHost)(nil)
	_ browser.BusyReporter  = (*bindHost)(nil)
)

func newBoundManager(t *testing.T, h browser.Host) (*browser.Manager, *fake.Driver) {
	t.Helper()
	d := fake.New()
	mgr, err := browser.New(browser.Config{Enabled: true, Mode: "electron", FlowsDir: t.TempDir(), MaxBrowsers: 3},
		browser.Deps{Driver: d, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr, d
}

func scopeFor(session, ws string) agent.RequestScope {
	return agent.RequestScope{UserID: "u", SessionID: session, TaskID: "t", WorkspaceDir: ws}
}

// 没指定 slot 时,会话落在壳分给它的那台;并发的第二个会话落在另一台。
func TestSessionsLandOnDifferentBrowsers(t *testing.T) {
	h := newBindHost()
	mgr, d := newBoundManager(t, h)
	ws := t.TempDir()
	ctx := context.Background()

	for _, s := range []string{"sess-a", "sess-b"} {
		h, err := mgr.AcquirePage(ctx, scopeFor(s, ws), "")
		if err != nil && !errors.Is(err, browser.ErrPageNotFound) {
			t.Fatalf("%s AcquirePage: %v", s, err)
		}
		if h != nil {
			h.Release()
		}
	}
	cfgs := d.LaunchConfigs()
	if len(cfgs) != 2 {
		t.Fatalf("launches = %d, want 2 (one per session)", len(cfgs))
	}
	h.mu.Lock()
	a, b := h.assigned["sess-a"], h.assigned["sess-b"]
	h.mu.Unlock()
	if a != "main" || b != "slot-2" {
		t.Fatalf("assigned = %q / %q, want main / slot-2", a, b)
	}
}

// 同一个会话反复调用始终在同一台,不会每次重新启动。
func TestSessionStaysOnItsBrowser(t *testing.T) {
	h := newBindHost()
	mgr, d := newBoundManager(t, h)
	ws := t.TempDir()
	for i := 0; i < 3; i++ {
		// AcquirePage 返回的 handle 持有页面锁,不释放下一次会一直等。
		if h, err := mgr.AcquirePage(context.Background(), scopeFor("sess-a", ws), ""); err == nil {
			h.Release()
		}
	}
	if n := len(d.LaunchConfigs()); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// 显式传 slot 优先于壳的绑定。
func TestExplicitSlotBeatsBinding(t *testing.T) {
	h := newBindHost()
	mgr, _ := newBoundManager(t, h)
	ws := t.TempDir()
	if h, err := mgr.AcquirePageIn(context.Background(), scopeFor("sess-a", ws), "", 3); err == nil {
		h.Release()
	}
	if got := h.lastOpened(); got != "slot-3" {
		t.Fatalf("explicit slot=3 should open slot-3, got %q", got)
	}
}

// 壳问不到(旧壳 / 出错)时退回原来的行为:会话最近槽位,默认 1。
func TestBindFailureFallsBack(t *testing.T) {
	h := newBindHost()
	h.fail = errors.New("shell down")
	mgr, _ := newBoundManager(t, h)
	_, err := mgr.AcquirePage(context.Background(), scopeFor("sess-a", t.TempDir()), "")
	if err != nil && !errors.Is(err, browser.ErrPageNotFound) {
		t.Fatalf("a bind failure must not fail the tool call: %v", err)
	}
	if got := h.lastOpened(); got != "main" {
		t.Fatalf("fallback should use main, got %q", got)
	}
}

// 会话结束把浏览器还给壳。
func TestCloseSessionReleasesBinding(t *testing.T) {
	h := newBindHost()
	mgr, _ := newBoundManager(t, h)
	ws := t.TempDir()
	ctx := context.Background()
	if h, err := mgr.AcquirePage(ctx, scopeFor("sess-a", ws), ""); err == nil {
		h.Release()
	}
	if err := mgr.CloseSession(ctx, scopeFor("sess-a", ws)); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.released) != 1 || h.released[0] != "sess-a" {
		t.Fatalf("released = %v, want [sess-a]", h.released)
	}
}

func TestSlotOfBrowser(t *testing.T) {
	cases := map[string]int{"": 1, "main": 1, "slot-2": 2, "slot-7": 7, "slot-0": 0, "slot-x": 0, "weird": 0}
	for name, want := range cases {
		if got := browser.SlotOfBrowser(name); got != want {
			t.Errorf("SlotOfBrowser(%q) = %d, want %d", name, got, want)
		}
	}
	if browser.BrowserForSlot(1) != "main" || browser.BrowserForSlot(3) != "slot-3" {
		t.Fatal("BrowserForSlot mapping is off")
	}
}

// 拿到页面句柄 = 正在操作（立刻报 busy），Release = 空闲（立刻报 false）。
func TestBusyHeartbeatReportsHandleLifetime(t *testing.T) {
	h := newBindHost()
	h.busyCh = make(chan string, 32)
	mgr, _ := newBoundManager(t, h)
	ctx := context.Background()
	ws := t.TempDir()

	hnd, err := mgr.NewPageIn(ctx, scopeFor("sess-a", ws), "", "busy-probe", 0)
	if err != nil {
		t.Fatalf("NewPageIn: %v", err)
	}
	wait := func(want string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case got := <-h.busyCh:
				if got == want {
					return
				}
			case <-deadline:
				t.Fatalf("timeout waiting for busy report %q", want)
			}
		}
	}
	wait("sess-a|main|true")
	hnd.Release()
	wait("sess-a|main|false")
}

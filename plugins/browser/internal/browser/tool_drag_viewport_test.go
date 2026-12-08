package browser_test

import (
	"context"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func newRegistryWithConfig(t *testing.T, cfg browser.Config, driver browser.Driver) (*agent.Registry, context.Context) {
	t.Helper()
	cfg.Enabled = true
	if cfg.FlowsDir == "" {
		cfg.FlowsDir = t.TempDir()
	}
	mgr, err := browser.New(cfg, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	return registry, agent.WithScope(context.Background(), testScope())
}

// 拖拽走 browser_act 的确定性路径：selector 是起点，arguments[0] 是落点。
func TestActDragDeterministic(t *testing.T) {
	driver := fake.New()
	registry, ctx := newTestRegistry(t, driver)
	act, _ := registry.Get("browser_act")

	res, err := act.Run(ctx, args(t, map[string]any{
		"instruction": "把封面图拖到第一位",
		"selector":    "#cover",
		"method":      "drag",
		"arguments":   []string{"#slot-1"},
	}))
	if err != nil || res.IsError {
		t.Fatalf("drag: %v %+v", err, res)
	}
	got := driver.Executed()
	if len(got) != 1 {
		t.Fatalf("executed = %+v", got)
	}
	if got[0].Method != "drag" || got[0].Selector != "#cover" || len(got[0].Arguments) != 1 || got[0].Arguments[0] != "#slot-1" {
		t.Fatalf("drag action = %+v", got[0])
	}
}

// 画布这类没有目标节点的场景传两个数字当落点坐标；method 的几种写法都认。
func TestActDragToCoordinates(t *testing.T) {
	driver := fake.New()
	registry, ctx := newTestRegistry(t, driver)
	act, _ := registry.Get("browser_act")

	res, err := act.Run(ctx, args(t, map[string]any{
		"instruction": "把滑块拖到中间",
		"selector":    "#slider",
		"method":      "dragTo",
		"arguments":   []string{"120", "340"},
	}))
	if err != nil || res.IsError {
		t.Fatalf("drag: %v %+v", err, res)
	}
	got := driver.Executed()
	if len(got) != 1 || got[0].Method != "drag" {
		t.Fatalf("executed = %+v", got)
	}
	if len(got[0].Arguments) != 2 || got[0].Arguments[0] != "120" || got[0].Arguments[1] != "340" {
		t.Fatalf("drag arguments = %+v", got[0].Arguments)
	}
}

// 视口是页级设置：工具要真的把它下发到驱动，越界值在工具层就拒掉。
func TestViewportTool(t *testing.T) {
	driver := fake.New()
	registry, ctx := newTestRegistry(t, driver)
	tool, _ := registry.Get("browser_viewport")

	res, err := tool.Run(ctx, args(t, map[string]any{"width": 390, "height": 844}))
	if err != nil || res.IsError {
		t.Fatalf("viewport: %v %+v", err, res)
	}
	if w, h := driver.Viewport(); w != 390 || h != 844 {
		t.Fatalf("viewport = %dx%d, want 390x844", w, h)
	}

	res, err = tool.Run(ctx, args(t, map[string]any{"width": 10, "height": 844}))
	if err != nil {
		t.Fatalf("narrow viewport: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("narrow viewport = %+v, want invalid args", res)
	}
}

// blockedDomains 下发到浏览器上下文（网络级），allowedDomains 默认只在导航层校验。
func TestDomainPolicyAppliedAtLaunch(t *testing.T) {
	driver := fake.New()
	registry, ctx := newRegistryWithConfig(t, browser.Config{
		AllowedDomains: []string{"example.com"},
		BlockedDomains: []string{"ads.example.net"},
	}, driver)
	open, _ := registry.Get("browser_open")
	if _, err := open.Run(ctx, args(t, map[string]any{"url": "https://example.com/"})); err != nil {
		t.Fatalf("open: %v", err)
	}
	allowed, blocked := driver.DomainPolicy()
	if len(allowed) != 0 {
		t.Fatalf("allowed 不该下发（默认只在导航层校验）: %v", allowed)
	}
	// 浏览器级策略是精确主机匹配，子域要靠 *. 才能覆盖，所以这里会展开成两条。
	want := []string{"ads.example.net", "*.ads.example.net"}
	if len(blocked) != len(want) || blocked[0] != want[0] || blocked[1] != want[1] {
		t.Fatalf("blocked = %v, want %v", blocked, want)
	}
}

// 打开 enforceAllowedDomains 时才把白名单也变成网络级策略。
func TestDomainPolicyEnforcedAllowedDomains(t *testing.T) {
	driver := fake.New()
	registry, ctx := newRegistryWithConfig(t, browser.Config{
		AllowedDomains:        []string{".Example.com"},
		EnforceAllowedDomains: true,
	}, driver)
	open, _ := registry.Get("browser_open")
	if _, err := open.Run(ctx, args(t, map[string]any{"url": "https://example.com/"})); err != nil {
		t.Fatalf("open: %v", err)
	}
	allowed, blocked := driver.DomainPolicy()
	want := []string{"example.com", "*.example.com"}
	if len(allowed) != len(want) || allowed[0] != want[0] || allowed[1] != want[1] {
		t.Fatalf("allowed = %v，期望 %v（子域要靠 *. 覆盖）", allowed, want)
	}
	if len(blocked) != 0 {
		t.Fatalf("blocked = %v", blocked)
	}
}

// 单标签主机（localhost）浏览器策略不认，只在导航层生效，不能因此让启动失败。
func TestDomainPolicySkipsSingleLabelHosts(t *testing.T) {
	driver := fake.New()
	registry, ctx := newRegistryWithConfig(t, browser.Config{
		BlockedDomains: []string{"localhost", "ads.example.net"},
	}, driver)
	open, _ := registry.Get("browser_open")
	if _, err := open.Run(ctx, args(t, map[string]any{"url": "https://example.com/"})); err != nil {
		t.Fatalf("open: %v", err)
	}
	allowed, blocked := driver.DomainPolicy()
	if len(allowed) != 0 {
		t.Fatalf("allowed = %v", allowed)
	}
	want := []string{"ads.example.net", "*.ads.example.net"}
	if len(blocked) != len(want) {
		t.Fatalf("blocked = %v, want %v", blocked, want)
	}
	for _, s := range blocked {
		if s == "localhost" || s == "*.localhost" {
			t.Fatalf("单标签主机不该下发: %v", blocked)
		}
	}
}

// 黑名单在导航层就拒掉，比让 Chrome 停在一个 chrome-error 页更清楚。
func TestBlockedDomainDeniedAtOpen(t *testing.T) {
	driver := fake.New()
	registry, ctx := newRegistryWithConfig(t, browser.Config{
		BlockedDomains: []string{"evil.test"},
	}, driver)
	open, _ := registry.Get("browser_open")
	res, err := open.Run(ctx, args(t, map[string]any{"url": "https://evil.test/x"}))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeDenied {
		t.Fatalf("blocked domain = %+v, want denied", res)
	}
}

// flow 里的 drag / viewport 也要真的落到驱动上。
func TestFlowDragAndViewportSteps(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "dragdemo", `{
  "version": 1,
  "name": "dragdemo",
  "start": "https://example.com/",
  "steps": [
    {"id": "size", "do": "viewport", "width": 390, "height": 844},
    {"id": "move", "do": "drag", "selector": "#cover", "to": "#slot-1"}
  ]
}`)
	driver := fake.New()
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	payload := runFlow(t, ctx, tool, `{"flow":"dragdemo"}`)
	if !payload.OK || !payload.Result.OK {
		t.Fatalf("run failed: %+v", payload)
	}
	if w, h := driver.Viewport(); w != 390 || h != 844 {
		t.Fatalf("viewport = %dx%d", w, h)
	}
	got := driver.Executed()
	if len(got) != 1 || got[0].Method != "drag" || got[0].Selector != "#cover" {
		t.Fatalf("executed = %+v", got)
	}
	if len(got[0].Arguments) != 1 || got[0].Arguments[0] != "#slot-1" {
		t.Fatalf("drag arguments = %+v", got[0].Arguments)
	}
}

// 缺字段要在 dry-run 之前就报错，不要等到执行到那一步才发现。
func TestFlowValidatesDragAndViewport(t *testing.T) {
	cases := []struct {
		name string
		step browser.FlowStep
		want string
	}{
		{"drag 缺 to", browser.FlowStep{ID: "d", Do: "drag", Selector: "#a"}, "需要 to"},
		{"viewport 尺寸越界", browser.FlowStep{ID: "v", Do: "viewport", Width: 10, Height: 10}, "200..4096"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &browser.Flow{Version: 1, Name: "x", Steps: []browser.FlowStep{tc.step}}
			err := browser.ValidateFlow(f, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want 包含 %q", err, tc.want)
			}
		})
	}
}

package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func newTestRegistry(t *testing.T, driver browser.Driver) (*agent.Registry, context.Context) {
	t.Helper()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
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

func args(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// 作用域是省 token 的主要手段，必须原样传到驱动，不能在工具层被丢掉。
func TestAICallsPassScopeToDriver(t *testing.T) {
	driver := fake.New()
	registry, ctx := newTestRegistry(t, driver)

	observe, _ := registry.Get("browser_observe")
	if _, err := observe.Run(ctx, args(t, map[string]any{
		"instruction": "找提交按钮", "within": "#form", "ignore": []string{"nav", ".cookie"},
	})); err != nil {
		t.Fatalf("observe: %v", err)
	}
	scope := driver.LastScope()
	if scope.Within != "#form" || len(scope.Ignore) != 2 || scope.Ignore[0] != "nav" {
		t.Fatalf("observe scope = %+v", scope)
	}

	extract, _ := registry.Get("browser_extract")
	if _, err := extract.Run(ctx, args(t, map[string]any{
		"instruction": "抽列表", "within": "table", "visual": true,
	})); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if scope := driver.LastScope(); scope.Within != "table" {
		t.Fatalf("extract scope = %+v", scope)
	}

	act, _ := registry.Get("browser_act")
	if _, err := act.Run(ctx, args(t, map[string]any{
		"instruction": "点保存", "within": "#modal", "ignore": []string{"footer"},
	})); err != nil {
		t.Fatalf("act: %v", err)
	}
	if scope := driver.LastScope(); scope.Within != "#modal" || len(scope.Ignore) != 1 {
		t.Fatalf("act scope = %+v", scope)
	}
}

// flow 步骤上的 within / ignore 也要收成同一个作用域。
func TestFlowStepScope(t *testing.T) {
	st := browser.FlowStep{Within: "#main", Ignore: []string{"nav"}}
	scope := st.Scope()
	if scope.Within != "#main" || len(scope.Ignore) != 1 {
		t.Fatalf("scope = %+v", scope)
	}
}

// browser_wait 是唯一的等待原语：selector 模式要能把“没等到”报成错误。
func TestWaitToolSelectorMode(t *testing.T) {
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors: map[string]fake.SelectorState{
			"#ready": {Count: 1, Visible: true},
		},
	})
	registry, ctx := newTestRegistry(t, driver)
	wait, _ := registry.Get("browser_wait")

	res, err := wait.Run(ctx, args(t, map[string]any{"mode": "selector", "selector": "#ready", "state": "visible"}))
	if err != nil || res.IsError {
		t.Fatalf("wait ready: %v %+v", err, res)
	}
	res, err = wait.Run(ctx, args(t, map[string]any{"mode": "selector", "selector": "#missing"}))
	if err != nil {
		t.Fatalf("wait missing: %v", err)
	}
	if !res.IsError {
		t.Fatalf("missing selector should fail, got %+v", res)
	}

	res, err = wait.Run(ctx, args(t, map[string]any{"mode": "load", "load_state": "networkidle"}))
	if err != nil || res.IsError {
		t.Fatalf("wait load: %v %+v", err, res)
	}

	res, err = wait.Run(ctx, args(t, map[string]any{"mode": "teleport"}))
	if err != nil {
		t.Fatalf("bogus mode: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("bogus mode = %+v, want invalid args", res)
	}
}

// 上传只允许工作区内的文件：页面内容不可信，不能让它诱导模型上传宿主机任意文件。
func TestUploadRestrictsToWorkspace(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(workspace, "cover.png")
	foreign := filepath.Join(outside, "secret.txt")
	for path, data := range map[string]string{inside: "png", foreign: "secret"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	driver := fake.New()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	scope := testScope()
	scope.WorkspaceDir = workspace
	ctx := agent.WithScope(context.Background(), scope)
	upload, _ := registry.Get("browser_upload")

	res, err := upload.Run(ctx, args(t, map[string]any{
		"selector": "input[type=file]", "paths": []string{foreign},
	}))
	if err != nil {
		t.Fatalf("upload foreign: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("upload outside workspace = %+v, want invalid args", res)
	}

	res, err = upload.Run(ctx, args(t, map[string]any{
		"selector": "input[type=file]", "paths": []string{inside},
	}))
	if err != nil || res.IsError {
		t.Fatalf("upload inside: %v %+v", err, res)
	}
	got := driver.Executed()
	if len(got) != 1 || got[0].Method != "upload" || len(got[0].Arguments) != 1 {
		t.Fatalf("executed = %+v", got)
	}
	if got[0].Arguments[0] != inside {
		t.Fatalf("upload path = %q, want %q", got[0].Arguments[0], inside)
	}
}

// 历史导航与刷新走 browser_open，不需要 url。
func TestOpenNavigationBackAndReload(t *testing.T) {
	registry, ctx := newTestRegistry(t, fake.New())
	open, _ := registry.Get("browser_open")

	if _, err := open.Run(ctx, args(t, map[string]any{"url": "https://example.com/a"})); err != nil {
		t.Fatalf("goto: %v", err)
	}
	for _, nav := range []string{"back", "forward", "reload"} {
		res, err := open.Run(ctx, args(t, map[string]any{"navigation": nav}))
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", nav, err, res)
		}
	}
	res, err := open.Run(ctx, args(t, map[string]any{"navigation": "teleport"}))
	if err != nil {
		t.Fatalf("bogus nav: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("bogus navigation = %+v, want invalid args", res)
	}
}

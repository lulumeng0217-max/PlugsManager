package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/core/statedir"
	"gitee.com/meng-cl/goagent/llm"
	"gitee.com/meng-cl/goagent/llm/provider"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func testScope() agent.RequestScope {
	return agent.RequestScope{UserID: "user-1", SessionID: "session-1", TaskID: "task-1"}
}

func newManager(t *testing.T, cfg browser.Config) *browser.Manager {
	t.Helper()
	cfg.Enabled = true
	// 空的 flowsDir 会被 manager 解析成当前目录（CLI 的默认行为）。
	// 测试里必须落到临时目录，否则 selector 学到的动作缓存会写进仓库。
	if cfg.FlowsDir == "" {
		cfg.FlowsDir = t.TempDir()
	}
	mgr, err := browser.New(cfg, browser.Deps{Driver: fake.New()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func TestRegisterAddsBrowserTools(t *testing.T) {
	mgr := newManager(t, browser.Config{})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	want := []string{
		"browser_act", "browser_close", "browser_extract", "browser_flow",
		"browser_flow_batch", "browser_flow_record", "browser_observe",
		"browser_open", "browser_screenshot", "browser_tabs",
		"browser_upload", "browser_viewport", "browser_wait",
	}
	tools := registry.List()
	if len(tools) != len(want) {
		t.Fatalf("tools = %d, want %d", len(tools), len(want))
	}
	for i, name := range want {
		if tools[i].Name() != name {
			t.Errorf("tools[%d] = %q, want %q", i, tools[i].Name(), name)
		}
		if !json.Valid(tools[i].Schema()) {
			t.Errorf("%s schema is not valid JSON", name)
		}
	}
	if err := mgr.Register(registry); err == nil {
		t.Fatal("重复 Register 应该报错")
	}
}

func TestTabsLifecycle(t *testing.T) {
	mgr := newManager(t, browser.Config{})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	tabs, _ := registry.Get("browser_tabs")

	res, err := tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatalf("list: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "page-1") {
		t.Fatalf("初始页面未列出: %s", res.Content)
	}

	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"new","url":"https://example.com","label":"prices"}`))
	if err != nil || res.IsError {
		t.Fatalf("new: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "page-2") {
		t.Fatalf("新页面 id 不对: %s", res.Content)
	}

	// label 可作为定位方式切换。
	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"switch","label":"prices"}`))
	if err != nil || res.IsError {
		t.Fatalf("switch: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "page-2") {
		t.Fatalf("switch 未切到 page-2: %s", res.Content)
	}

	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"close","page_id":"page-2"}`))
	if err != nil || res.IsError {
		t.Fatalf("close: %v %+v", err, res)
	}

	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatal(err)
	}
	if strings.Contains(res.Content, "page-2") {
		t.Fatalf("关闭后仍列出 page-2: %s", res.Content)
	}
}

func TestOpenEnforcesPolicy(t *testing.T) {
	mgr := newManager(t, browser.Config{
		AllowedDomains: []string{"example.com"},
	})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	open, _ := registry.Get("browser_open")

	cases := []struct {
		name string
		args string
		code agent.Code
	}{
		{"scheme", `{"url":"file:///etc/passwd"}`, agent.CodeDenied},
		{"private", `{"url":"http://127.0.0.1:8080/"}`, agent.CodeDenied},
		{"domain", `{"url":"https://evil.test/"}`, agent.CodeDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := open.Run(ctx, json.RawMessage(tc.args))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !res.IsError || res.Code != tc.code {
				t.Fatalf("res = %+v, want code %s", res, tc.code)
			}
		})
	}

	res, err := open.Run(ctx, json.RawMessage(`{"url":"https://example.com/a"}`))
	if err != nil || res.IsError {
		t.Fatalf("allowed url: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "example.com") {
		t.Fatalf("content = %s", res.Content)
	}
}

func TestActWithSelectorSkipsModel(t *testing.T) {
	driver := fake.New(fake.Options{
		// 如果工具仍走自然语言 Act，会拿到失败结果；用它来证明 selector 路径没有调用模型。
		Act: &browser.ActOutcome{Success: false, Message: "should not be called"},
	})
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	act, _ := registry.Get("browser_act")

	res, err := act.Run(ctx, json.RawMessage(`{
		"instruction":"展开 Tours 子节点",
		"selector":"xpath=/html[1]/body[1]/aside[1]/div[1]/div[2]/div[1]/i[1]/svg[1]",
		"method":"click"
	}`))
	if err != nil || res.IsError {
		t.Fatalf("selector act: %v %+v", err, res)
	}
	got := driver.Executed()
	if len(got) != 1 {
		t.Fatalf("executed = %+v, want 1 action", got)
	}
	want := "xpath=/html[1]/body[1]/aside[1]/div[1]/div[2]/div[1]/i[1]"
	if got[0].Selector != want || got[0].Method != "click" {
		t.Fatalf("executed = %+v, want selector %q method click", got[0], want)
	}

	res, err = act.Run(ctx, json.RawMessage(`{"instruction":"x","selector":"#x","method":"explode"}`))
	if err != nil {
		t.Fatalf("invalid method run: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("invalid method res = %+v, want CodeInvalidArgs", res)
	}
}

func TestActExtractScreenshot(t *testing.T) {
	mgr := newManager(t, browser.Config{})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())

	act, _ := registry.Get("browser_act")
	if act.Effect() != agent.EffectRead {
		t.Fatalf("browser_act effect = %v, want Read（免确认）", act.Effect())
	}
	if serial, ok := act.(interface{ Serial() bool }); !ok || !serial.Serial() {
		t.Fatalf("browser_act 应实现 Serial()=true，保证一轮多个 act 不并发乱序")
	}
	res, err := act.Run(ctx, json.RawMessage(`{"instruction":"点击提交"}`))
	if err != nil || res.IsError {
		t.Fatalf("act: %v %+v", err, res)
	}

	extract, _ := registry.Get("browser_extract")
	res, err = extract.Run(ctx, json.RawMessage(`{"instruction":"抽取标题","fields":{"title":"string"}}`))
	if err != nil || res.IsError {
		t.Fatalf("extract: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "Example Domain") {
		t.Fatalf("extract content = %s", res.Content)
	}

	shot, _ := registry.Get("browser_screenshot")
	res, err = shot.Run(ctx, json.RawMessage(`{"full_page":true}`))
	if err != nil || res.IsError {
		t.Fatalf("screenshot: %v %+v", err, res)
	}
	if len(res.Attachments) != 1 || string(res.Attachments[0].Data) != "fake-png" {
		t.Fatalf("attachments = %+v", res.Attachments)
	}
	// 默认配置下截图标记回灌：agent 层再决定模型是否支持视觉。
	if !res.Attachments[0].Feed {
		t.Fatal("screenshot attachment should be marked Feed by default")
	}
}

func TestScreenshotFeedSwitch(t *testing.T) {
	off := false
	mgr := newManager(t, browser.Config{ScreenshotToModel: &off})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	shot, _ := registry.Get("browser_screenshot")
	res, err := shot.Run(ctx, json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("screenshot: %v %+v", err, res)
	}
	if len(res.Attachments) != 1 || res.Attachments[0].Feed {
		t.Fatalf("feed switch off, attachments = %+v", res.Attachments)
	}
}

func TestActFailureAttachesScreenshot(t *testing.T) {
	driver := fake.New(fake.Options{
		Act: &browser.ActOutcome{Success: false, Message: "no action found"},
	})
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	act, _ := registry.Get("browser_act")

	res, err := act.Run(ctx, json.RawMessage(`{"instruction":"点击提交"}`))
	if err != nil {
		t.Fatalf("act run: %v", err)
	}
	if !res.IsError {
		t.Fatalf("act should fail: %+v", res)
	}
	if len(res.Attachments) != 1 || res.Attachments[0].Kind != "image" {
		t.Fatalf("failure screenshot = %+v", res.Attachments)
	}
	if !res.Attachments[0].Feed {
		t.Fatal("failure screenshot should be marked Feed")
	}
	if !strings.Contains(res.Content, "已附上失败时的页面截图") {
		t.Fatalf("content = %q", res.Content)
	}
}

func TestSlotsAreIsolated(t *testing.T) {
	driver := fake.New()
	ws := t.TempDir()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "user-1", SessionID: "session-slots", TaskID: "task-1", WorkspaceDir: ws,
	})
	open, _ := registry.Get("browser_open")

	if res, runErr := open.Run(ctx, json.RawMessage(`{"url":"https://a.example/","slot":1}`)); runErr != nil || res.IsError {
		t.Fatalf("slot 1 open: %v %+v", runErr, res)
	}
	res, runErr := open.Run(ctx, json.RawMessage(`{"url":"https://b.example/","slot":2}`))
	if runErr != nil || res.IsError {
		t.Fatalf("slot 2 open: %v %+v", runErr, res)
	}
	var payload struct {
		Page struct {
			ID   string `json:"id"`
			Slot int    `json:"slot"`
		} `json:"page"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil || payload.Page.Slot != 2 || payload.Page.ID == "" {
		t.Fatalf("slot 2 result = %s", res.Data)
	}

	cfgs := driver.LaunchConfigs()
	if len(cfgs) != 2 {
		t.Fatalf("launches = %d, want 2（两个槽位各自一个 Chrome）", len(cfgs))
	}
	want1 := filepath.Join(statedir.Sub(ws, statedir.Browser), "1")
	want2 := filepath.Join(statedir.Sub(ws, statedir.Browser), "2")
	if cfgs[0].UserDataDir != want1 || cfgs[1].UserDataDir != want2 {
		t.Fatalf("profile dirs = %q / %q, want %q / %q", cfgs[0].UserDataDir, cfgs[1].UserDataDir, want1, want2)
	}
	for _, dir := range []string{want1, want2} {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			t.Fatalf("槽位 profile 目录未创建: %s (%v)", dir, err)
		}
	}

	// 用 slot 2 的 page_id 执行，应当跨槽位找到对应页面而不是报 not_found。
	act, _ := registry.Get("browser_act")
	if res, err := act.Run(ctx, json.RawMessage(`{"instruction":"点一下","page_id":"`+payload.Page.ID+`","selector":"#x"}`)); err != nil || res.IsError {
		t.Fatalf("act on slot 2 page: %v %+v", err, res)
	}

	tabs, _ := registry.Get("browser_tabs")
	res, runErr = tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if runErr != nil || res.IsError {
		t.Fatalf("list: %v %+v", runErr, res)
	}
	for _, want := range []string{"slot 1", "slot 2"} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("list 缺少 %q: %s", want, res.Content)
		}
	}
}

func TestSlotBounds(t *testing.T) {
	mgr := newManager(t, browser.Config{MaxBrowsers: 1})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	open, _ := registry.Get("browser_open")

	if res, err := open.Run(ctx, json.RawMessage(`{"url":"https://a.example/","slot":1}`)); err != nil || res.IsError {
		t.Fatalf("slot 1: %v %+v", err, res)
	}
	// 超过 maxBrowsers：已开满，直接报错而不是静默排队。
	if res, err := open.Run(ctx, json.RawMessage(`{"url":"https://b.example/","slot":2}`)); err != nil {
		t.Fatal(err)
	} else if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("超上限 res = %+v, want CodeInvalidArgs", res)
	}
	// 越界槽位号。
	if res, err := open.Run(ctx, json.RawMessage(`{"url":"https://c.example/","slot":9}`)); err != nil {
		t.Fatal(err)
	} else if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("越界 res = %+v, want CodeInvalidArgs", res)
	}
}

func TestCloseAll(t *testing.T) {
	mgr := newManager(t, browser.Config{})
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), testScope())
	open, _ := registry.Get("browser_open")
	if res, err := open.Run(ctx, json.RawMessage(`{"url":"https://example.com"}`)); err != nil || res.IsError {
		t.Fatal(err, res)
	}
	closeTool, _ := registry.Get("browser_close")
	res, err := closeTool.Run(ctx, json.RawMessage(`{"all":true}`))
	if err != nil || res.IsError {
		t.Fatalf("close all: %v %+v", err, res)
	}
	// 关闭后再次 list 会懒启动一个新的运行时。
	tabs, _ := registry.Get("browser_tabs")
	if res, err := tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`)); err != nil || res.IsError {
		t.Fatalf("relaunch: %v %+v", err, res)
	}
}

// 回归：用户手动关掉 Chrome 窗口后，原本所有 browser_* 调用都会一直报
// "stagehand CDP connection closed"——因为 Manager 缓存着一个已经死掉的运行时，
// 既不复用不了也不重启。现在应当丢弃死运行时、重新拉起浏览器，并让这次调用成功。
func TestRelaunchAfterBrowserWindowClosed(t *testing.T) {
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
	ctx := agent.WithScope(context.Background(), testScope())
	open, _ := registry.Get("browser_open")
	tabs, _ := registry.Get("browser_tabs")

	res, err := open.Run(ctx, json.RawMessage(`{"url":"https://example.com/"}`))
	if err != nil || res.IsError {
		t.Fatalf("首次 open: %v %+v", err, res)
	}
	if driver.Launches() != 1 {
		t.Fatalf("launches = %d, want 1", driver.Launches())
	}

	// 用户手动关掉浏览器窗口。
	driver.Kill()

	// 带着旧的 page_id 再打开：旧页面已经没了，应当重启浏览器并成功打开。
	res, err = open.Run(ctx, json.RawMessage(`{"url":"https://example.com/next","page_id":"page-1"}`))
	if err != nil || res.IsError {
		t.Fatalf("关窗口后 open: %v %+v", err, res)
	}
	if driver.Launches() != 2 {
		t.Fatalf("launches = %d, want 2（应当重新启动浏览器）", driver.Launches())
	}
	if strings.Contains(res.Content, "page_id=page-1") {
		t.Fatalf("不应继续引用已经失效的 page-1: %s", res.Content)
	}

	// list 也不该再静默返回空页表。
	driver.Kill()
	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatalf("关窗口后 list: %v %+v", err, res)
	}
	if driver.Launches() != 3 {
		t.Fatalf("launches = %d, want 3", driver.Launches())
	}
	if !strings.Contains(res.Content, "page-") {
		t.Fatalf("list 应当列出新浏览器的标签: %s", res.Content)
	}
}

func TestConfigDuration(t *testing.T) {
	var cfg struct {
		Idle string `json:"idle"`
	}
	_ = cfg
	raw := []byte(`{"enabled":true,"idleTimeout":"2m","actTimeout":5000}`)
	var c browser.Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := c.IdleTimeout.D(); got != 2*time.Minute {
		t.Fatalf("idle = %v", got)
	}
	if got := c.ActTimeout.D(); got != 5*time.Second {
		t.Fatalf("act = %v", got)
	}
}

// ── 模型桥 ─────────────────────────────────────

type stubProvider struct {
	texts []string
	calls int
}

func (s *stubProvider) Name() string { return "stub" }

func (s *stubProvider) Chat(context.Context, llm.Request) (<-chan llm.Frame, error) {
	text := s.texts[len(s.texts)-1]
	if s.calls < len(s.texts) {
		text = s.texts[s.calls]
	}
	s.calls++
	ch := make(chan llm.Frame, 2)
	ch <- llm.ContentFrame(text)
	ch <- llm.UsageFrame(llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15})
	close(ch)
	return ch, nil
}

func TestGenerateParsesStructuredJSON(t *testing.T) {
	stub := &stubProvider{texts: []string{"```json\n{\"title\":\"Hello\"}\n```"}}
	gen := browser.NewGenerate(func() (browser.Model, error) {
		return browser.Model{Provider: stub, Model: "stub"}, nil
	})
	resp, err := gen(context.Background(), browser.GenerateRequest{
		Messages: []browser.GenerateMessage{{Role: "user", Parts: []browser.GeneratePart{{Type: "text", Text: "hi"}}}},
		Schema:   json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if string(resp.Structured) != `{"title":"Hello"}` {
		t.Fatalf("structured = %s", resp.Structured)
	}
	if resp.Usage.TotalTokens != 15 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestGenerateRepairsOnce(t *testing.T) {
	stub := &stubProvider{texts: []string{"not json", `{"ok":true}`}}
	gen := browser.NewGenerate(func() (browser.Model, error) {
		return browser.Model{Provider: stub, Model: "stub"}, nil
	})
	resp, err := gen(context.Background(), browser.GenerateRequest{
		Schema: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if string(resp.Structured) != `{"ok":true}` {
		t.Fatalf("structured = %s", resp.Structured)
	}
	if stub.calls != 2 {
		t.Fatalf("calls = %d, want 2", stub.calls)
	}
}

func TestGenerateRepairsSchemaMismatch(t *testing.T) {
	stub := &stubProvider{texts: []string{`{"count":"three"}`, `{"count":3}`}}
	gen := browser.NewGenerate(func() (browser.Model, error) {
		return browser.Model{Provider: stub, Model: "stub"}, nil
	})
	resp, err := gen(context.Background(), browser.GenerateRequest{
		Schema: json.RawMessage(`{
          "type":"object",
          "properties":{"count":{"type":"integer"}},
          "required":["count"],
          "additionalProperties":false
        }`),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if string(resp.Structured) != `{"count":3}` {
		t.Fatalf("structured = %s", resp.Structured)
	}
	if stub.calls != 2 {
		t.Fatalf("calls = %d, want 2", stub.calls)
	}
}

func TestLaunchConfigUsesAbsolutePaths(t *testing.T) {
	// Chrome 不会为相对的 --user-data-dir 创建 profile，也不会监听调试端口，
	// Stagehand 只能等到超时。Manager 必须在交给驱动前把路径转成绝对路径。
	t.Chdir(t.TempDir())
	driver := fake.New()
	mgr, err := browser.New(browser.Config{
		Enabled:      true,
		ProfileRoot:  filepath.Join("relative", "profiles"),
		DownloadsDir: filepath.Join("relative", "downloads"),
	}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID:       "user-1",
		SessionID:    "session-abs",
		TaskID:       "task-1",
		WorkspaceDir: filepath.Join("relative", "workspace"),
	})
	open, _ := registry.Get("browser_open")
	if res, runErr := open.Run(ctx, json.RawMessage(`{"url":"https://a.example/"}`)); runErr != nil || res.IsError {
		t.Fatalf("open: %v %+v", runErr, res)
	}
	launches := driver.LaunchConfigs()
	if len(launches) != 1 {
		t.Fatalf("launches = %d, want 1", len(launches))
	}
	if !filepath.IsAbs(launches[0].UserDataDir) {
		t.Errorf("UserDataDir = %q, want absolute", launches[0].UserDataDir)
	}
	if !filepath.IsAbs(launches[0].DownloadsDir) {
		t.Errorf("DownloadsDir = %q, want absolute", launches[0].DownloadsDir)
	}
}

var _ provider.Provider = (*stubProvider)(nil)

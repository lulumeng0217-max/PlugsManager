package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func writeFlowFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name+".flow.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write flow: %v", err)
	}
}

func flowToolContext(t *testing.T) context.Context {
	t.Helper()
	return agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "user-1", SessionID: "session-flow", TaskID: "task-flow", WorkspaceDir: t.TempDir(),
	})
}

func newFlowManager(t *testing.T, flowDir string, driver *fake.Driver) (*browser.Manager, agent.Tool) {
	t.Helper()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: flowDir}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow")
	return mgr, tool
}

type flowStepView struct {
	ID     string `json:"id"`
	Via    string `json:"via"`
	Tokens int    `json:"tokens"`
	Error  string `json:"error"`
}

type flowPayload struct {
	OK bool `json:"ok"`
	// dry_run 才有：缺失的选择器、以及在当前页面无法校验的步数。
	Missing    []string `json:"missing"`
	Unverified int      `json:"unverified"`
	Result     struct {
		OK    bool           `json:"ok"`
		Error string         `json:"error"`
		Steps []flowStepView `json:"steps"`
	} `json:"result"`
}

func runFlow(t *testing.T, ctx context.Context, tool agent.Tool, args string) flowPayload {
	t.Helper()
	res, err := tool.Run(ctx, json.RawMessage(args))
	if err != nil {
		t.Fatalf("browser_flow: %v", err)
	}
	if res.Code == agent.CodeInvalidArgs {
		t.Fatalf("browser_flow invalid args: %s", res.Content)
	}
	var payload flowPayload
	if len(res.Data) > 0 {
		if err := json.Unmarshal(res.Data, &payload); err != nil {
			t.Fatalf("解析结果失败: %v (%s)", err, res.Data)
		}
	}
	return payload
}

func TestFlowSelectorPathWritesLockAndReplays(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "demo", `{
  "version": 1,
  "name": "demo",
  "start": "https://example.com/",
  "steps": [
    {"id": "click", "do": "click", "selector": "#btn", "fallback": {"act": "点击按钮"}},
    {"id": "items", "do": "texts", "selector": "#list"},
    {"id": "check", "do": "assert", "from": "items", "op": "contains", "value": "Home"}
  ]
}`)

	driver := fake.New(fake.Options{
		StrictSelectors: true,
		// 如果走了推理兜底，会拿到失败结果；用它证明 selector 路径没有调用模型。
		Act: &browser.ActOutcome{Success: false, Message: "should not be called"},
		Selectors: map[string]fake.SelectorState{
			"#btn":  {Count: 1, Visible: true},
			"#list": {Count: 2, Texts: []string{"Home", "About"}},
		},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	first := runFlow(t, ctx, tool, `{"flow":"demo"}`)
	if !first.OK || !first.Result.OK {
		t.Fatalf("first run failed: %+v", first)
	}

	lockPath := filepath.Join(dir, "demo.lock.json")
	lockRaw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("lock 未生成: %v", err)
	}
	if !strings.Contains(string(lockRaw), `"click"`) {
		t.Fatalf("lock 内容缺少 click: %s", lockRaw)
	}

	second := runFlow(t, ctx, tool, `{"flow":"demo"}`)
	if !second.OK || !second.Result.OK {
		t.Fatalf("second run failed: %+v", second)
	}
	var clickVia string
	for _, st := range second.Result.Steps {
		if st.ID == "click" {
			clickVia = st.Via
			if st.Tokens != 0 {
				t.Fatalf("第二次 click 不应消耗 token: %+v", st)
			}
		}
	}
	if clickVia != "selector" {
		t.Fatalf("第二次 click via = %q, want selector", clickVia)
	}
}

func TestFlowFallbackLearnsNewSelector(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "learn", `{
  "version": 1,
  "name": "learn",
  "start": "https://example.com/",
  "steps": [
    {"id": "click", "do": "click", "selector": "#gone", "fallback": {"act": "点击真正的按钮"}}
  ]
}`)

	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已执行",
			Actions: []browser.ObserveAction{{Selector: "#real", Method: "click"}},
			Usage:   llm.Usage{TotalTokens: 99},
		},
		Selectors: map[string]fake.SelectorState{"#real": {Count: 1, Visible: true}},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	first := runFlow(t, ctx, tool, `{"flow":"learn"}`)
	if !first.OK || !first.Result.OK {
		t.Fatalf("first run: %+v", first)
	}
	firstClick := stepByID(t, first, "click")
	if firstClick.Via != "act" || firstClick.Tokens != 99 {
		t.Fatalf("第一次应走 fallback act: %+v", firstClick)
	}

	second := runFlow(t, ctx, tool, `{"flow":"learn"}`)
	if !second.OK || !second.Result.OK {
		t.Fatalf("second run: %+v", second)
	}
	secondClick := stepByID(t, second, "click")
	if secondClick.Via != "selector" || secondClick.Tokens != 0 {
		t.Fatalf("第二次应走 lock 回放: %+v", secondClick)
	}
}

func stepByID(t *testing.T, p flowPayload, id string) flowStepView {
	t.Helper()
	for _, st := range p.Result.Steps {
		if st.ID == id {
			return st
		}
	}
	t.Fatalf("找不到 step %q: %+v", id, p.Result.Steps)
	return flowStepView{}
}

func TestFlowDryRunReportsMissingSelectors(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "dry", `{
  "version": 1,
  "name": "dry",
  "start": "https://example.com/",
  "steps": [
    {"id": "click", "do": "click", "selector": "#nope"},
    {"id": "read", "do": "text", "selector": "#exists"}
  ]
}`)

	driver := fake.New(fake.Options{
		Selectors: map[string]fake.SelectorState{"#exists": {Count: 1, Text: "ok"}},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	payload := runFlow(t, ctx, tool, `{"flow":"dry","dry_run":true}`)
	if payload.OK {
		t.Fatal("dry_run 有缺失 selector 时 ok 应为 false")
	}
	if len(payload.Result.Steps) != 0 {
		t.Fatalf("dry_run 不应执行步骤: %+v", payload.Result.Steps)
	}
	res, err := tool.Run(ctx, json.RawMessage(`{"flow":"dry","dry_run":true}`))
	if err != nil || res.IsError {
		t.Fatalf("dry_run: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "#nope") {
		t.Fatalf("dry_run 应列出缺失 selector: %s", res.Content)
	}
	if strings.Contains(res.Content, "#exists") {
		t.Fatalf("已存在的 selector 不应报缺失: %s", res.Content)
	}
}

func TestFlowDryRunMarksLaterStepsUnverified(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "dry2", `{
  "version": 1,
  "name": "dry2",
  "start": "https://example.com/",
  "steps": [
    {"id": "ready", "do": "waitfor", "selector": "#shell"},
    {"id": "open", "do": "click", "fallback": {"act": "点击菜单"}},
    {"id": "read", "do": "text", "selector": "#later"}
  ]
}`)

	driver := fake.New(fake.Options{
		Selectors: map[string]fake.SelectorState{"#shell": {Count: 1, Visible: true}},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	payload := runFlow(t, ctx, tool, `{"flow":"dry2","dry_run":true}`)
	if !payload.OK {
		t.Fatalf("首页上的 selector 存在时 dry_run 应当 ok: %+v", payload)
	}
	if len(payload.Missing) != 0 {
		t.Fatalf("missing = %v, want none", payload.Missing)
	}
	// open 没有 selector，本身不算缺；它执行完页面就变了，所以只有 read 被记为 unverified。
	if payload.Unverified != 1 {
		t.Fatalf("unverified = %d, want 1", payload.Unverified)
	}
}

func TestFlowEnforcesAllowedDomains(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "evil", `{
  "version": 1,
  "name": "evil",
  "start": "https://evil.test/",
  "steps": [{"id": "wait", "do": "wait", "timeout_ms": 1}]
}`)
	driver := fake.New()
	mgr, err := browser.New(browser.Config{
		Enabled: true, FlowsDir: dir, AllowedDomains: []string{"example.com"},
	}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow")
	ctx := flowToolContext(t)

	payload := runFlow(t, ctx, tool, `{"flow":"evil"}`)
	if payload.OK || payload.Result.OK {
		t.Fatalf("越界域名应当失败: %+v", payload)
	}
	if !strings.Contains(payload.Result.Error, "blocked") && !strings.Contains(payload.Result.Error, "denied") {
		t.Fatalf("错误应说明域名被拒: %s", payload.Result.Error)
	}
}

func TestFlowExtractUsesCache(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "cache", `{
  "version": 1,
  "name": "cache",
  "start": "https://example.com/",
  "steps": [{"id": "read", "do": "extract", "instruction": "抽取标题"}]
}`)
	driver := fake.New(fake.Options{Extract: map[string]any{"title": "Example Domain"}})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	first := runFlow(t, ctx, tool, `{"flow":"cache"}`)
	if !first.OK || !first.Result.OK {
		t.Fatalf("first run: %+v", first)
	}
	if got := stepByID(t, first, "read").Via; got != "extract" {
		t.Fatalf("第一次 extract via = %q", got)
	}

	second := runFlow(t, ctx, tool, `{"flow":"cache"}`)
	if !second.OK || !second.Result.OK {
		t.Fatalf("second run: %+v", second)
	}
	if got := stepByID(t, second, "read").Via; got != "cache" {
		t.Fatalf("第二次 extract 应命中缓存: %q", got)
	}

	// refresh 必须绕过缓存：日报类流程靠它拿新数据。
	third := runFlow(t, ctx, tool, `{"flow":"cache","refresh":true}`)
	if !third.OK || !third.Result.OK {
		t.Fatalf("refresh run: %+v", third)
	}
	if got := stepByID(t, third, "read").Via; got != "extract" {
		t.Fatalf("refresh 应绕过缓存: %q", got)
	}
}

// wait / goto(navigation) / upload 步骤要真的落到驱动上。
func TestFlowWaitNavigationAndUploadSteps(t *testing.T) {
	dir := t.TempDir()
	workspace := t.TempDir()
	cover := filepath.Join(workspace, "cover.png")
	if err := os.WriteFile(cover, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFlowFile(t, dir, "media", `{
  "version": 1,
  "name": "media",
  "start": "https://example.com/",
  "steps": [
    {"id": "reload", "do": "goto", "navigation": "reload"},
    {"id": "idle", "do": "wait", "state": "networkidle"},
    {"id": "ready", "do": "wait", "expression": "window.ready === true"},
    {"id": "up", "do": "upload", "selector": "input[type=file]", "values": ["%cover%"]}
  ]
}`)
	driver := fake.New()
	_, tool := newFlowManager(t, dir, driver)
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "user-1", SessionID: "session-flow", TaskID: "task-flow", WorkspaceDir: workspace,
	})
	reqRaw, err := json.Marshal(map[string]any{"flow": "media", "vars": map[string]string{"cover": cover}})
	if err != nil {
		t.Fatal(err)
	}
	payload := runFlow(t, ctx, tool, string(reqRaw))
	if !payload.OK || !payload.Result.OK {
		t.Fatalf("run: %+v", payload)
	}

	reloaded := false
	for _, nav := range driver.Navigations() {
		if nav == "reload" {
			reloaded = true
		}
	}
	if !reloaded {
		t.Fatalf("navigation 步没有刷新页面: %v", driver.Navigations())
	}
	waits := driver.Waits()
	if len(waits) != 2 || waits[0] != "load:networkidle" || waits[1] != "func:window.ready === true" {
		t.Fatalf("waits = %v", waits)
	}
	got := driver.Executed()
	if len(got) != 1 || got[0].Method != "upload" {
		t.Fatalf("executed = %+v", got)
	}
	if len(got[0].Arguments) != 1 || got[0].Arguments[0] != cover {
		t.Fatalf("upload path = %v, want %s", got[0].Arguments, cover)
	}
}

// upload 步骤同样只能读工作区内的文件：flow 文件不能变成读任意本地文件的口子。
func TestFlowUploadRejectsOutsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	workspace := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFlowFile(t, dir, "up", `{
  "version": 1,
  "name": "up",
  "start": "https://example.com/",
  "steps": [{"id": "up", "do": "upload", "selector": "input[type=file]", "values": ["%file%"]}]
}`)
	driver := fake.New()
	_, tool := newFlowManager(t, dir, driver)
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "user-1", SessionID: "session-flow", TaskID: "task-flow", WorkspaceDir: workspace,
	})
	reqRaw, err := json.Marshal(map[string]any{"flow": "up", "vars": map[string]string{"file": outside}})
	if err != nil {
		t.Fatal(err)
	}
	payload := runFlow(t, ctx, tool, string(reqRaw))
	if payload.OK || payload.Result.OK {
		t.Fatalf("工作区外的文件不该上传成功: %+v", payload)
	}
	if !strings.Contains(payload.Result.Error, "工作区") {
		t.Fatalf("错误信息应说明工作区限制: %q", payload.Result.Error)
	}
	if got := driver.Executed(); len(got) != 0 {
		t.Fatalf("不该发生上传: %+v", got)
	}
}

func TestFlowRejectsMissingVar(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "vars", `{
  "version": 1,
  "name": "vars",
  "steps": [
    {"id": "fill", "do": "fill", "selector": "#q", "value": "%keyword%"}
  ]
}`)
	driver := fake.New()
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	res, err := tool.Run(ctx, json.RawMessage(`{"flow":"vars"}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.IsError || res.Code != agent.CodeInvalidArgs {
		t.Fatalf("缺变量应返回 invalid_args: %+v", res)
	}
	if !strings.Contains(res.Content, "keyword") {
		t.Fatalf("错误应指出缺哪个变量: %s", res.Content)
	}
}

// C2：宿主的协作检查点在两步之间报告有新指令，flow 在下一步之前收尾。
// 已执行的步骤保留在结果里，结果不算失败，code 是 yielded_to_new_instruction。
func TestFlowYieldsToPendingSteerBetweenSteps(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "demo", `{
  "version": 1,
  "name": "demo",
  "start": "https://example.com/",
  "steps": [
    {"id": "fill_a", "do": "fill", "selector": "#a", "value": "33333"},
    {"id": "submit", "do": "click", "selector": "#btn"}
  ]
}`)
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors: map[string]fake.SelectorState{
			"#a":   {Count: 1, Visible: true},
			"#btn": {Count: 1, Visible: true},
		},
	})
	_, tool := newFlowManager(t, dir, driver)
	probes := 0
	ctx := agent.WithSteerProbe(flowToolContext(t), func(context.Context) bool {
		probes++
		return probes >= 2 // 第一步之前没有新指令，第二步之前有
	})

	res, err := tool.Run(ctx, json.RawMessage(`{"flow":"demo"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || res.Code != "yielded_to_new_instruction" {
		t.Fatalf("result = %+v, want a yielded (non-error) result", res)
	}
	if !strings.Contains(res.Content, "submit") {
		t.Fatalf("content must name the step it stopped before: %s", res.Content)
	}
	var payload struct {
		Result struct {
			Yielded       bool           `json:"yielded"`
			YieldedBefore string         `json:"yieldedBefore"`
			Steps         []flowStepView `json:"steps"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(payload.Result.Steps))
	for _, st := range payload.Result.Steps {
		ids = append(ids, st.ID)
	}
	if !payload.Result.Yielded || payload.Result.YieldedBefore != "submit" || strings.Join(ids, ",") != "start,fill_a" {
		t.Fatalf("payload = %+v", payload.Result)
	}
}
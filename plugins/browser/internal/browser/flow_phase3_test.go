package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func TestFlowBatchRunsSlotsInParallel(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "demo", `{
  "version": 1,
  "name": "demo",
  "start": "https://example.com/",
  "steps": [{"id": "click", "do": "click", "selector": "#btn"}]
}`)
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#btn": {Count: 1, Visible: true}},
	})
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: dir}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow_batch")
	ctx := flowToolContext(t)

	res, err := tool.Run(ctx, json.RawMessage(`{
  "runs": [
    {"flow":"demo","slot":1},
    {"flow":"demo","slot":2}
  ],
  "concurrency": 2
}`))
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if res.IsError {
		t.Fatalf("batch failed: %s", res.Content)
	}
	var payload struct {
		OK      bool `json:"ok"`
		Total   int  `json:"total"`
		OKCount int  `json:"okCount"`
		Runs    []struct {
			Flow string `json:"flow"`
			Slot int    `json:"slot"`
			OK   bool   `json:"ok"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !payload.OK || payload.OKCount != 2 || payload.Total != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.Runs[0].Slot == payload.Runs[1].Slot {
		t.Fatalf("两个 run 应落在不同槽位: %+v", payload.Runs)
	}
}

type stubMessages struct {
	msgs []agent.Message
}

func (s *stubMessages) List(context.Context, string) ([]llm.Message, error)  { return nil, nil }
func (s *stubMessages) Append(context.Context, string, ...llm.Message) error { return nil }
func (s *stubMessages) Save(context.Context, *agent.Message) error           { return nil }
func (s *stubMessages) Find(context.Context, string) (agent.Message, error) {
	return agent.Message{}, nil
}
func (s *stubMessages) ListByTask(context.Context, string) ([]agent.Message, error) {
	return nil, nil
}
func (s *stubMessages) ListVisible(context.Context, string) ([]agent.Message, error) {
	return s.msgs, nil
}
func (s *stubMessages) RecentForLLM(context.Context, string, int) ([]llm.Message, error) {
	return nil, nil
}
func (s *stubMessages) ListRange(context.Context, string, uint64, uint64) ([]agent.Message, error) {
	return nil, nil
}
func (s *stubMessages) UpdateUsage(context.Context, string, int, int, int, string) error {
	return nil
}

func TestFlowRecordBuildsSkeletonFromMessages(t *testing.T) {
	dir := t.TempDir()
	driver := fake.New()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: dir}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow_record")

	ok := true
	bad := false
	store := &stubMessages{msgs: []agent.Message{
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_open", Arguments: `{"url":"https://example.com/"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: "已打开"},
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_act", Arguments: `{"selector":"#btn","method":"click","instruction":"点击按钮"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: "Action [click] performed successfully"},
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_act", Arguments: `{"instruction":"没有 selector 的动作"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: "Action [click] performed successfully"},
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_act", Arguments: `{"instruction":"失败的动作"}`},
		{Role: agent.MessageTool, ToolSuccess: &bad, Content: "动作未成功：No action found"},
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_extract", Arguments: `{"instruction":"抽取标题"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: `{"title":"Example"}`},
	}}
	ctx := agent.WithDeps(flowToolContext(t), agent.Deps{Messages: store})

	res, err := tool.Run(ctx, json.RawMessage(`{"name":"recorded","location":"global"}`))
	if err != nil || res.IsError {
		t.Fatalf("record: %v %+v", err, res)
	}
	path := filepath.Join(dir, "recorded.flow.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("flow 未生成: %v; content=%s", err, res.Content)
	}
	var f browser.Flow
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse flow: %v", err)
	}
	if f.Start != "https://example.com/" {
		t.Fatalf("start = %q", f.Start)
	}
	if len(f.Steps) != 3 {
		t.Fatalf("steps = %d, want 3 (%s)", len(f.Steps), raw)
	}
	if f.Steps[0].Do != "click" || f.Steps[0].Selector != "#btn" || f.Steps[0].Fallback == nil {
		t.Fatalf("click step = %+v", f.Steps[0])
	}
	// 没有 selector 的 act 录成 fallback-only 步骤：首次执行时学选择器。
	if f.Steps[1].Do != "click" || f.Steps[1].Selector != "" ||
		f.Steps[1].Fallback == nil || f.Steps[1].Fallback.Act != "没有 selector 的动作" {
		t.Fatalf("fallback-only step = %+v", f.Steps[1])
	}
	if f.Steps[2].Do != "extract" || f.Steps[2].Instruction != "抽取标题" {
		t.Fatalf("extract step = %+v", f.Steps[2])
	}
	if !strings.Contains(res.Content, "跳过的调用（1）") || !strings.Contains(res.Content, "失败的动作") {
		t.Fatalf("content 应说明跳过了哪一次调用、为什么: %s", res.Content)
	}
}

// flowsDir 是相对路径时，工具结果必须给绝对路径：否则模型会把 "flows\\x.flow.json"
// 当成工作区里的文件，read_file 永远找不到。
func TestFlowRecordReturnsAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	driver := fake.New()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: dir}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow_record")

	ok := true
	store := &stubMessages{msgs: []agent.Message{
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_open", Arguments: `{"url":"https://example.com/"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: "已打开"},
		{Role: agent.MessageAssistant, Type: agent.MessageToolCall, ToolName: "browser_act", Arguments: `{"instruction":"点按钮"}`},
		{Role: agent.MessageTool, ToolSuccess: &ok, Content: "ok"},
	}}
	ctx := agent.WithDeps(flowToolContext(t), agent.Deps{Messages: store})

	// session_id="current" 是模型常见写法，应当等价于省略。
	res, err := tool.Run(ctx, json.RawMessage(`{"name":"aliased","session_id":"current"}`))
	if err != nil || res.IsError {
		t.Fatalf("record: %v %+v", err, res)
	}
	var data struct {
		Path            string `json:"path"`
		FallbackSteps   int    `json:"fallbackSteps"`
		InsideWorkspace bool   `json:"insideWorkspace"`
	}
	if err := json.Unmarshal(res.Data, &data); err != nil {
		t.Fatalf("parse data: %v", err)
	}
	if !filepath.IsAbs(data.Path) {
		t.Fatalf("path 应为绝对路径: %q", data.Path)
	}
	// 默认写工作区：<workspace>/flows/<name>.flow.json，可以直接编辑；不写全局 flowsDir。
	scope, _ := agent.ScopeFromContext(ctx)
	ws := scope.WorkspaceDir
	if !strings.EqualFold(filepath.Dir(data.Path), filepath.Join(ws, "flows")) {
		t.Fatalf("path 应在工作区 flows/ 下: %q (workspace=%q)", data.Path, ws)
	}
	if !data.InsideWorkspace {
		t.Fatalf("默认录制应写在工作区内")
	}
	if _, err := os.Stat(filepath.Join(dir, "aliased.flow.json")); err == nil {
		t.Fatalf("默认录制不应写到全局 flowsDir")
	}
	if data.FallbackSteps != 1 {
		t.Fatalf("fallbackSteps = %d, want 1", data.FallbackSteps)
	}
	if _, err := os.Stat(data.Path); err != nil {
		t.Fatalf("flow 未落盘: %v", err)
	}
	if !strings.Contains(res.Content, data.Path) {
		t.Fatalf("content 应带绝对路径: %s", res.Content)
	}
}

// name 直接拼进 flows 目录，不挡住 ../ 会写到目录外。
func TestFlowRecordRejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	driver := fake.New()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: dir}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("browser_flow_record")
	ctx := agent.WithDeps(flowToolContext(t), agent.Deps{Messages: &stubMessages{}})

	for _, name := range []string{"../escape", `..\\escape`, "a/b", `C:\\tmp\\x`} {
		res, err := tool.Run(ctx, json.RawMessage(`{"name":`+strconv.Quote(name)+`}`))
		if err != nil {
			t.Fatalf("%q: run err = %v", name, err)
		}
		if !res.IsError || res.Code != agent.CodeInvalidArgs {
			t.Fatalf("%q 应被拒绝: %+v", name, res)
		}
	}
}

// 相对 flowsDir 在 Manager 里统一转绝对路径，日志和结果都不再出现歧义写法。
func TestManagerNormalizesFlowsDir(t *testing.T) {
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: "flows"}, browser.Deps{Driver: fake.New()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	if got := mgr.Config().FlowsDir; !filepath.IsAbs(got) {
		t.Fatalf("FlowsDir 未转绝对路径: %q", got)
	}
}

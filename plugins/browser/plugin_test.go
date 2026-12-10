package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/core/kernel"
	"gitee.com/meng-cl/goagent/core/pluginmgr"
	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
	"gitee.com/meng-cl/goagent/plugins/extproc"
	"gitee.com/meng-cl/goagent/plugins/host"
	"gitee.com/meng-cl/goagent/plugins/proto/pluginv1"
	"gitee.com/meng-cl/goagent/plugins/sdk"
)

// 测试二进制自己扮演插件:PLUGIN_BROWSER_FAKE=1 时用假驱动运行 browser 插件;
// PLUGIN_BROWSER_FAKE=gen 时运行一个只用来验证 hostGenerate 转换的插件。

const helperEnv = "PLUGIN_BROWSER_FAKE"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "gen":
		err := sdk.Serve(sdk.Plugin{Name: "gen", Tools: []sdk.Tool{{
			Name: "gen", Effect: sdk.EffectRead,
			Run: func(ctx context.Context, call *sdk.Call) (*sdk.Result, error) {
				temp := 0.25
				resp, err := hostGenerate(nil, func() string { return "m-browser" })(browser.WithCaller(ctx, call.Host), browser.GenerateRequest{
					System: "sys", SchemaName: "S", ToolChoice: "auto", Temperature: &temp,
					Schema: json.RawMessage(`{"type":"object"}`),
					Messages: []browser.GenerateMessage{{Role: "user", Parts: []browser.GeneratePart{
						{Type: "text", Text: "hello"},
						{Type: "image", MIMEType: "image/png", DataBase64: "AQID"},
					}}},
					Tools: []browser.GenerateTool{{Name: "t", Description: "d", Schema: json.RawMessage(`{}`)}},
				})
				if err != nil {
					return nil, err
				}
				return sdk.Text(fmt.Sprintf("%s|%s|%d", resp.Text, resp.Structured, resp.Usage.TotalTokens)), nil
			},
		}}})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	default:
		err := sdk.Serve(newPlugin(Options{NewDriver: func() browser.Driver { return fake.New() }}))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	}
}

const wait = 15 * time.Second

type leaser struct {
	mu   sync.Mutex
	dirs map[string]int
}

func (l *leaser) LeaseReadRoot(dir string) (func(), error) {
	l.mu.Lock()
	l.dirs[dir]++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.dirs[dir]--
		l.mu.Unlock()
	}, nil
}

func (l *leaser) count(dir string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dirs[dir]
}

// capture 记录宿主收到的生成请求。
type capture struct {
	mu  sync.Mutex
	req llm.Request
}

func (c *capture) Name() string { return "capture" }
func (c *capture) Chat(_ context.Context, req llm.Request) (<-chan llm.Frame, error) {
	c.mu.Lock()
	c.req = req
	c.mu.Unlock()
	ch := make(chan llm.Frame, 2)
	ch <- llm.ContentFrame(`{"answer":42}`)
	ch <- llm.UsageFrame(llm.Usage{TotalTokens: 9})
	close(ch)
	return ch, nil
}

type env struct {
	t        *testing.T
	root     *kernel.Context
	reg      *agent.Registry
	agents   *host.SubagentTypes
	lease    *leaser
	cap      *capture
	dir      string
	flowsDir string
	logs     *strings.Builder
	logMu    sync.Mutex
	prompts  *host.PromptSections
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{t: t, root: kernel.NewRoot(), reg: agent.NewRegistry(), lease: &leaser{dirs: map[string]int{}},
		cap: &capture{}, dir: dir, flowsDir: filepath.Join(dir, "flows"), logs: &strings.Builder{}}
	must(t, kernel.Provide(e.root, host.KeyTools, host.NewTools(e.reg)))
	must(t, kernel.Provide(e.root, host.KeyFSScope, host.NewFSScope(e.lease)))
	must(t, kernel.Provide(e.root, host.KeyLLM, host.NewLLM(func(id string) (host.Model, error) {
		return host.Model{Provider: e.cap, Model: "api-" + id}, nil
	})))
	e.agents = host.NewSubagentTypes(nil)
	must(t, kernel.Provide(e.root, host.KeySubagents, host.NewSubagents(e.agents, e.reg, nil)))
	e.prompts = host.NewPromptSections()
	must(t, kernel.Provide(e.root, host.KeyPrompt, host.Prompt(e.prompts)))
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) writeConfig(enabled bool) string {
	cfg := map[string]any{"enabled": enabled, "headless": true, "flowsDir": e.flowsDir, "maxPages": 4}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(e.dir, "browser.json")
	must(e.t, os.WriteFile(path, b, 0o644))
	return path
}

func (e *env) start(mode, configFile string, inject ...string) (pluginmgr.Instance, error) {
	r := pluginmgr.Row{ID: "browser", Plugin: "browser", Transport: pluginmgr.TransportStdio,
		Exec:   pluginmgr.ExecSpec{Command: []string{os.Args[0]}, Env: map[string]string{helperEnv: mode}},
		Inject: inject}
	if configFile != "" {
		must(e.t, yaml.Unmarshal([]byte("configFile: '"+filepath.ToSlash(configFile)+"'\n"), &r.Config))
	}
	runner := &extproc.Runner{Logger: slog.New(slog.NewTextHandler(lockedWriter{&e.logMu, e.logs}, nil)),
		HandshakeTimeout: wait, StopGrace: 2 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	inst, err := runner.Run(ctx, pluginmgr.Spec{Row: r}, e.root)
	if err == nil {
		e.t.Cleanup(func() {
			sctx, scancel := context.WithTimeout(context.Background(), wait)
			defer scancel()
			_ = inst.Stop(sctx)
		})
	}
	return inst, err
}

func (e *env) mustStart() pluginmgr.Instance {
	e.t.Helper()
	inst, err := e.start("1", e.writeConfig(true), "tools", "llm", "fsscope", "prompt", "subagents")
	if err != nil {
		e.logMu.Lock()
		defer e.logMu.Unlock()
		e.t.Fatalf("start: %v\n%s", err, e.logs.String())
	}
	return inst
}

func scopeCtx(session string, dir string) context.Context {
	return agent.WithScope(context.Background(), agent.RequestScope{
		TraceID: "tr", SessionID: session, UserID: "u", TaskID: "t", WorkspaceDir: dir,
	})
}

func (e *env) run(ctx context.Context, tool, args string) agent.ToolResult {
	e.t.Helper()
	tl, ok := e.reg.Get(tool)
	if !ok {
		e.t.Fatalf("tool %q not registered", tool)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	res, err := tl.Run(ctx, json.RawMessage(args))
	if err != nil {
		e.t.Fatalf("%s: %v", tool, err)
	}
	return res
}

// 进程外插件提供的工具与 browser.Manager.Register 登记的工具一一对应,形状相同。
func TestToolsMatchInProcessRegistration(t *testing.T) {
	e := newEnv(t)
	e.mustStart()

	cfg, err := browser.LoadConfig(e.writeConfig(true))
	must(t, err)
	mgr, err := browser.New(cfg, browser.Deps{Driver: fake.New()})
	must(t, err)
	defer mgr.Close()
	want := agent.NewRegistry()
	must(t, mgr.Register(want))

	var gotNames, wantNames []string
	for _, tl := range e.reg.List() {
		gotNames = append(gotNames, tl.Name())
	}
	for _, tl := range want.List() {
		wantNames = append(wantNames, tl.Name())
		got, ok := e.reg.Get(tl.Name())
		if !ok {
			continue
		}
		if got.Effect() != tl.Effect() || got.Description() != tl.Description() || string(got.Schema()) != string(tl.Schema()) {
			t.Errorf("%s: shape differs", tl.Name())
		}
		wt, wantTimer := tl.(agent.ToolTimer)
		gt, gotTimer := got.(agent.ToolTimer)
		if wantTimer != gotTimer || (wantTimer && wt.ToolTimeout().Milliseconds() != gt.ToolTimeout().Milliseconds()) {
			t.Errorf("%s: timeout differs", tl.Name())
		}
		_, wantSerial := tl.(interface{ Serial() bool })
		_, gotSerial := got.(interface{ Serial() bool })
		if wantSerial != gotSerial {
			t.Errorf("%s: serial differs", tl.Name())
		}
	}
	sort.Strings(gotNames)
	sort.Strings(wantNames)
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") || len(wantNames) != 13 {
		t.Fatalf("tools = %v, want %v", gotNames, wantNames)
	}
}

// 进程外插件贡献子 Agent:宿主登记的名字、工具白名单与提示词要能被输入框 @ 到。
func TestBrowserAgentIsOfferedWhenSubagentsGranted(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	defs := e.agents.Definitions()
	if len(defs) != 1 {
		t.Fatalf("got %d sub-agent definition(s), want 1", len(defs))
	}
	d := defs[0]
	if d.Name != "browser" || d.MaxTurns != 60 || d.Model != "" {
		t.Fatalf("definition = %+v", d)
	}
	// 测试环境没有宿主浏览器(独立 Chrome):插件自己提供标签工具。
	wantTools := append(append([]string(nil), standaloneTabTools...), browserAgentTools...)
	if !slices.Equal(d.Tools, wantTools) {
		t.Fatalf("tools = %v, want %v", d.Tools, wantTools)
	}
	if strings.ContainsAny(d.Description, "\r\n") {
		t.Fatalf("description must be a single line: %q", d.Description)
	}
	if n := utf8.RuneCountInString(d.Prompt); n > host.MaxSubagentPromptRunes {
		t.Fatalf("prompt is %d characters, limit %d", n, host.MaxSubagentPromptRunes)
	}
	// 子 Agent 的提示词替换父 Agent 的系统提示词,插件说明段不会跟过去,
	// 所以每个工具都必须在提示词里被提到。
	for _, name := range wantTools {
		if !strings.Contains(d.Prompt, "`"+name+"`") {
			t.Errorf("prompt does not mention %s", name)
		}
	}
}

// 有 Dock 时:子 Agent 用宿主的 dock_* 工具开页面,不再有插件自己的 browser_open / tabs / close,
// 提示词也不能再提它们。
func TestDockAgentUsesHostTabTools(t *testing.T) {
	d := browserAgent(true)
	want := append(append([]string(nil), dockTools...), browserAgentTools...)
	if !slices.Equal(d.Tools, want) {
		t.Fatalf("tools = %v, want %v", d.Tools, want)
	}
	if n := utf8.RuneCountInString(d.Prompt); n > host.MaxSubagentPromptRunes {
		t.Fatalf("prompt is %d characters, limit %d", n, host.MaxSubagentPromptRunes)
	}
	for _, name := range want {
		if !strings.Contains(d.Prompt, "`"+name+"`") {
			t.Errorf("dock prompt does not mention %s", name)
		}
	}
	for _, name := range standaloneTabTools {
		if strings.Contains(d.Prompt, name) || strings.Contains(instructions, name) {
			t.Errorf("dock-mode text still mentions %s", name)
		}
	}
}

// 没有 subagents 服务时只降级:工具照常可用,@browser 不出现。
func TestBrowserAgentNeedsSubagentsGrant(t *testing.T) {
	e := newEnv(t)
	if _, err := e.start("1", e.writeConfig(true), "tools", "llm", "prompt"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.agents.Definitions()); n != 0 {
		t.Fatalf("%d definition(s) registered without the subagents grant", n)
	}
	if n := len(e.reg.List()); n != 13 {
		t.Fatalf("%d tools registered, want 13", n)
	}
}

// browser.json 关闭时不提供工具,也不应该留下一个派发出去没有工具的 @browser。
func TestBrowserAgentNotOfferedWhenBrowserDisabled(t *testing.T) {
	e := newEnv(t)
	if _, err := e.start("1", e.writeConfig(false), "tools", "llm", "subagents"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.agents.Definitions()); n != 0 {
		t.Fatalf("%d definition(s) registered for a disabled browser", n)
	}
}

func TestFlowsDirGetsReadRootAndIsReleasedOnStop(t *testing.T) {
	e := newEnv(t)
	inst := e.mustStart()
	abs, _ := filepath.Abs(e.flowsDir)
	if e.lease.count(abs) != 1 {
		t.Fatalf("flows dir %s not leased: %v", abs, e.lease.dirs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	must(t, inst.Stop(ctx))
	if e.lease.count(abs) != 0 {
		t.Fatal("read root not released on stop")
	}
}

func TestOpenScreenshotAndSessionIsolation(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	a := scopeCtx("sess-a", e.dir)
	b := scopeCtx("sess-b", e.dir)
	if res := e.run(a, "browser_open", `{"url":"https://example.com/a"}`); res.IsError {
		t.Fatalf("open = %+v", res)
	}
	shot := e.run(a, "browser_screenshot", `{}`)
	if shot.IsError || len(shot.Attachments) != 1 || string(shot.Attachments[0].Data) != "fake-png" ||
		shot.Attachments[0].MIMEType != "image/png" {
		t.Fatalf("screenshot = %+v", shot)
	}
	tabsA := e.run(a, "browser_tabs", `{"operation":"list"}`)
	tabsB := e.run(b, "browser_tabs", `{"operation":"list"}`)
	if !strings.Contains(tabsA.Content+string(tabsA.Data), "example.com/a") ||
		strings.Contains(tabsB.Content+string(tabsB.Data), "example.com/a") {
		t.Fatalf("pages are not isolated per session:\nA: %s %s\nB: %s %s", tabsA.Content, tabsA.Data, tabsB.Content, tabsB.Data)
	}
	if res := e.run(a, "browser_open", `{"url":"file:///etc/passwd"}`); res.Code != agent.CodeDenied {
		t.Fatalf("blocked url = %+v", res)
	}
}

func TestFlowRecordUsesCallsMadeThroughThePlugin(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	a := scopeCtx("sess-a", e.dir)
	e.run(a, "browser_open", `{"url":"https://example.com/start"}`)
	if res := e.run(a, "browser_act", `{"instruction":"click submit","selector":"#submit","method":"click"}`); res.IsError {
		t.Fatalf("act = %+v", res)
	}
	// 失败的调用(页面不存在)不能被录进 flow。
	if res := e.run(a, "browser_act", `{"instruction":"x","selector":"#bad","page_id":"no-such-page"}`); !res.IsError {
		t.Fatalf("act on a missing page should fail: %+v", res)
	}
	e.run(a, "browser_extract", `{"instruction":"get the title"}`)

	res := e.run(a, "browser_flow_record", `{"name":"demo"}`)
	if res.IsError {
		t.Fatalf("flow_record = %+v", res)
	}
	// flowsDir 在工作区里:插件拿到的 RequestScope 必须带着宿主传来的工作区。
	if !strings.Contains(string(res.Data), `"insideWorkspace":true`) {
		t.Fatalf("workspace not passed to the plugin: %s", res.Data)
	}
	raw, err := os.ReadFile(filepath.Join(e.flowsDir, "demo.flow.json"))
	must(t, err)
	var f browser.Flow
	must(t, json.Unmarshal(raw, &f))
	if f.Start != "https://example.com/start" || len(f.Steps) != 2 || f.Steps[0].Selector != "#submit" || f.Steps[1].Do != "extract" {
		t.Fatalf("flow = %s", raw)
	}

	// 另一个会话没有操作可录。
	if res := e.run(scopeCtx("sess-b", e.dir), "browser_flow_record", `{"name":"empty"}`); res.Code != agent.CodeInvalidArgs {
		t.Fatalf("other session = %+v", res)
	}
}

func TestInstructionsAreInjectedWhenEnabledAndPromptGranted(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	got := e.prompts.Render(context.Background())
	if !strings.Contains(got, "<plugin_browser>") || !strings.Contains(got, "`browser_open`") {
		t.Fatalf("browser guidance missing from prompt: %.200q", got)
	}
}

func TestInstructionsSkippedWithoutPromptGrantOrWhenDisabled(t *testing.T) {
	e := newEnv(t)
	if _, err := e.start("1", e.writeConfig(true), "tools", "llm"); err != nil {
		t.Fatal(err)
	}
	if e.prompts.Len() != 0 {
		t.Fatal("instructions injected without the prompt grant")
	}
	e2 := newEnv(t)
	if _, err := e2.start("1", e2.writeConfig(false), "tools", "llm", "prompt"); err != nil {
		t.Fatal(err)
	}
	if e2.prompts.Len() != 0 {
		t.Fatal("instructions injected for a disabled browser")
	}
}

func TestInstructionsFitPromptLimitAndNameEveryTool(t *testing.T) {
	common := []string{"browser_act", "browser_observe", "browser_extract", "browser_screenshot", "browser_flow",
		"browser_flow_batch", "browser_flow_record", "browser_wait", "browser_upload", "browser_viewport"}
	cases := map[string]struct {
		text string
		tabs []string
	}{
		"dock":       {instructions, dockTools},
		"standalone": {instructionsStandalone, standaloneTabTools},
	}
	for mode, c := range cases {
		if n := utf8.RuneCountInString(strings.TrimSpace(c.text)); n > host.MaxPromptSectionRunes {
			t.Fatalf("%s instructions are %d characters, limit %d", mode, n, host.MaxPromptSectionRunes)
		}
		for _, name := range append(append([]string(nil), common...), c.tabs...) {
			if !strings.Contains(c.text, "`"+name+"`") {
				t.Errorf("%s instructions do not mention %s", mode, name)
			}
		}
	}
}

func TestDisabledConfigProvidesNoTools(t *testing.T) {
	e := newEnv(t)
	if _, err := e.start("1", e.writeConfig(false), "tools", "llm"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.reg.List()); n != 0 {
		t.Fatalf("%d tools registered for a disabled browser", n)
	}
}

func TestStartFailsWithoutLLMOrWithBadConfig(t *testing.T) {
	e := newEnv(t)
	// 既没配 browser.json 的 llm、也没注入 llm 服务:错误里要把两条路都写出来。
	if _, err := e.start("1", e.writeConfig(true), "tools"); err == nil ||
		!strings.Contains(err.Error(), "browser.json") || !strings.Contains(err.Error(), "llm") {
		t.Fatalf("without llm: %v", err)
	}
	if _, err := e.start("1", filepath.Join(e.dir, "missing.json"), "tools", "llm"); err == nil {
		t.Fatal("missing config file accepted")
	}
	if n := len(e.reg.List()); n != 0 {
		t.Fatalf("%d tools left after failed starts", n)
	}
}

// TestLocalLLMConfigNeedsNoHostService 验证模型配置解耦:
// browser.json 里配了 llm 之后,插件不再要求宿主授予 llm 服务。
func TestLocalLLMConfigNeedsNoHostService(t *testing.T) {
	e := newEnv(t)
	cfg := map[string]any{
		"enabled": true, "headless": true, "flowsDir": e.flowsDir, "maxPages": 4,
		"llm": map[string]any{
			// 端口 1 连不通,但这里只建 provider、不发请求,所以启动不该失败。
			"baseUrl": "http://127.0.0.1:1/v1",
			"apiKey":  "test-key",
			"model":   "local-model",
		},
	}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(e.dir, "browser-local.json")
	must(t, os.WriteFile(path, b, 0o644))

	if _, err := e.start("1", path, "tools"); err != nil {
		t.Fatalf("local llm config should not need the host llm service: %v", err)
	}
	if n := len(e.reg.List()); n == 0 {
		t.Fatal("no tools registered")
	}
}

func TestHostGenerateConversion(t *testing.T) {
	e := newEnv(t)
	if _, err := e.start("gen", "", "tools", "llm"); err != nil {
		t.Fatal(err)
	}
	res := e.run(scopeCtx("s", e.dir), "gen", `{}`)
	if res.IsError || res.Content != `{"answer":42}|{"answer":42}|9` {
		t.Fatalf("gen = %+v", res)
	}
	e.cap.mu.Lock()
	req := e.cap.req
	e.cap.mu.Unlock()
	if req.Model != "api-m-browser" || req.ToolChoice != "auto" || len(req.Tools) != 1 || req.Tools[0].Function.Name != "t" {
		t.Fatalf("request = %+v", req)
	}
	var sawImage, sawSystem bool
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem && strings.Contains(m.Content, "sys") && strings.Contains(m.Content, "JSON Schema") {
			sawSystem = true
		}
		for _, p := range m.ContentParts {
			if p.ImageURL != nil && p.ImageURL.URL == "data:image/png;base64,AQID" {
				sawImage = true
			}
		}
	}
	if !sawImage || !sawSystem {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

func TestRecorderKeepsLastN(t *testing.T) {
	r := newRecorder(2)
	for i := 0; i < 5; i++ {
		r.add("s", fmt.Sprintf("t%d", i), json.RawMessage(`{}`), i%2 == 0, nil)
	}
	r.add("", "ignored", nil, true, nil)
	got := r.list("s")
	if len(got) != 4 || got[0].ToolName != "t3" || got[2].ToolName != "t4" || *got[1].ToolSuccess || !*got[3].ToolSuccess {
		t.Fatalf("recorded = %+v", got)
	}
	if len(r.list("")) != 0 {
		t.Fatal("calls without a session must not be recorded")
	}
	if _, err := r.store().List(context.Background(), "s"); err == nil {
		t.Fatal("unsupported store methods must fail")
	}
}

// 宿主要求退出时关闭浏览器(进程内直接驱动 setup/shutdown,假驱动的关闭在跨进程时看不到)。
func TestShutdownClosesBrowser(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "browser.json")
	must(t, os.WriteFile(cfgPath, []byte(`{"enabled":true,"headless":true,"flowsDir":"`+filepath.ToSlash(filepath.Join(dir, "flows"))+`"}`), 0o644))
	p := &plugin{opts: Options{NewDriver: func() browser.Driver { return fake.New() }}, rec: newRecorder(0)}
	tools, err := p.setup(context.Background(), &sdk.Handshake{
		Services: []string{"llm"}, ConfigJSON: `{"configFile":"` + filepath.ToSlash(cfgPath) + `"}`})
	must(t, err)
	byName := map[string]sdk.Tool{}
	for _, tl := range tools {
		byName[tl.Name] = tl
	}
	call := func(name, args string) *sdk.Result {
		res, err := byName[name].Run(context.Background(), &sdk.Call{Tool: name, Args: json.RawMessage(args),
			Context: &pluginv1.CallContext{SessionId: "s", WorkspaceDir: dir}, Progress: func(string) {}})
		must(t, err)
		return res
	}
	if res := call("browser_open", `{"url":"https://example.com"}`); res.GetIsError() {
		t.Fatalf("open = %v", res)
	}
	p.shutdown(context.Background())
	if res := call("browser_tabs", `{"operation":"list"}`); !res.GetIsError() {
		t.Fatalf("browser still usable after shutdown: %v", res)
	}
}

// hostProvider 用 ctx 里的调用方 Host;没有时用握手 Host。
func TestHostProviderPrefersCallerFromContext(t *testing.T) {
	fallback, caller := &sdk.Host{}, &sdk.Host{}
	p := hostProvider{fallback: fallback}
	if p.host(context.Background()) != fallback {
		t.Fatal("no caller: want the handshake host")
	}
	if p.host(browser.WithCaller(context.Background(), caller)) != caller {
		t.Fatal("want the caller's host")
	}
	if p.host(browser.WithCaller(context.Background(), "not a host")) != fallback {
		t.Fatal("foreign caller value: want the handshake host")
	}
}

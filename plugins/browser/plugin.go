// plugin.go 是 browser 进程外插件的全部逻辑:把 agent/browser 包装成插件。
//
// browser 完全由插件提供,宿主不为它做任何适配,只走插件协议:
//   - 工具集来自 browser.Manager.Register(与进程内版本同一个来源),Effect/超时/串行按工具实际声明转发;
//   - Stagehand 需要的模型调用：browser.json 里配了 llm 就由插件自己直连 OpenAI 兼容接口；
//     没配才回退到宿主的 llm 服务(host/llmGenerate)。模型端点/密钥/名字属于部署配置，
//     不应当成插件对宿主的能力依赖；
//   - 每次调用的 RequestScope 由 CallContext 还原(会话、用户、任务、工作区),browser 按它隔离页面;
//   - 截图等附件以字节随结果返回,由宿主存进附件库;
//   - flowsDir 经 fsscope 申请只读根,让会话能读回生成的 flow 文件;
//   - browser_flow_record 需要"当前会话做过哪些浏览器操作":插件自己记录经它执行的调用
//     (见 recorder.go),不向宿主读消息历史。
package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/llm"
	"gitee.com/meng-cl/goagent/llm/provider/openai"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"gitee.com/meng-cl/goagent/plugins/proto/pluginv1"
	"gitee.com/meng-cl/goagent/plugins/sdk"
)

// instructions 是给模型看的 browser 工具使用说明(原宿主 tool_guidance.md 的 Browsers 段)。
//
//go:embed instructions.md
var instructions string

// instructionsStandalone 是没有 Dock(独立 Chrome)时的说明:开页面 / 标签管理由 browser_open /
// browser_tabs / browser_close 完成。
//
//go:embed instructions.standalone.md
var instructionsStandalone string

func instructionsFor(dock bool) string {
	if dock {
		return instructions
	}
	return instructionsStandalone
}

// pluginName 是插件自报的名称。
const pluginName = "browser"

// DefaultConfigPaths 是没有显式指定配置文件时按顺序查找的路径。
// 先找可执行文件旁边的 <name>.json / <name>.example.json(部署布局),
// 再找 bin/../plugins/external/<name>/ 与工作目录的插件目录(开发布局),
// 最后才回退到 configs/(兼容旧部署)。插件专属配置不再放在宿主 configs/ 里。
var DefaultConfigPaths = sdk.ConfigFileCandidates(pluginName)

// Config 是配置行的 config。
type Config struct {
	// ConfigFile 指向 browser.json;为空时依次尝试 AIAGENT_BROWSER_CONFIG、DefaultConfigPaths。
	ConfigFile string `json:"configFile"`
}

// Options 配置插件。
type Options struct {
	// NewDriver 创建浏览器驱动(生产用 Stagehand,测试用 agent/browser/fake)。必须设置。
	NewDriver func() browser.Driver
	// Logger 为 nil 时用 slog.Default()(SDK 已把它指向 stderr)。
	Logger *slog.Logger
	// MaxRecordedCalls 是每个会话为 browser_flow_record 保留的最近调用数;<=0 用 500。
	MaxRecordedCalls int
}

// newPlugin 返回插件定义,交给 sdk.Serve。
func newPlugin(opts Options) sdk.Plugin {
	p := &plugin{opts: opts, rec: newRecorder(opts.MaxRecordedCalls)}
	return sdk.Plugin{
		Name:       pluginName,
		Version:    "1.0.0",
		Setup:      p.setup,
		OnShutdown: p.shutdown,
	}
}

type plugin struct {
	opts Options
	rec  *recorder

	mu  sync.Mutex
	mgr *browser.Manager
}

func (p *plugin) log() *slog.Logger {
	if p.opts.Logger != nil {
		return p.opts.Logger
	}
	return slog.Default()
}

func (p *plugin) setup(ctx context.Context, h *sdk.Handshake) ([]sdk.Tool, error) {
	if p.opts.NewDriver == nil {
		return nil, errors.New("plugin-browser: no driver configured")
	}
	var pc Config
	if err := h.DecodeConfig(&pc); err != nil {
		return nil, fmt.Errorf("decode plugin config: %w", err)
	}
	cfg, path, err := resolveConfig(pc.ConfigFile)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		p.log().Info("browser config is disabled, no tools provided", "config", path)
		return nil, nil
	}
	// 模型出口：browser.json 里配了 llm 就用插件自己的；否则回退到宿主的 llm 服务。
	// 这样"模型端点/密钥/名字"是部署配置，不再是插件对宿主的能力依赖。
	generate, err := p.buildGenerate(cfg, h)
	if err != nil {
		return nil, err
	}

	// 桌面壳能力由宿主注入:插件不读 shell 地址/token,也不自己装扩展。
	// 没有 browser 服务 = 没有壳(CLI 单跑),auto 回退独立 Chrome;electron 模式直接报错。
	var hostSvc browser.Host
	switch {
	case h.HasService("browser"):
		hostSvc = sdkHost{h: h.Host}
	case cfg.AttachMode() == "electron":
		return nil, errors.New("browser: mode=electron 需要宿主提供 browser 服务（要在桌面壳里运行）")
	default:
		p.log().Info("宿主没有 browser 服务，浏览器只能作为独立 Chrome 运行（mode=auto 回退）")
	}

	mgr, err := browser.New(cfg, browser.Deps{
		Driver:   p.opts.NewDriver(),
		Generate: generate,
		Logger:   p.log(),
		Host:     hostSvc,
	})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.mgr = mgr
	p.mu.Unlock()

	// 用临时目录收集 Manager.Register 登记的工具:它是工具集的唯一真相来源。
	scratch := agent.NewRegistry()
	if err := mgr.Register(scratch); err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("register browser tools: %w", err)
	}
	var tools []sdk.Tool
	for _, t := range scratch.List() {
		st, err := p.wrap(t)
		if err != nil {
			_ = mgr.Close()
			return nil, err
		}
		tools = append(tools, st)
	}

	// @browser 子 Agent 需要 subagents 服务。没授予时只降级(候选列表里不出现),
	// 工具照常可用;不能因为一个可选能力让整个插件启动失败。
	if h.HasService("subagents") {
		h.Agents = []sdk.Agent{browserAgent(mgr.UsesDock())}
	} else {
		p.log().Warn("subagents service not granted, @browser is not offered (add subagents to inject/injectOptional)")
	}

	// 模型使用说明随工具一起给宿主;浏览器被关闭(没有工具)时不给。宿主没授予 prompt 服务时降级为不带说明,而不是启动失败。
	if h.HasService("prompt") {
		h.Instructions = instructionsFor(mgr.UsesDock())
	} else {
		p.log().Warn("prompt service not granted, browser usage instructions are not injected (add prompt to inject)")
	}

	flowsDir := mgr.Config().FlowsDir
	// 操作记录落在 flowsDir/.records/:插件重启后 browser_flow_record 仍能录到之前的操作。
	p.rec.persistTo(filepath.Join(flowsDir, ".records"), p.log())
	if h.HasService("fsscope") {
		if err := os.MkdirAll(flowsDir, 0o755); err != nil {
			p.log().Warn("create flows dir failed", "dir", flowsDir, "err", err)
		} else if abs, err := absPath(flowsDir); err != nil {
			p.log().Warn("resolve flows dir failed", "dir", flowsDir, "err", err)
		} else if err := h.Host.FsAllowReadRoot(ctx, abs); err != nil {
			p.log().Warn("flows dir read root not granted", "dir", abs, "err", err)
		}
	}
	p.log().Info("browser tools ready", "config", path, "headless", cfg.Headless, "tools", len(tools), "flowsDir", flowsDir)
	return tools, nil
}

func (p *plugin) shutdown(context.Context) {
	p.mu.Lock()
	mgr := p.mgr
	p.mgr = nil
	p.mu.Unlock()
	if mgr != nil {
		if err := mgr.Close(); err != nil {
			p.log().Warn("close browser manager", "err", err)
		}
	}
}

// wrap 把一个 browser 工具转成 SDK 工具。
func (p *plugin) wrap(t agent.Tool) (sdk.Tool, error) {
	effect, err := effectToSDK(t.Effect())
	if err != nil {
		return sdk.Tool{}, fmt.Errorf("tool %q: %w", t.Name(), err)
	}
	if _, ok := t.(agent.InteractiveTool); ok {
		return sdk.Tool{}, fmt.Errorf("tool %q is interactive, which an out-of-process plugin cannot provide", t.Name())
	}
	if _, ok := t.(agent.DeferredTool); ok {
		return sdk.Tool{}, fmt.Errorf("tool %q is deferred, which an out-of-process plugin cannot provide", t.Name())
	}
	st := sdk.Tool{Name: t.Name(), Description: t.Description(), Schema: t.Schema(), Effect: effect}
	if tm, ok := t.(agent.ToolTimer); ok {
		st.Timeout = tm.ToolTimeout()
	}
	if s, ok := t.(interface{ Serial() bool }); ok {
		st.Serial = s.Serial()
	}
	st.Run = func(ctx context.Context, call *sdk.Call) (*sdk.Result, error) {
		return p.run(ctx, t, call)
	}
	return st, nil
}

func (p *plugin) run(ctx context.Context, t agent.Tool, call *sdk.Call) (*sdk.Result, error) {
	// 这次调用的 Host 带着 call_token:Stagehand 的模型回调经浏览器的模型 gate 拿回它,
	// 宿主凭 token 找到调用方 Agent(模型继承、用量归属),见 browser/model_gate.go。
	ctx = browser.WithCaller(ctx, call.Host)
	scope := scopeFromCall(call.Context)
	ctx = agent.WithScope(ctx, scope)
	ctx = agent.WithDeps(ctx, agent.Deps{Messages: p.rec.store()})
	ctx = agent.WithToolOutput(ctx, call.Progress)
	// C2 协作检查点:内部代码统一用 agent.SteerPending(ctx) 询问"有没有新指令",
	// 这里把它接到宿主的 host/checkpoint。宿主不支持或调用失败时当作没有新指令,流程照常跑完。
	ctx = agent.WithSteerProbe(ctx, func(ctx context.Context) bool {
		pending, err := call.Host.Checkpoint(ctx)
		return err == nil && pending
	})

	res, err := t.Run(ctx, call.Args)
	if err != nil {
		// 与执行器一致:Go error 不记成成功的操作。
		p.rec.add(scope.SessionID, t.Name(), call.Args, false, nil)
		return nil, err
	}
	p.rec.add(scope.SessionID, t.Name(), call.Args, !res.IsError, res.Data)
	return resultToSDK(res), nil
}

func scopeFromCall(cc *pluginv1.CallContext) agent.RequestScope {
	return agent.RequestScope{
		TraceID:      cc.GetToolCallId(),
		SessionID:    cc.GetSessionId(),
		UserID:       cc.GetUserId(),
		TaskID:       cc.GetTaskId(),
		WorkspaceDir: cc.GetWorkspaceDir(),
	}
}

func effectToSDK(e agent.Effect) (sdk.Effect, error) {
	switch e {
	case agent.EffectRead:
		return sdk.EffectRead, nil
	case agent.EffectWrite:
		return sdk.EffectWrite, nil
	case agent.EffectExternal:
		return sdk.EffectExternal, nil
	}
	return 0, fmt.Errorf("unsupported effect %v", e)
}

func resultToSDK(r agent.ToolResult) *sdk.Result {
	out := &sdk.Result{Content: r.Content, IsError: r.IsError, Code: string(r.Code), Preview: r.Preview}
	if len(r.Data) > 0 {
		out.DataJson = string(r.Data)
	}
	for _, a := range r.Attachments {
		out.Attachments = append(out.Attachments, &sdk.Attachment{
			Id: a.ID, Kind: a.Kind, Name: a.Name, MimeType: a.MIMEType, Size: a.Size, Url: a.URL,
			Data: a.Data, Feed: a.Feed,
		})
	}
	return out
}

// buildGenerate 决定 Stagehand 的模型从哪来，优先级：
//
//  1. browser.json 的 llm（baseUrl + model，密钥可来自 apiKey 或 apiKeyEnv）：
//     插件自己直连，不需要宿主授予 llm 服务；
//  2. 宿主 llm 服务（配置行 inject: [llm]）：由宿主按模型目录解析 provider，
//     插件只需给模型 id（空 = 跟随发起调用的 Agent）；
//  3. 两者都没有：报错，并把两条路都写出来，省得用户去翻文档。
//
// 为什么把 1 放在最前：模型的端点、密钥、名字是部署配置，属于插件自己。放进宿主会带来
// 三个副作用——插件离不开宿主、宿主必须把 API key 递给任何拿到 llm 授权的插件、
// 模型选择被宿主目录锁死。
func (p *plugin) buildGenerate(cfg browser.Config, h *sdk.Handshake) (browser.GenerateFunc, error) {
	if c := cfg.LLM; c != nil && strings.TrimSpace(c.BaseURL) != "" {
		apiKey := strings.TrimSpace(c.APIKey)
		if apiKey == "" && strings.TrimSpace(c.APIKeyEnv) != "" {
			apiKey = strings.TrimSpace(os.Getenv(c.APIKeyEnv))
			if apiKey == "" {
				return nil, fmt.Errorf("browser.json llm.apiKeyEnv %q 指向的环境变量为空", c.APIKeyEnv)
			}
		}
		if apiKey == "" {
			return nil, errors.New("browser.json llm 需要 apiKey 或 apiKeyEnv")
		}
		if strings.TrimSpace(c.Model) == "" {
			return nil, errors.New("browser.json llm.model 为空")
		}
		providerType := strings.TrimSpace(c.ProviderType)
		if providerType == "" {
			providerType = "openai-compatible"
		}
		prov := openai.New(pluginName, strings.TrimSpace(c.BaseURL), apiKey)
		p.log().Info("Stagehand 使用插件自带的模型出口",
			"baseUrl", c.BaseURL, "model", c.Model, "providerType", providerType)
		return browser.NewGenerate(func() (browser.Model, error) {
			return browser.Model{Provider: prov, Model: c.Model, ProviderType: providerType}, nil
		}), nil
	}
	if h.HasService("llm") {
		p.log().Info("Stagehand 使用宿主的 llm 服务", "model", cfg.Model)
		return hostGenerate(h.Host, modelID(cfg.Model)), nil
	}
	return nil, errors.New(`browser 需要模型出口：在 browser.json 里配 llm.baseUrl / llm.apiKey（或 apiKeyEnv） / llm.model，或给插件授予 llm 服务（inject: [llm]）`)
}

// hostGenerate 是 Stagehand 用的生成函数:结构化输出的提示词约束与修复仍由 browser.NewGenerate
// 在插件进程里完成(这是 browser 自己的需求),模型调用本身经 hostProvider 交给宿主的 llm 服务。
// fallback 是握手时的 Host(无 call_token):只有 ctx 里没有调用方时才用它,宿主按默认模型处理。
func hostGenerate(fallback *sdk.Host, model func() string) browser.GenerateFunc {
	return browser.NewGenerate(func() (browser.Model, error) {
		return browser.Model{Provider: hostProvider{fallback: fallback}, Model: model()}, nil
	})
}

// hostProvider 把一次 llm.Request 转成 host/llmGenerate。宿主按模型 id 解析真正的 provider;
// Request.Model 在这里是模型 id(空表示跟随发起调用的 Agent,再回落到宿主默认模型)。
// 发起调用的 Host 由浏览器的模型 gate 放进 ctx(browser.CallerFrom),带着那次工具调用的 call_token。
type hostProvider struct{ fallback *sdk.Host }

func (hostProvider) Name() string { return "goagent-host" }

// host 取这次模型调用应使用的 Host:ctx 里的调用方优先,否则握手 Host。
func (p hostProvider) host(ctx context.Context) *sdk.Host {
	if h, ok := browser.CallerFrom(ctx).(*sdk.Host); ok && h != nil {
		return h
	}
	return p.fallback
}

func (p hostProvider) Chat(ctx context.Context, req llm.Request) (<-chan llm.Frame, error) {
	in := &pluginv1.LLMGenerateRequest{Model: req.Model, ToolChoice: req.ToolChoice}
	var system []string
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			if m.Content != "" {
				system = append(system, m.Content)
			}
			continue
		}
		gm := &pluginv1.GenerateMessage{Role: string(m.Role)}
		if m.Content != "" {
			gm.Parts = append(gm.Parts, &pluginv1.GeneratePart{Type: "text", Text: m.Content})
		}
		for _, part := range m.ContentParts {
			switch {
			case part.ImageURL != nil:
				mime, data, err := decodeDataURL(part.ImageURL.URL)
				if err != nil {
					return nil, err
				}
				gm.Parts = append(gm.Parts, &pluginv1.GeneratePart{Type: "image", MimeType: mime, Data: data})
			case part.Text != "":
				gm.Parts = append(gm.Parts, &pluginv1.GeneratePart{Type: "text", Text: part.Text})
			}
		}
		in.Messages = append(in.Messages, gm)
	}
	in.System = strings.Join(system, "\n\n")
	for _, t := range req.Tools {
		in.Tools = append(in.Tools, &pluginv1.GenerateTool{Name: t.Function.Name,
			Description: t.Function.Description, SchemaJson: string(t.Function.Parameters)})
	}
	resp, err := p.host(ctx).LLMGenerate(ctx, in)
	if err != nil {
		return nil, err
	}
	u := resp.GetUsage()
	ch := make(chan llm.Frame, 2)
	ch <- llm.ContentFrame(resp.GetText())
	ch <- llm.UsageFrame(llm.Usage{PromptTokens: int(u.GetPromptTokens()),
		CompletionTokens: int(u.GetCompletionTokens()), TotalTokens: int(u.GetTotalTokens())})
	close(ch)
	return ch, nil
}

// decodeDataURL 解析 browser 生成的 data:<mime>;base64,<data> 图片地址。
func decodeDataURL(u string) (mime string, data []byte, err error) {
	rest, ok := strings.CutPrefix(u, "data:")
	head, payload, found := strings.Cut(rest, ",")
	mime, isB64 := strings.CutSuffix(head, ";base64")
	if !ok || !found || !isB64 {
		return "", nil, fmt.Errorf("plugin-browser: unsupported image url %.40q (want a base64 data url)", u)
	}
	data, err = base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", nil, fmt.Errorf("plugin-browser: image data url is not valid base64: %w", err)
	}
	return mime, data, nil
}

// modelID:环境变量 AIAGENT_BROWSER_MODEL > 配置里的 model > 空。
// 空时宿主用发起这次调用的 Agent 的模型,没有调用方时才用宿主默认模型。
func modelID(cfgModel string) func() string {
	return func() string {
		if id := strings.TrimSpace(os.Getenv("AIAGENT_BROWSER_MODEL")); id != "" {
			return id
		}
		return strings.TrimSpace(cfgModel)
	}
}

// resolveConfig 与进程内 browser 插件的查找规则一致:行里的 configFile > AIAGENT_BROWSER_CONFIG >
// DefaultConfigPaths;指定了却读不到是错误;没有配置文件时按默认值启用;AIAGENT_BROWSER_ENABLED 最后覆盖。
func resolveConfig(configFile string) (browser.Config, string, error) {
	path := strings.TrimSpace(configFile)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("AIAGENT_BROWSER_CONFIG"))
	}
	if path == "" {
		for _, c := range DefaultConfigPaths {
			if _, err := os.Stat(c); err == nil {
				path = c
				break
			}
		}
	}
	var cfg browser.Config
	if path == "" {
		cfg = browser.DefaultConfig()
		cfg.Enabled = true
	} else {
		loaded, err := browser.LoadConfig(path)
		if err != nil {
			return browser.Config{}, path, err
		}
		cfg = loaded
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AIAGENT_BROWSER_ENABLED"))) {
	case "0", "false", "off", "no":
		cfg.Enabled = false
	case "1", "true", "on", "yes":
		cfg.Enabled = true
	}
	return cfg, path, nil
}

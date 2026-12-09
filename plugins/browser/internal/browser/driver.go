// Package browser 是 goagent 的浏览器自动化能力。
//
// 设计目标：
//   - 编译期插件：组合根调用 New + Register 就能把 7 个 browser_* 工具装进 Registry，
//     删掉本目录和组合根那一段装配，其他代码零影响；
//   - UI 无关：本包不感知 Electron / HTTP，只依赖 agent、llm 和抽象出来的 Driver；
//   - 实现可替换：Stagehand 适配在子包 stagehand，测试用 fake；Manager 和工具契约不变。
//
// 浏览器本身是一个独立的本地 Chrome 窗口（可见），用 Chrome 原生多标签完成多页面任务。
// 是否嵌入应用属于 UI 层的事情，未来接入 CDP screencast 时不需要改这里的契约。
package browser

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/llm"
)

// Driver 负责拉起一个浏览器运行时。Stagehand 是本仓库的一等实现，
// 测试用 fake，未来也可以换成 Browserbase 或别的 CDP 驱动。
type Driver interface {
	Launch(ctx context.Context, cfg LaunchConfig) (Runtime, error)
}

// LaunchConfig 是 Manager 传给 Driver 的启动参数。
type LaunchConfig struct {
	// Mode 是 auto / local / electron；空等价 auto。
	Mode string
	// Panel 是桌面壳右侧 Dock 的控制客户端；nil 表示没有壳环境。
	Panel *PanelHost
	// ElectronExtensionID 覆盖壳返回的扩展 ID（一般留空，由壳给）。
	ElectronExtensionID string

	ExecutablePath      string
	Headless            bool
	UserDataDir         string
	PreserveUserDataDir bool
	DownloadsDir        string
	AcceptDownloads     bool
	Args                []string
	DOMSettleTimeout    time.Duration
	// SelfHeal 打开后，回放记录的选择器失效时 Stagehand 会重新推理一次并重试。
	SelfHeal bool
	// IncludeIframes 控制抽取快照是否遍历 iframe。
	IncludeIframes bool
	// MaxExtractChars 限制抽取时送入模型的空间树文本长度。
	MaxExtractChars int
	// Generate 是 Stagehand 推理用的 LLM 回调；fake Driver 可以忽略。
	Generate GenerateFunc
}

// Runtime 是一个浏览器实例。所有方法都应当并发安全，
// 但 Manager 仍会用 per-page 锁把同一页面的操作串行化。
type Runtime interface {
	NewPage(ctx context.Context, url string) (Page, error)
	Pages(ctx context.Context) ([]Page, error)
	ActivePage(ctx context.Context) (Page, error)
	SetActivePage(ctx context.Context, page Page) error
	// SetDomainPolicy 在浏览器上下文层设置域名策略。这类策略是网络级的：
	// allowed 非空时只允许这些主机，blocked 里的主机一律拒绝（导航与子资源都算）。
	// 两个都为空表示清除策略。
	SetDomainPolicy(ctx context.Context, allowed, blocked []string) error
	// Metrics 返回这个浏览器实例累计的模型用量（Stagehand 自己记账）。
	Metrics(ctx context.Context) (Metrics, error)
	Close(ctx context.Context) error
}

// TabOwners 是运行时的可选能力：把标签归属（会话 + label）记在宿主那边（桌面壳 Dock），
// 插件或应用重启后 Manager 重新接管时据此恢复「哪个标签属于哪个会话」。
// 独立 Chrome 没有地方存，不实现它，重启后标签本来也就没了。
type TabOwners interface {
	// PageOwner 返回最近一次 Pages() 同步到的归属；ok=false 表示宿主没有记录。
	PageOwner(pageID string) (session, label string, ok bool)
	SetPageOwner(ctx context.Context, pageID, session, label string) error
}

// Metrics 是一个浏览器实例的累计模型用量，用于会话结束时打一行成本日志。
type Metrics struct {
	PromptTokens      int
	CompletionTokens  int
	CachedInputTokens int
	ReasoningTokens   int
}

// Scope 限定一次推理的页面范围。
//
// Within 只把匹配到的第一个子树交给模型（browser_observe 的 selector、表格容器等），
// Ignore 把这些子树（导航、cookie 弹窗、广告位）从快照里剔除。两者都支持 CSS 与
// XPath；文档明确 text= 目前不支持作用域。
type Scope struct {
	Within string
	Ignore []string
}

// Empty 报告作用域是否为空（空作用域走整页快照）。
func (s Scope) Empty() bool { return strings.TrimSpace(s.Within) == "" && len(s.Ignore) == 0 }

// ActRequest 是一次自然语言动作。
type ActRequest struct {
	Instruction string
	Variables   map[string]string
	Timeout     time.Duration
	Scope       Scope
}

// ObserveRequest 是一次动作发现。
type ObserveRequest struct {
	Instruction string
	Scope       Scope
}

// ExtractRequest 是一次结构化抽取。Visual=true 时把当前视口截图一起交给模型，
// 用于图表、canvas、颜色角标这类空间树里读不到的信息。
type ExtractRequest struct {
	Instruction string
	Schema      json.RawMessage
	Visual      bool
	Scope       Scope
}

// Page 是一个标签页。ID 必须稳定，Manager 用它做 page_id。
//
// 方法分三层：
//   - 导航/身份：URL / Title / Goto / Reload / GoBack / GoForward / Close
//   - 模型层：Act / Observe / Extract（会消耗 token）
//   - 确定性层：Exec / Replay 和下面这一组动作/读取方法（flow runner 用，不推理）
type Page interface {
	ID() string
	URL(ctx context.Context) (string, error)
	Title(ctx context.Context) (string, error)
	Goto(ctx context.Context, url string) error
	Reload(ctx context.Context) error
	GoBack(ctx context.Context) error
	GoForward(ctx context.Context) error
	Act(ctx context.Context, req ActRequest) (ActOutcome, error)
	// Exec 执行一个由 Observe 返回（或调用方指定）的选择器动作，不再让模型重新找元素。
	Exec(ctx context.Context, action ObserveAction) error
	// Replay 按顺序回放已记录的动作（ObservedAction），不产生推理。
	Replay(ctx context.Context, actions []ObserveAction) error
	Observe(ctx context.Context, req ObserveRequest) ([]ObserveAction, error)
	Extract(ctx context.Context, req ExtractRequest) (json.RawMessage, error)
	Screenshot(ctx context.Context, fullPage bool) ([]byte, error)
	// PDF 走 Chrome 打印管线导出当前页面。
	PDF(ctx context.Context, opts PDFOptions) ([]byte, error)
	Close(ctx context.Context) error

	// 确定性动作。selector 支持 css / xpath= / text=；timeout<=0 表示用驱动默认值。
	Click(ctx context.Context, selector string, timeout time.Duration) error
	DblClick(ctx context.Context, selector string, timeout time.Duration) error
	Hover(ctx context.Context, selector string, timeout time.Duration) error
	Fill(ctx context.Context, selector, value string, timeout time.Duration) error
	Type(ctx context.Context, selector, text string, timeout time.Duration) error
	Press(ctx context.Context, selector, key string, timeout time.Duration) error
	Select(ctx context.Context, selector string, values []string, timeout time.Duration) error
	WaitFor(ctx context.Context, selector, state string, timeout time.Duration) error
	WaitForLoad(ctx context.Context, state string, timeout time.Duration) error
	WaitForFunction(ctx context.Context, expression string, timeout time.Duration) error
	// SetFiles 给 <input type=file> 挂上本地文件（上传封面、附件、批量导入）。
	SetFiles(ctx context.Context, selector string, paths []string, timeout time.Duration) error
	// Drag 把一个元素拖到另一个元素（或视口坐标）：可排序列表、拖拽上传区。
	Drag(ctx context.Context, req DragRequest) error
	// SetViewport 设置当前标签页的视口尺寸（CSS 像素），用于响应式页面与稳定截图。
	SetViewport(ctx context.Context, width, height int, deviceScaleFactor float64) error

	// 确定性读取。
	Count(ctx context.Context, selector string, timeout time.Duration) (int, error)
	IsVisible(ctx context.Context, selector string, timeout time.Duration) (bool, error)
	InnerText(ctx context.Context, selector string, timeout time.Duration) (string, error)
	InnerTexts(ctx context.Context, selector string, timeout time.Duration) ([]string, error)
	Attr(ctx context.Context, selector, name string, timeout time.Duration) (string, error)
	LocatorValue(ctx context.Context, selector string, timeout time.Duration) (string, error)
}

// PDFOptions 是导出 PDF 的少量可调项（其余用 Chrome 默认）。
type PDFOptions struct {
	Landscape       bool
	PrintBackground bool
	PageRanges      string
}

// Point 是视口坐标（CSS 像素），与鼠标事件用的坐标系一致。
type Point struct {
	X float64
	Y float64
}

// DragRequest 是一次拖拽。
//
// From 必填（起点元素选择器）；落点二选一：To 是元素选择器，ToPoint 是显式视口坐标
// （画布、滑块这类没有可定位目标节点的场景用）。两者都为空时返回参数错误。
type DragRequest struct {
	From    string
	To      string
	ToPoint *Point
	Steps   int
	Timeout time.Duration
}

// ActOutcome 是一次自然语言动作的执行结果。
type ActOutcome struct {
	Success     bool
	Message     string
	Description string
	Actions     []ObserveAction
	Usage       llm.Usage
	// CacheStatus 是 Stagehand 报告的缓存状态（HIT / MISS / DISABLED）。
	// 本地 Chrome 恒为 DISABLED；接 Browserbase 后是排查“为什么没命中”的第一现场。
	CacheStatus string
}

// ObserveAction 是 observe 返回的可执行动作，结构对齐 Stagehand 的 Action。
type ObserveAction struct {
	Selector    string   `json:"selector,omitempty"`
	Description string   `json:"description,omitempty"`
	// Name 是可访问名：aria-label / title / placeholder / name / 可见文本。
	// Stagehand 对没有文字的图标按钮只能给出「Unlabeled button, likely …」，
	// 模型只能 hover + extract 逐个猜 tooltip；这里在 observe 后补一次零 token 的 DOM 查询。
	Name string `json:"name,omitempty"`
	// Disabled 标记按钮不可点，避免模型把「置灰」当成「选择器错了」反复重试。
	Disabled  bool     `json:"disabled,omitempty"`
	Method    string   `json:"method,omitempty"`
	Arguments []string `json:"arguments,omitempty"`
}

// ──────────────────────────────────────────────
// 模型回调：把 Stagehand 的 llm.generate 桥到 goagent 的 provider
// ──────────────────────────────────────────────

// GenerateFunc 是 Driver 视角的“一次 LLM 生成”。
// 它刻意不出现 Stagehand 的类型，保证 browser 包和 SDK 解耦。
type GenerateFunc func(ctx context.Context, req GenerateRequest) (GenerateResponse, error)

// GenerateRequest 是一次生成请求。Schema 非空表示要求结构化输出。
type GenerateRequest struct {
	System      string
	Messages    []GenerateMessage
	Schema      json.RawMessage
	SchemaName  string
	Temperature *float64
	Tools       []GenerateTool
	ToolChoice  string // "" / "auto" / "none" / "required"
}

// GenerateMessage 是一条对话消息。
type GenerateMessage struct {
	Role  string // user / assistant
	Parts []GeneratePart
}

// GeneratePart 是文本或图片内容块。
type GeneratePart struct {
	Type       string // text / image
	Text       string
	MIMEType   string
	DataBase64 string
}

// GenerateTool 是下发给模型的自定义工具。
type GenerateTool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// GenerateResponse 是生成结果。结构化请求优先读 Structured，缺失时调用方会解析 Text。
type GenerateResponse struct {
	Text       string
	Structured json.RawMessage
	Usage      llm.Usage
}

package browser

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/core/config"
	"gitee.com/meng-cl/goagent/core/statedir"
)

// Config 是浏览器能力的启动配置，对应插件目录里的 browser.json（示例：browser.example.json）。
type Config struct {
	Enabled bool `json:"enabled"`

	// Mode 决定浏览器跑在哪：
	//   - auto（默认）：有桌面壳的 Dock 接口就 attach，否则启动独立 Chrome；
	//   - local：始终启动独立 Chrome；
	//   - electron：只 attach 桌面壳的 Dock，失败直接报错（不静默起第二个浏览器）。
	Mode string `json:"mode"`
	// Electron 配置 attach 模式下的桌面壳细节。
	Electron ElectronConfig `json:"electron"`

	// ExecutablePath 为空时由驱动自动查找 Chrome；找不到 Chrome 会返回明确错误，
	// 调用方可以用 Edge 的路径兜底（Stagehand 自身只自动找 Chrome）。
	ExecutablePath string `json:"executablePath"`
	Headless       bool   `json:"headless"`

	// UserDataDir 是独立 profile，不碰用户日常 Chrome。
	UserDataDir         string `json:"userDataDir"`
	PreserveUserDataDir bool   `json:"preserveUserDataDir"`

	DownloadsDir    string `json:"downloadsDir"`
	AcceptDownloads bool   `json:"acceptDownloads"`

	// MaxBrowsers 是同一任务最多可打开的本地 Chrome 数量（槽位 1..N）；<=0 使用默认 3。
	// 每个槽位独立进程、独立 profile，cookie 互不影响。
	MaxBrowsers int `json:"maxBrowsers"`
	// ProfileRoot 是槽位 profile 的根目录；空表示落在用户缓存目录下按工作区分桶的
	// 状态目录 browser/<slot>（不写进项目），工作区也未知时回落到用户缓存目录。
	ProfileRoot string `json:"profileRoot"`

	// FlowsDir 是 flow / lock / run 记录的根目录；空 = "flows"（相对当前目录）。
	FlowsDir string `json:"flowsDir"`
	// FlowTimeout 是单次 browser_flow 的上限；<=0 使用默认 10m。
	FlowTimeout Duration `json:"flowTimeout"`
	// FlowExtractCacheTTL 是 flow 里 extract 结果的缓存时效；<=0 使用默认 24h。
	// 缓存键含 URL/标题/instruction/schema（不含时间），所以必须有时效，
	// 否则同一份 flow 第二次跑会直接返回上一次的数据。
	FlowExtractCacheTTL Duration `json:"flowExtractCacheTTL"`

	// ActCache 控制 browser_act 自然语言动作的本地缓存；nil 默认开启。
	// 键 = instruction + 规范化 URL（含 hash 路由）+ 变量名 + 作用域；
	// 第二次相同调用直接回放已学到的 selector，0 推理。
	ActCache *bool `json:"actCache"`
	// ActCacheDir 是动作缓存目录；空 = <FlowsDir>/.cache/act。
	ActCacheDir string `json:"actCacheDir"`
	// ActCacheTTL 是动作缓存的时效；<=0 使用默认 7 天。
	ActCacheTTL Duration `json:"actCacheTTL"`
	// ActCacheMaxEntries 限制缓存文件数量；<=0 使用默认 500。
	ActCacheMaxEntries int `json:"actCacheMaxEntries"`
	// ActCacheMinHits 是开始 serve 前需要看到的相同结果次数；<=0 使用默认 1。
	// 2 = 第一次学会后先不 serve，第二次仍走模型，第三次才命中。
	ActCacheMinHits int `json:"actCacheMinHits"`

	// IdleTimeout 是整浏览器空闲回收时间；<=0 使用默认 15m。
	IdleTimeout Duration `json:"idleTimeout"`
	// MaxPages 限制单个浏览器最多同时打开的标签数；<=0 使用默认 8。
	MaxPages int `json:"maxPages"`

	// AllowedDomains 非空时只允许这些域及其子域（导航层校验，工具与 flow 的 goto 都过它）。
	AllowedDomains []string `json:"allowedDomains"`
	// BlockedDomains 里的域一律拒绝：导航层直接报错，浏览器层还会拦掉这些主机的请求。
	// 用它挡统计 / 广告 / 客服浮窗一类第三方噪声，networkidle 会更早到、快照也更干净。
	// 浏览器级策略是精确主机匹配，这里会自动展开成「域 + *.域」覆盖子域；
	// 单标签主机（如 localhost）浏览器不认，只在导航层生效。
	BlockedDomains []string `json:"blockedDomains"`
	// EnforceAllowedDomains 把 allowedDomains 也下发到浏览器上下文，变成网络级白名单。
	// 默认 false：实测网络级策略会连带拦掉非白名单主机上的 CSS/JS/图片，
	// 依赖第三方 CDN 的站点会直接变样。只在“只允许访问某几个站”的场景打开。
	EnforceAllowedDomains bool `json:"enforceAllowedDomains"`
	// AllowPrivateNetworks 默认 false：拒绝 localhost / 私网 IP / .local。
	AllowPrivateNetworks bool `json:"allowPrivateNetworks"`

	// DOMSettleTimeout 是 Stagehand 等待 DOM 稳定的时间。
	DOMSettleTimeout Duration `json:"domSettleTimeout"`
	// SelfHeal 打开后，回放的选择器失效时 Stagehand 会重新推理一次再重试。默认 true。
	SelfHeal *bool `json:"selfHeal"`
	// ExtractIframes 控制抽取快照是否遍历 iframe。默认 false：iframe 遍历很慢，也常带来噪声。
	ExtractIframes *bool `json:"extractIframes"`
	// ActTimeout 是单次 browser_act 的默认预算。
	ActTimeout Duration `json:"actTimeout"`
	// MaxExtractChars 限制送入抽取模型的空间树文本长度；<=0 使用默认 200000。
	MaxExtractChars int `json:"maxExtractChars"`
	// ScreenshotToModel 控制截图是否回灌给模型（多模态输入）。
	// nil 表示默认开启；模型不支持视觉时由 agent 层统一拦掉，不会产生成本。
	ScreenshotToModel *bool `json:"screenshotToModel"`

	// Args 追加给 Chrome 的启动参数。
	Args []string `json:"args"`

	// Model 是 Stagehand 使用的模型（CatalogID）。空表示沿用 goagent 默认模型；
	// 该字段由组合根消费，browser 包本身不解析模型配置。
	//
	// 注意：它只在「借用宿主 llm 服务」时生效。想彻底解耦（插件自己配端点/密钥/模型名），
	// 用下面的 LLM，那样连 model 都不用看。
	Model string `json:"model"`

	// LLM 是插件自己的模型出口。填了就不依赖宿主的 llm 服务：
	// 插件直接按 baseUrl / apiKey / model 调 OpenAI 兼容接口，不再经过 host/llmGenerate。
	//
	// 为什么要有它：模型的端点、密钥、名字是部署配置，属于插件自己；把它塞进宿主会带来
	// 三个问题——插件离不开宿主、宿主必须把 API key 递给任何拿到 llm 授权的插件、
	// 模型选择被宿主目录锁死。nil 时回退到宿主 llm 服务（兼容旧配置）。
	LLM *LLMConfig `json:"llm"`
}

// LLMConfig 是插件自带的模型配置（OpenAI 兼容）。
type LLMConfig struct {
	// BaseURL 是 OpenAI 兼容接口的根地址，例如 https://api.deepseek.com/v1。
	// 为空表示不启用（回退到宿主 llm 服务）。
	BaseURL string `json:"baseUrl"`
	// APIKey 直接写在配置里；不推荐，能读环境变量就用 APIKeyEnv。
	APIKey string `json:"apiKey"`
	// APIKeyEnv 从环境变量读密钥（优先于 APIKey 为空时才用）。
	APIKeyEnv string `json:"apiKeyEnv"`
	// Model 是模型名，例如 deepseek-chat。
	Model string `json:"model"`
	// ProviderType 只用于诊断与日志，默认 "openai-compatible"。
	ProviderType string `json:"providerType"`
}

// ElectronConfig 是 attach 模式（桌面壳右侧 Dock）的配置。
type ElectronConfig struct {
	// ControlURL / Token 覆盖 GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN。
	// 一般不用填：桌面壳拉起 Go 后端时会注入这两个环境变量，插件进程继承。
	ControlURL string `json:"controlUrl"`
	Token      string `json:"token"`
	// Partition 只是文档/诊断用，标签由壳创建，插件不直接碰分区。
	Partition string `json:"partition"`
	// ExtensionID 覆盖壳返回的 Stagehand 扩展 ID。
	ExtensionID string `json:"extensionId"`
	// CloseTabsOnSessionEnd 控制 browser_close / 会话结束时是否连 Dock 标签一起关。
	// 默认 false：标签留着给人看，登录态也保留；下次 attach 会重新看到它们。
	CloseTabsOnSessionEnd *bool `json:"closeTabsOnSessionEnd"`
}

// Duration 让 JSON 既能写 "15m"，也能写毫秒数字。
type Duration time.Duration

// D 返回标准库时长。
func (d Duration) D() time.Duration { return time.Duration(d) }

// UnmarshalJSON 接受 "15m" / "1h30m" / 900000（毫秒）。
func (d *Duration) UnmarshalJSON(data []byte) error {
	if d == nil {
		return fmt.Errorf("browser.Duration: nil receiver")
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		*d = 0
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("browser.Duration: %w", err)
		}
		*d = Duration(v)
		return nil
	}
	var ms int64
	if err := json.Unmarshal(data, &ms); err != nil {
		return fmt.Errorf("browser.Duration: %w", err)
	}
	*d = Duration(time.Duration(ms) * time.Millisecond)
	return nil
}

// MarshalJSON 输出成 "15m0s" 形式，便于人读。
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// DefaultConfig 返回补齐默认值、但 Enabled 仍为 false 的配置。
// 组合根可以用它配合环境变量在没有配置文件时启用浏览器。
func DefaultConfig() Config { return Config{}.withDefaults() }

// AttachMode 返回归一后的运行模式：auto / local / electron。
func (c Config) AttachMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case "electron", "attach", "dock":
		return "electron"
	case "local", "chrome":
		return "local"
	default:
		return "auto"
	}
}

// CloseTabsOnSessionEndEnabled 报告会话结束时是否关闭 Dock 标签，默认 false。
func (c Config) CloseTabsOnSessionEndEnabled() bool {
	return c.Electron.CloseTabsOnSessionEnd != nil && *c.Electron.CloseTabsOnSessionEnd
}

// FeedScreenshots 返回截图是否回灌模型，默认 true。
// 真正的出网判断在 agent 层：模型不支持视觉时标记会被忽略。
func (c Config) FeedScreenshots() bool {
	if c.ScreenshotToModel == nil {
		return true
	}
	return *c.ScreenshotToModel
}

// SelfHealEnabled 返回是否允许 Stagehand 在回放失败时重新推理，默认 true。
func (c Config) SelfHealEnabled() bool {
	if c.SelfHeal == nil {
		return true
	}
	return *c.SelfHeal
}

// ActCacheEnabled 返回 browser_act 的本地动作缓存是否开启，默认 true。
func (c Config) ActCacheEnabled() bool {
	if c.ActCache == nil {
		return true
	}
	return *c.ActCache
}

// ExtractIframesEnabled 返回抽取快照是否遍历 iframe，默认 false。
func (c Config) ExtractIframesEnabled() bool {
	if c.ExtractIframes == nil {
		return false
	}
	return *c.ExtractIframes
}

// LoadConfig 读取并校验配置文件。文件允许 // 与 /* */ 注释(和 subagent.json 一致)。
func LoadConfig(path string) (Config, error) {
	raw, err := readFileNoBOM(path)
	if err != nil {
		return Config{}, fmt.Errorf("browser: read config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(config.StripJSONComments(raw), &cfg); err != nil {
		return Config{}, fmt.Errorf("browser: parse config %s: %w", path, err)
	}
	return cfg.withDefaults(), nil
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.Mode) == "" {
		c.Mode = "auto"
	}
	if strings.TrimSpace(c.Electron.Partition) == "" {
		c.Electron.Partition = "persist:goagent-browser"
	}
	if c.Electron.CloseTabsOnSessionEnd == nil {
		disabled := false
		c.Electron.CloseTabsOnSessionEnd = &disabled
	}
	if c.DownloadsDir == "" {
		c.DownloadsDir = defaultDownloadsDir()
	}
	if c.MaxBrowsers <= 0 {
		c.MaxBrowsers = 3
	}
	if c.FlowsDir == "" {
		c.FlowsDir = "flows"
	}
	if c.FlowTimeout <= 0 {
		c.FlowTimeout = Duration(10 * time.Minute)
	}
	if c.FlowExtractCacheTTL <= 0 {
		c.FlowExtractCacheTTL = Duration(24 * time.Hour)
	}
	if c.ActCacheTTL <= 0 {
		c.ActCacheTTL = Duration(7 * 24 * time.Hour)
	}
	if c.ActCacheMaxEntries <= 0 {
		c.ActCacheMaxEntries = 500
	}
	if c.ActCacheMinHits <= 0 {
		c.ActCacheMinHits = 1
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = Duration(15 * time.Minute)
	}
	if c.MaxPages <= 0 {
		c.MaxPages = 8
	}
	if c.DOMSettleTimeout <= 0 {
		c.DOMSettleTimeout = Duration(3 * time.Second)
	}
	if c.ActTimeout <= 0 {
		c.ActTimeout = Duration(3 * time.Minute)
	}
	if c.MaxExtractChars <= 0 {
		c.MaxExtractChars = 200_000
	}
	if c.ScreenshotToModel == nil {
		enabled := true
		c.ScreenshotToModel = &enabled
	}
	return c
}

func defaultDownloadsDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "Downloads", "GoAgent")
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "goagent", "browser", "downloads")
}

// ProfileDir 返回某个槽位的 Chrome profile 目录（槽位从 1 开始）。
//
// 查找顺序：
//  1. ProfileRoot（显式根目录，跨任务复用登录态时用）
//  2. UserDataDir（旧配置兼容，作为根目录）
//  3. 用户缓存目录下按工作区分桶的状态目录（默认，profile 跟着工作区走，不写进项目）
//  4. 用户缓存目录（CLI / 单测没有工作区时）
func (c Config) ProfileDir(workspaceDir string, slot int) string {
	return filepath.Join(c.profileBase(workspaceDir), strconv.Itoa(slot))
}

func (c Config) profileBase(workspaceDir string) string {
	if c.ProfileRoot != "" {
		return c.ProfileRoot
	}
	if c.UserDataDir != "" {
		return c.UserDataDir
	}
	if workspaceDir != "" {
		return statedir.Sub(workspaceDir, statedir.Browser)
	}
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "goagent", "browser", "slots")
}

// Deps 是 Manager 的进程内依赖，全部由组合根注入。
type Deps struct {
	Driver   Driver
	Generate GenerateFunc
	Logger   *slog.Logger
	// Clock 只用于测试空闲回收；nil 表示 time.Now。
	Clock func() time.Time
}

package browser

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// flow 是「把一次跑通的浏览器操作固化下来」的声明式描述。
//
// 分工：
//   - flow 文件写意图：步骤、首选选择器、断言；
//   - lock 文件写实况：实测动作序列、页面指纹（见 flow_lock.go）。
type Flow struct {
	Version     int               `json:"version"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Slot        int               `json:"slot,omitempty"`
	Start       string            `json:"start,omitempty"`
	Vars        map[string]string `json:"vars,omitempty"`
	Options     FlowOptions       `json:"options,omitempty"`
	Steps       []FlowStep        `json:"steps"`
}

type FlowOptions struct {
	ScreenshotOnFailure *bool  `json:"screenshotOnFailure,omitempty"`
	TabLabel            string `json:"tabLabel,omitempty"`
}

type FlowStep struct {
	ID       string `json:"id"`
	Do       string `json:"do"`
	Selector string `json:"selector,omitempty"`
	// To 是 drag 的落点选择器（起点用 selector）；也支持 %var%。
	To     string   `json:"to,omitempty"`
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty"`
	URL    string   `json:"url,omitempty"`
	// Navigation 让 goto 走历史/刷新（back / forward / reload），此时不需要 url。
	Navigation string `json:"navigation,omitempty"`
	Key        string `json:"key,omitempty"`
	Name       string `json:"name,omitempty"`
	State      string `json:"state,omitempty"`
	// Expression 是 wait 步骤轮询的 JS 表达式（与 state 二选一）。
	Expression string `json:"expression,omitempty"`
	// FullPage / Format 是 screenshot 步骤的选项（format: png|pdf）。
	FullPage *bool  `json:"full_page,omitempty"`
	Format   string `json:"format,omitempty"`
	// Width / Height 是 viewport 步骤的视口尺寸（CSS 像素）。
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Instruction string `json:"instruction,omitempty"`
	// Within / Ignore 限定 fallback.act 与 extract 的推理范围（CSS 或 XPath）。
	Within     string          `json:"within,omitempty"`
	Ignore     []string        `json:"ignore,omitempty"`
	Visual     bool            `json:"visual,omitempty"`
	Schema     json.RawMessage `json:"schema,omitempty"`
	Fallback   *FlowFallback   `json:"fallback,omitempty"`
	Expect     *FlowExpect     `json:"expect,omitempty"`
	From       string          `json:"from,omitempty"`
	Path       string          `json:"path,omitempty"`
	Op         string          `json:"op,omitempty"`
	OnFail     string          `json:"on_fail,omitempty"`
	Checkpoint bool            `json:"checkpoint,omitempty"`
	TimeoutMS  int             `json:"timeout_ms,omitempty"`
	Foreach    *FlowLoop       `json:"foreach,omitempty"`
}

// Scope 把步骤上的 within / ignore 收成一次推理的作用域。
func (st FlowStep) Scope() Scope {
	return Scope{Within: st.Within, Ignore: st.Ignore}
}

type FlowFallback struct {
	Act string `json:"act"`
}

type FlowExpect struct {
	Selector     string `json:"selector,omitempty"`
	Visible      *bool  `json:"visible,omitempty"`
	TextContains string `json:"text_contains,omitempty"`
	URLContains  string `json:"url_contains,omitempty"`
	Count        *int   `json:"count,omitempty"`
}

type FlowLoop struct {
	From  string     `json:"from"`
	Path  string     `json:"path,omitempty"`
	As    string     `json:"as"`
	Steps []FlowStep `json:"steps"`
}

// 允许的动作集合（DSL 的止损线：只加这几种，超纲升级成 Go 工具）。
var flowActions = map[string]string{
	"goto":       "url",
	"click":      "selector",
	"dblclick":   "selector",
	"hover":      "selector",
	"fill":       "selector",
	"type":       "selector",
	"press":      "selector",
	"select":     "selector",
	"waitfor":    "selector",
	"wait":       "",
	"drag":       "selector",
	"upload":     "selector",
	"viewport":   "",
	"text":       "selector",
	"texts":      "selector",
	"attr":       "selector",
	"extract":    "instruction",
	"assert":     "from",
	"screenshot": "",
	"foreach":    "from",
}

// ValidateFlow 在真正执行前 fail-fast：结构、必填字段、变量引用。
func ValidateFlow(f *Flow, runVars map[string]string) error {
	if f == nil {
		return fmt.Errorf("flow: nil")
	}
	if f.Version != 1 {
		return fmt.Errorf("flow: 不支持的 version %d（只支持 1）", f.Version)
	}
	if strings.TrimSpace(f.Name) == "" {
		return fmt.Errorf("flow: name is required")
	}
	if len(f.Steps) == 0 {
		return fmt.Errorf("flow: steps is empty")
	}

	allowed := map[string]bool{}
	if strings.TrimSpace(f.Start) != "" {
		allowed["start"] = true
	}
	for k := range f.Vars {
		allowed[k] = true
	}
	for k := range runVars {
		allowed[k] = true
	}

	seen := make(map[string]bool, len(f.Steps))
	if err := validateSteps(f.Steps, allowed, seen, false); err != nil {
		return err
	}
	return nil
}

func validateSteps(steps []FlowStep, allowed map[string]bool, seen map[string]bool, inLoop bool) error {
	for i := range steps {
		st := &steps[i]
		if strings.TrimSpace(st.ID) == "" {
			return fmt.Errorf("flow: steps[%d] 缺少 id", i)
		}
		if seen[st.ID] {
			return fmt.Errorf("flow: step id %q 重复", st.ID)
		}
		seen[st.ID] = true

		do := strings.ToLower(strings.TrimSpace(st.Do))
		if do == "" {
			return fmt.Errorf("flow: step %q 缺少 do", st.ID)
		}
		need, ok := flowActions[do]
		if !ok {
			return fmt.Errorf("flow: step %q 使用了不支持的 do=%q", st.ID, st.Do)
		}
		switch need {
		case "url":
			// goto 也可以只写 navigation（back / forward / reload），此时不需要 url。
			if strings.TrimSpace(st.URL) == "" && strings.TrimSpace(st.Navigation) == "" {
				return fmt.Errorf("flow: step %q 需要 url（或 navigation=back/forward/reload）", st.ID)
			}
		case "selector":
			// 允许只写 fallback.act：第一次执行由动作模型找元素，结果写进 lock，
			// 之后按 lock 里的实测选择器 0 推理回放（录制无 selector 的会话靠这条）。
			if strings.TrimSpace(st.Selector) == "" && !hasFallbackAct(st) {
				return fmt.Errorf("flow: step %q 需要 selector（或 fallback.act 让首次执行自己找元素）", st.ID)
			}
		case "instruction":
			if strings.TrimSpace(st.Instruction) == "" {
				return fmt.Errorf("flow: step %q 需要 instruction", st.ID)
			}
		case "from":
			if strings.TrimSpace(st.From) == "" {
				return fmt.Errorf("flow: step %q 需要 from", st.ID)
			}
		}
		switch do {
		case "select":
			if len(st.Values) == 0 && st.Value == "" {
				return fmt.Errorf("flow: step %q 需要 values 或 value", st.ID)
			}
		case "assert":
			if strings.TrimSpace(st.Op) == "" {
				return fmt.Errorf("flow: step %q 需要 op", st.ID)
			}
		case "drag":
			if strings.TrimSpace(st.To) == "" {
				return fmt.Errorf("flow: step %q 的 drag 需要 to（落点选择器）", st.ID)
			}
		case "upload":
			if len(st.Values) == 0 {
				return fmt.Errorf("flow: step %q 的 upload 需要 values（文件路径列表）", st.ID)
			}
		case "goto":
			switch strings.ToLower(strings.TrimSpace(st.Navigation)) {
			case "", "goto", "back", "forward", "reload":
			default:
				return fmt.Errorf("flow: step %q 的 navigation 只能是 back/forward/reload，收到 %q", st.ID, st.Navigation)
			}
		case "screenshot":
			switch strings.ToLower(strings.TrimSpace(st.Format)) {
			case "", "png", "pdf":
			default:
				return fmt.Errorf("flow: step %q 的 format 只能是 png/pdf，收到 %q", st.ID, st.Format)
			}
		case "viewport":
			if st.Width < 200 || st.Width > 4096 || st.Height < 200 || st.Height > 4096 {
				return fmt.Errorf("flow: step %q 的 viewport 需要 width/height（200..4096）", st.ID)
			}
		}
		// checkpoint 是崩溃恢复锚点：必须是一次导航，否则新标签页上没有页面状态。
		if st.Checkpoint && do != "goto" {
			return fmt.Errorf("flow: step %q 标了 checkpoint，但只有 goto 步骤能做恢复锚点", st.ID)
		}

		if st.Foreach != nil {
			if inLoop {
				return fmt.Errorf("flow: step %q 不支持嵌套 foreach", st.ID)
			}
			if strings.TrimSpace(st.Foreach.From) == "" || strings.TrimSpace(st.Foreach.As) == "" {
				return fmt.Errorf("flow: step %q 的 foreach 需要 from 和 as", st.ID)
			}
			if len(st.Foreach.Steps) == 0 {
				return fmt.Errorf("flow: step %q 的 foreach 没有 steps", st.ID)
			}
			loopAllowed := cloneSet(allowed)
			loopAllowed[st.Foreach.As] = true
			if err := validateSteps(st.Foreach.Steps, loopAllowed, seen, true); err != nil {
				return err
			}
		}

		if err := checkVarRefs(st, allowed, st.Foreach); err != nil {
			return err
		}
	}
	return nil
}

func checkVarRefs(st *FlowStep, allowed map[string]bool, loop *FlowLoop) error {
	// fallback.act 同样会被 RenderVars 渲染，漏掉它会让 dry_run 放行一个回放必失败的步骤。
	fields := []string{st.Value, st.URL, st.Instruction, st.Key, st.To, fallbackAct(*st)}
	fields = append(fields, st.Values...)
	if loop != nil {
		fields = append(fields, loop.Path)
	}
	for _, field := range fields {
		for _, name := range varRefs(field) {
			root := name
			if idx := strings.IndexByte(root, '.'); idx >= 0 {
				root = root[:idx]
			}
			if !allowed[root] {
				return fmt.Errorf("flow: step %q 引用了未定义变量 %%%s%%", st.ID, name)
			}
		}
	}
	return nil
}

// LoadFlowFile 读取并做结构校验；CLI / 录制工具复用。
func LoadFlowFile(path string) (*Flow, error) {
	raw, err := readFileNoBOM(path)
	if err != nil {
		return nil, fmt.Errorf("flow: 读取 %s: %w", path, err)
	}
	var f Flow
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("flow: 解析 %s: %w", path, err)
	}
	if err := ValidateFlow(&f, nil); err != nil {
		return nil, err
	}
	return &f, nil
}

// readFileNoBOM 去掉 Windows 编辑器常带的 UTF-8 BOM，避免 JSON 解析失败。
func readFileNoBOM(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), nil
}

var varRefPattern = regexp.MustCompile(`%([A-Za-z0-9_.]+)%`)

func varRefs(s string) []string {
	matches := varRefPattern.FindAllStringSubmatch(s, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

// RenderVars 把 %name% 替换成实参；缺变量直接报错，不把 "%x%" 带进浏览器。
func RenderVars(s string, vars map[string]string) (string, error) {
	var missing string
	out := varRefPattern.ReplaceAllStringFunc(s, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := vars[name]; ok {
			return v
		}
		if missing == "" {
			missing = name
		}
		return m
	})
	if missing != "" {
		return "", fmt.Errorf("flow: 缺少变量 %%%s%%", missing)
	}
	return out, nil
}

// flowFingerprint 是 lock 失效判断依据：同 host + 同 path + 同 query 参数名才复用。
//
// 值不参与比较：分页列表 ?page=1 / ?page=2 是同一套模板，选择器可以复用；
// 参数名不同则说明是另一个视图（?tab=orders），复用记录会点错东西。
type flowFingerprint struct {
	Host string `json:"host"`
	Path string `json:"path"`
	// Route 是 SPA 的 hash 路由（#/content/page）。CMS 这类应用 host/path 都是 /，
	// 不比较 route 会把「内容页」学到的动作回放到别的视图上。
	Route     string `json:"route,omitempty"`
	QueryKeys string `json:"queryKeys,omitempty"`
	Title     string `json:"title,omitempty"`
}

func fingerprintFrom(rawURL, title string) flowFingerprint {
	fp := flowFingerprint{Title: title}
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		fp.Host = u.Host
		fp.Path = u.Path
		fp.Route = routeFromFragment(u.Fragment)
		if q := u.Query(); len(q) > 0 {
			keys := make([]string, 0, len(q))
			for k := range q {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			fp.QueryKeys = strings.Join(keys, ",")
		}
	}
	return fp
}

// routeFromFragment 把 hash 路由归一成 /content/page：
//   - "#/content/page" / "#!/content/page" -> "/content/page"
//   - 纯锚点 "#section" -> ""（不算视图）
//   - 路由里的查询串丢掉，只保留视图路径
func routeFromFragment(frag string) string {
	frag = strings.TrimSpace(frag)
	if frag == "" {
		return ""
	}
	frag = strings.TrimPrefix(frag, "!")
	if !strings.HasPrefix(frag, "/") {
		return ""
	}
	if i := strings.IndexByte(frag, '?'); i >= 0 {
		frag = frag[:i]
	}
	frag = strings.TrimRight(frag, "/")
	if frag == "" {
		return "/"
	}
	return frag
}

// intentHash 只覆盖「这一步要做什么」，不覆盖运行时变量值；
// 作者改了 selector / instruction / fallback.act / 推理作用域，旧 lock 就会失效。
//
// 新增字段一律 omitempty：老 flow 的载荷序列化结果不变，hash 保持稳定，
// 不会因为升级插件把已有 lock 全部作废。
func intentHash(st FlowStep) string {
	payload := struct {
		Do          string   `json:"do"`
		Selector    string   `json:"selector,omitempty"`
		To          string   `json:"to,omitempty"`
		URL         string   `json:"url,omitempty"`
		Navigation  string   `json:"navigation,omitempty"`
		Expression  string   `json:"expression,omitempty"`
		Instruction string   `json:"instruction,omitempty"`
		Value       string   `json:"value,omitempty"`
		Values      []string `json:"values,omitempty"`
		Key         string   `json:"key,omitempty"`
		Name        string   `json:"name,omitempty"`
		From        string   `json:"from,omitempty"`
		Path        string   `json:"path,omitempty"`
		Op          string   `json:"op,omitempty"`
		Act         string   `json:"act,omitempty"`
		Within      string   `json:"within,omitempty"`
		Ignore      []string `json:"ignore,omitempty"`
		Visual      bool     `json:"visual,omitempty"`
		Format      string   `json:"format,omitempty"`
	}{
		Do:          strings.ToLower(strings.TrimSpace(st.Do)),
		Selector:    strings.TrimSpace(st.Selector),
		To:          strings.TrimSpace(st.To),
		URL:         st.URL,
		Navigation:  strings.ToLower(strings.TrimSpace(st.Navigation)),
		Expression:  strings.TrimSpace(st.Expression),
		Instruction: st.Instruction,
		Value:       st.Value,
		Values:      st.Values,
		Key:         st.Key,
		Name:        st.Name,
		From:        st.From,
		Path:        st.Path,
		Op:          st.Op,
		Act:         fallbackAct(st),
		Within:      strings.TrimSpace(st.Within),
		Ignore:      st.Ignore,
		Visual:      st.Visual,
		Format:      strings.ToLower(strings.TrimSpace(st.Format)),
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// hasFallbackAct 判断这一步是否留了「让模型找元素」的兜底指令。
func hasFallbackAct(st *FlowStep) bool {
	return st.Fallback != nil && strings.TrimSpace(st.Fallback.Act) != ""
}

// fallbackAct 取兜底指令文本（没有 fallback 时为空）。
func fallbackAct(st FlowStep) string {
	if st.Fallback == nil {
		return ""
	}
	return strings.TrimSpace(st.Fallback.Act)
}

func cloneSet(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func stepTimeout(st FlowStep, fallback time.Duration) time.Duration {
	if st.TimeoutMS > 0 {
		return time.Duration(st.TimeoutMS) * time.Millisecond
	}
	return fallback
}

// flowActionMethod 把 DSL 的 do 映射成 Stagehand Action 的 method。
func flowActionMethod(do string) string {
	if do == "dblclick" {
		return "double_click"
	}
	return do
}

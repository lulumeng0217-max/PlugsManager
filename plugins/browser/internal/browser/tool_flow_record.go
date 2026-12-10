package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gitee.com/meng-cl/goagent/agent"
)

var flowRecordSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "name":       {"type": "string", "description": "生成的 flow 名（<name>.flow.json）"},
    "location":   {"type": "string", "enum": ["workspace", "global"], "description": "写到哪里：workspace（默认，工作区 flows/ 目录，可直接编辑、进 git）或 global（全局 flows 目录，跨项目共用）；当前没有工作区时自动用 global"},
    "session_id": {"type": "string", "description": "从哪个会话录制；省略用当前会话"},
    "limit":      {"type": "integer", "minimum": 1, "description": "只取最近 N 条可见消息"},
    "overwrite":  {"type": "boolean", "description": "已存在同名 flow 时覆盖"},
    "raw":        {"type": "boolean", "description": "true 时不做清洗，按调用顺序原样录（默认会去掉截图、重复导航/等待/视口、同一目标的重试点击）"},
    "slot":       {"type": "integer", "minimum": 1, "description": "写进 flow 的默认槽位"}
  },
  "required": ["name"],
  "additionalProperties": false
}`)

// FlowRecordTool 把一次会话里成功的浏览器操作录成 flow 骨架。
// 只录能确定性重放的步骤（带 selector 的 act / extract / goto）。
type FlowRecordTool struct{ mgr *Manager }

var _ agent.Tool = (*FlowRecordTool)(nil)

func NewFlowRecordTool(mgr *Manager) *FlowRecordTool { return &FlowRecordTool{mgr: mgr} }

func (*FlowRecordTool) Name() string { return "browser_flow_record" }

func (*FlowRecordTool) Description() string {
	return "把当前（或指定）会话里已经跑通的浏览器操作录成 flow 文件，省去手写步骤。" +
		"录制范围：open（含 back/forward/reload）、带 selector 的 act（只有自然语言指令的 act 录成 fallback.act）、" +
		"extract（带 schema/within/ignore/visual）、wait、upload、viewport、screenshot。" +
		"失败的调用、坐标拖拽、多标签操作会跳过并在结果里说明原因；引用的 %变量% 以空值写进 flow.vars，回放时用 vars 传真实值。" +
		"flow 默认写到工作区的 flows/<name>.flow.json（可以直接 read_file / edit_file 收敛步骤），location=global 写到全局 flows 目录；返回里给绝对路径。" +
		"默认会清洗：去掉截图、没有作用的导航/等待/视口、同一目标的重试点击，结果里列出删了什么；raw=true 原样录。" +
		"生成后先用 dry_run 校验，再正式跑。"
}

func (*FlowRecordTool) Schema() json.RawMessage { return flowRecordSchema }

func (*FlowRecordTool) Effect() agent.Effect { return agent.EffectRead }

func (t *FlowRecordTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Name      string `json:"name"`
		Location  string `json:"location"`
		SessionID string `json:"session_id"`
		Limit     int    `json:"limit"`
		Overwrite bool   `json:"overwrite"`
		Slot      int    `json:"slot"`
		Raw       bool   `json:"raw"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_record: "+err.Error()), nil
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_record: name is required"), nil
	}
	if !validFlowName(name) {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_flow_record: name 只能是文件名（不含 / \\ :，且不能是 . 或 ..）"), nil
	}

	deps, ok := agent.DepsFromContext(ctx)
	if !ok || deps.Messages == nil {
		return agent.FailCode(agent.CodeInternal, "browser_flow_record: 缺少消息仓储"), nil
	}
	scope := scopeOf(ctx)
	sessionID := strings.TrimSpace(in.SessionID)
	if currentSessionAlias(sessionID) {
		sessionID = ""
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(scope.SessionID)
	}
	if sessionID == "" {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_flow_record: 没有指定 session_id，当前上下文里也没有会话"), nil
	}
	msgs, err := deps.Messages.ListVisible(ctx, sessionID)
	if err != nil {
		return toolError("browser_flow_record", err)
	}
	if in.Limit > 0 && len(msgs) > in.Limit {
		msgs = msgs[len(msgs)-in.Limit:]
	}

	rec := BuildFlowFromMessages(msgs, name, in.Slot)
	f := rec.Flow
	var cleaned []string
	if !in.Raw {
		before := len(f.Steps)
		f.Steps, cleaned = CleanFlowSteps(f.Steps, f.Start)
		if len(f.Steps) != before {
			// 被删的步骤里可能有变量引用：按剩下的步骤重算。
			f.Vars = nil
			rec.Variables = fillVariablePlaceholders(f)
		}
	}
	if len(f.Steps) == 0 {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_flow_record: 这段会话里没有可录制的动作（需要带 selector 的 browser_act 或 browser_extract）"), nil
	}
	if err := ValidateFlow(f, nil); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_record: "+err.Error()), nil
	}

	dir, location, err := t.recordDir(in.Location, scope.WorkspaceDir)
	if err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_record: "+err.Error()), nil
	}
	path := filepath.Join(dir, name+".flow.json")
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if _, statErr := os.Stat(path); statErr == nil && !in.Overwrite {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_flow_record: "+path+" 已存在；确认要覆盖请传 overwrite=true"), nil
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return agent.FailCode(agent.CodeInternal, "browser_flow_record: "+err.Error()), nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return toolError("browser_flow_record", err)
	}
	if err := writeFileAtomic(path, raw); err != nil {
		return toolError("browser_flow_record", err)
	}
	// 写到工作区时，全局目录里的同名 flow 会被遮住：提醒一句，免得以为回放的是旧文件。
	shadowed := ""
	if location == "workspace" {
		if _, err := os.Stat(filepath.Join(t.mgr.flowsDirPath(), name+".flow.json")); err == nil {
			shadowed = filepath.Join(t.mgr.flowsDirPath(), name+".flow.json")
		}
	}

	fallback := countFallbackSteps(f.Steps)
	content := fmt.Sprintf("已录制 flow %s：%d 步 → %s", name, len(f.Steps), path)
	if fallback > 0 {
		content += fmt.Sprintf("；其中 %d 步只有自然语言指令，首次回放要模型补选择器（会花 token）", fallback)
	}
	if len(rec.Variables) > 0 {
		content += fmt.Sprintf("\n这些变量回放时用 vars 传值（flow 里留空，避免把密码写进文件）：%s",
			strings.Join(rec.Variables, ", "))
	}
	if len(cleaned) > 0 {
		content += fmt.Sprintf("\n清洗掉的步骤（%d，raw=true 可保留）：\n- %s",
			len(cleaned), strings.Join(capList(cleaned, 12), "\n- "))
	}
	if len(rec.Skipped) > 0 {
		content += fmt.Sprintf("\n跳过的调用（%d）：\n- %s",
			len(rec.Skipped), strings.Join(capList(rec.Skipped, 8), "\n- "))
	}
	if len(f.Steps) > 20 {
		content += "\n步骤较多（可能把探索期的动作也录进来了）：用 limit 只录最近 N 条消息，或删掉与目标流程无关的步骤。"
	}
	if shadowed != "" {
		content += "\n全局目录里有同名 flow（" + shadowed + "），之后按名字回放会用工作区这份。"
	}
	if location == "workspace" {
		content += "\nflow 在工作区里，可以直接 read_file / edit_file 收敛步骤；lock 文件会在首次回放后写在它旁边。"
	} else {
		content += "\n路径是绝对路径；全局 flows 目录在工作区之外，检查内容请直接 read_file 这个路径。"
	}
	content += "\n先 dry_run=true 校验，再正式执行。"
	return agent.ToolResult{
		Content: content,
		Data: mustJSON(map[string]any{
			"flow": name, "path": path, "steps": len(f.Steps), "location": location,
			"skipped": len(rec.Skipped), "skippedReasons": rec.Skipped,
			"variables": rec.Variables, "fallbackSteps": fallback,
			"cleaned": len(cleaned), "cleanedReasons": cleaned,
			"insideWorkspace": insideDir(scope.WorkspaceDir, path),
		}),
	}, nil
}

// recordDir 决定录制写到哪个目录，返回目录和实际位置（workspace / global）。
//
// 默认写工作区：flow 跟项目走，人和模型都能直接编辑。没有工作区（CLI / 无作用域调用）
// 时退回全局目录，而不是报错。显式要 workspace 但没有工作区才报错。
func (t *FlowRecordTool) recordDir(location, workspaceDir string) (string, string, error) {
	loc := strings.ToLower(strings.TrimSpace(location))
	ws := WorkspaceFlowsDir(workspaceDir)
	switch loc {
	case "global":
		return t.mgr.flowsDirPath(), "global", nil
	case "workspace":
		if ws == "" {
			return "", "", fmt.Errorf("当前没有工作区，不能写到 workspace；改用 location=global")
		}
		return ws, "workspace", nil
	case "":
		if ws == "" {
			return t.mgr.flowsDirPath(), "global", nil
		}
		return ws, "workspace", nil
	default:
		return "", "", fmt.Errorf("location 只能是 workspace 或 global，收到 %q", location)
	}
}

// currentSessionAlias 兼容模型对「当前会话」的自然写法：省略 session_id 才是契约，
// 但模型经常把 "current" 原样传进来，落到仓储里就查不到任何消息。
func currentSessionAlias(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "current", "current_session", "current-session", "this", "self", "当前会话", "本次会话":
		return true
	}
	return false
}

// validFlowName 只接受纯文件名：name 会直接拼进 flows 目录，
// 不挡住 ../ 或盘符就能写到目录外。
func validFlowName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\:`) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// countFallbackSteps 统计只有意图、没有确定性选择器的步骤。
func countFallbackSteps(steps []FlowStep) int {
	n := 0
	for _, st := range steps {
		if st.Selector == "" && st.Fallback != nil && st.Foreach == nil {
			n++
		}
	}
	return n
}

// insideDir 判断绝对路径是否在工作区内（dir 为空视为不在）。
func insideDir(dir, path string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// FlowRecord 是一次录制的结果。
type FlowRecord struct {
	Flow *Flow
	// Skipped 记录被丢弃的调用及原因：静默丢步骤是录制的头号坑，
	// 用户看到"回放少了一步"时应该能在这里直接得到答案。
	Skipped []string
	// Variables 是录制里出现、需要回放时用 vars 传值的变量名。
	Variables []string
}

// BuildFlowFromMessages 把消息里的工具调用/结果压成 flow 骨架。
//
// 原则：能确定性重放的都录；录不了的要说明原因，不许静默丢。
// 带 selector 的 act 记 selector；只有自然语言 instruction 的 act 记成 fallback.act，
// 第一次执行时由动作模型补上真实选择器（写进 lock）。
func BuildFlowFromMessages(msgs []agent.Message, name string, slot int) FlowRecord {
	f := &Flow{Version: 1, Name: name, Slot: slot}
	rec := FlowRecord{Flow: f}
	started := false
	idx := 0
	failed := failedToolCalls(msgs)

	skip := func(format string, args ...any) {
		rec.Skipped = append(rec.Skipped, fmt.Sprintf(format, args...))
	}
	next := func() string {
		idx++
		return fmt.Sprintf("s%d", idx)
	}

	for i, m := range msgs {
		if strings.TrimSpace(m.ToolName) == "" {
			continue
		}
		args := parseToolArgs(m.Arguments)
		switch m.ToolName {
		case "browser_open", "dock_open", "dock_navigate":
			// dock_* 是宿主内置的 Dock 工具:dock_open / dock_navigate(url) 等价于 goto,
			// dock_navigate(action=back|forward|reload) 等价于历史导航。
			if failed[i] {
				skip("%s 失败，已跳过", m.ToolName)
				continue
			}
			nav := strings.ToLower(stringArg(args["navigation"]))
			if nav == "" {
				nav = strings.ToLower(stringArg(args["action"]))
			}
			if nav != "" {
				switch nav {
				case "back", "forward", "reload":
					f.Steps = append(f.Steps, FlowStep{ID: next(), Do: "goto", Navigation: nav})
				default:
					skip("%s(navigation=%s) 无法录制", m.ToolName, nav)
				}
				continue
			}
			rawURL := stringArg(args["url"])
			if rawURL == "" {
				skip("%s 没有 url，已跳过", m.ToolName)
				continue
			}
			if !started {
				f.Start = rawURL
				started = true
				continue
			}
			f.Steps = append(f.Steps, FlowStep{
				ID: next(), Do: "goto", URL: rawURL, Checkpoint: true,
			})

		case "browser_act":
			if failed[i] {
				skip("browser_act 失败，已跳过：%s",
					truncateRunes(firstNonEmpty(stringArg(args["instruction"]), stringArg(args["selector"])), 60))
				continue
			}
			selector := stringArg(args["selector"])
			instr := stringArg(args["instruction"])
			if selector == "" && instr == "" {
				skip("browser_act 既没有 selector 也没有 instruction，已跳过")
				continue
			}
			within := stringArg(args["within"])
			ignore := stringArgs(args["ignore"])
			// 优先用 Stagehand 实际执行的动作（结果里的 actions）：模型只写了
			// 「把 Title 改成 X」时，参数里没有 method，但实际动作是 fill + 值。
			if selector == "" {
				if steps := stepsFromActions(actResultActions(msgs, i), instr, &idx); len(steps) > 0 {
					applyStepScope(steps, within, ignore)
					f.Steps = append(f.Steps, steps...)
					continue
				}
			}
			do := "click"
			if method := strings.ToLower(stringArg(args["method"])); method != "" {
				do = recordMethod(method)
				if do == "" {
					skip("browser_act(method=%s) 无法录制", method)
					continue
				}
			}
			st := FlowStep{Do: do, Selector: NormalizeSelector(selector), Within: within, Ignore: ignore}
			switch do {
			case "fill", "type":
				st.Value = firstStringArg(args["arguments"])
			case "select":
				st.Values = stringArgs(args["arguments"])
			case "drag":
				// 落点是 selector 才可确定性重放；坐标落点依赖当时的视口，录了也会拖偏。
				argList := stringArgs(args["arguments"])
				switch {
				case len(argList) == 0:
					skip("browser_act(drag) 没有落点，已跳过")
					continue
				case len(argList) >= 2 && isNumber(argList[0]) && isNumber(argList[1]):
					skip("browser_act(drag) 用的是坐标落点，无法确定性重放，已跳过")
					continue
				}
				st.To = argList[0]
			}
			if instr != "" {
				st.Fallback = &FlowFallback{Act: instr}
			}
			st.ID = next()
			f.Steps = append(f.Steps, st)

		case "browser_extract":
			if failed[i] {
				skip("browser_extract 失败，已跳过")
				continue
			}
			instr := stringArg(args["instruction"])
			if instr == "" {
				skip("browser_extract 没有 instruction，已跳过")
				continue
			}
			// schema / 作用域 / 视觉开关都要带上：丢了 schema 回放出来的结构就不一样，
			// 丢了 within 则每次都要把整页塞给模型。
			f.Steps = append(f.Steps, FlowStep{
				ID:          next(),
				Do:          "extract",
				Instruction: instr,
				Schema:      buildExtractSchema(rawArg(args["fields"])),
				Within:      stringArg(args["within"]),
				Ignore:      stringArgs(args["ignore"]),
				Visual:      boolArg(args["visual"]),
			})

		case "browser_wait":
			if failed[i] {
				skip("browser_wait 失败，已跳过")
				continue
			}
			mode := strings.ToLower(stringArg(args["mode"]))
			st := FlowStep{TimeoutMS: intArg(args["timeout_ms"])}
			switch mode {
			case "selector":
				sel := stringArg(args["selector"])
				if sel == "" {
					skip("browser_wait(selector) 没有 selector，已跳过")
					continue
				}
				st.Do, st.Selector, st.State = "waitfor", sel, stringArg(args["state"])
			case "load":
				st.Do = "wait"
				st.State = firstNonEmpty(stringArg(args["load_state"]), "networkidle")
			case "function":
				expr := stringArg(args["expression"])
				if expr == "" {
					skip("browser_wait(function) 没有 expression，已跳过")
					continue
				}
				st.Do, st.Expression = "wait", expr
			default:
				skip("browser_wait(mode=%s) 无法录制", mode)
				continue
			}
			st.ID = next()
			f.Steps = append(f.Steps, st)

		case "browser_upload":
			if failed[i] {
				skip("browser_upload 失败，已跳过")
				continue
			}
			sel, paths := stringArg(args["selector"]), stringArgs(args["paths"])
			if sel == "" || len(paths) == 0 {
				skip("browser_upload 缺少 selector 或 paths，已跳过")
				continue
			}
			f.Steps = append(f.Steps, FlowStep{ID: next(), Do: "upload", Selector: sel, Values: paths})

		case "browser_screenshot":
			if failed[i] {
				skip("browser_screenshot 失败，已跳过")
				continue
			}
			format := strings.ToLower(stringArg(args["format"]))
			switch format {
			case "":
				format = "png"
			case "png", "pdf":
			default:
				skip("browser_screenshot(format=%s) 无法录制", format)
				continue
			}
			f.Steps = append(f.Steps, FlowStep{
				ID: next(), Do: "screenshot", FullPage: boolArgPtr(args["full_page"]), Format: format,
			})

		case "browser_viewport":
			if failed[i] {
				skip("browser_viewport 失败，已跳过")
				continue
			}
			width, height := intArg(args["width"]), intArg(args["height"])
			if width < 200 || width > 4096 || height < 200 || height > 4096 {
				skip("browser_viewport(%dx%d) 尺寸不合法，已跳过", width, height)
				continue
			}
			f.Steps = append(f.Steps, FlowStep{ID: next(), Do: "viewport", Width: width, Height: height})

		case "browser_tabs":
			if op := strings.ToLower(stringArg(args["operation"])); op != "" && op != "list" {
				skip("browser_tabs(%s)：flow 只在一个标签页里跑，多标签操作不录制", op)
			}

		case "dock_tabs", "dock_close":
			if m.ToolName == "dock_close" {
				skip("dock_close：flow 只在一个标签页里跑，关闭标签不录制")
			}

		case "browser_flow", "browser_flow_batch":
			skip("%s：flow 里不能再嵌套跑 flow", m.ToolName)
		}
	}

	rec.Variables = fillVariablePlaceholders(f)
	return rec
}

// applyStepScope 把一次 act 的作用域贴到它派生的每个动作上。
func applyStepScope(steps []FlowStep, within string, ignore []string) {
	for i := range steps {
		steps[i].Within = within
		steps[i].Ignore = ignore
	}
}

// fillVariablePlaceholders 把录制里出现的 %name% 收进 flow.vars（值留空）。
//
// 两个目的：ValidateFlow 能通过；回放时用 vars 传真实值，而密码这类敏感值
// 不会写进 flow 文件。foreach 里的 %item.xxx% 由循环绑定，不收。
func fillVariablePlaceholders(f *Flow) []string {
	names := map[string]bool{}
	var walk func(steps []FlowStep)
	walk = func(steps []FlowStep) {
		for i := range steps {
			st := &steps[i]
			fields := []string{st.Value, st.URL, st.Key, st.To, st.Instruction, fallbackAct(*st)}
			fields = append(fields, st.Values...)
			for _, field := range fields {
				for _, ref := range varRefs(field) {
					if strings.Contains(ref, ".") {
						continue
					}
					names[ref] = true
				}
			}
			if st.Foreach != nil {
				walk(st.Foreach.Steps)
			}
		}
	}
	walk(f.Steps)
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
		if f.Vars == nil {
			f.Vars = map[string]string{}
		}
		if _, ok := f.Vars[name]; !ok {
			f.Vars[name] = ""
		}
	}
	sort.Strings(out)
	return out
}

func rawArg(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

func boolArg(v any) bool {
	b, _ := v.(bool)
	return b
}

// boolArgPtr 区分「没传」和「传了 false」：screenshot 的 full_page 默认 true，
// 只有显式 false 才改成视口截图。
func boolArgPtr(v any) *bool {
	b, ok := v.(bool)
	if !ok {
		return nil
	}
	return &b
}

func isNumber(s string) bool {
	_, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return err == nil
}

// capList 只列前 n 条，其余收成一句话，避免几十条跳过原因淹掉工具结果。
func capList(items []string, n int) []string {
	if len(items) <= n {
		return items
	}
	out := append([]string(nil), items[:n]...)
	return append(out, fmt.Sprintf("…另外 %d 条", len(items)-n))
}

// failedToolCalls 按「调用 → 紧随其后的 tool_result」配对，标出失败的调用下标。
func failedToolCalls(msgs []agent.Message) []bool {
	failed := make([]bool, len(msgs))
	pending := -1
	for i, m := range msgs {
		switch {
		case m.Role == agent.MessageTool:
			if pending >= 0 && m.ToolSuccess != nil && !*m.ToolSuccess {
				failed[pending] = true
			}
			pending = -1
		case strings.TrimSpace(m.ToolName) != "":
			pending = i
		default:
			pending = -1
		}
	}
	return failed
}

func recordMethod(method string) string {
	switch method {
	case "click", "fill", "type", "select", "hover":
		return method
	case "double_click", "doubleclick", "double-click":
		return "dblclick"
	case "selectoption", "select_option":
		return "select"
	case "drag", "dragto", "draganddrop", "drag_and_drop":
		return "drag"
	default:
		return ""
	}
}

// intArg 读 JSON 数字参数（json.Unmarshal 到 any 后是 float64）。
func intArg(v any) int {
	f, _ := v.(float64)
	return int(f)
}

func parseToolArgs(raw string) map[string]any {
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil
	}
	return args
}

func stringArg(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func stringArgs(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func firstStringArg(v any) string {
	if list := stringArgs(v); len(list) > 0 {
		return list[0]
	}
	return ""
}

// actResultActions 取 msgs[i] 这次 browser_act 的结果里 Stagehand 实际执行的动作。
//
// 结果消息紧跟在调用之后；动作在结果的 Meta（插件 recorder 存的工具 Data）
// 或 UiData 里，形如 {"actions":[{"selector":..,"method":..,"arguments":[..]}]}。
func actResultActions(msgs []agent.Message, i int) []ObserveAction {
	if i+1 >= len(msgs) || msgs[i+1].Role != agent.MessageTool {
		return nil
	}
	for _, raw := range []string{msgs[i+1].Meta, msgs[i+1].UiData} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var data struct {
			Actions []ObserveAction `json:"actions"`
		}
		if json.Unmarshal([]byte(raw), &data) == nil && len(data.Actions) > 0 {
			return data.Actions
		}
	}
	return nil
}

// stepsFromActions 把实际动作转成 flow 步骤。任一动作缺 selector 或方法不可录时整体放弃，
// 交回调用方按参数录（instruction 兜底），避免录出半截流程。
func stepsFromActions(actions []ObserveAction, instr string, idx *int) []FlowStep {
	if len(actions) == 0 {
		return nil
	}
	steps := make([]FlowStep, 0, len(actions))
	for _, a := range actions {
		do := recordMethod(strings.ToLower(strings.TrimSpace(a.Method)))
		sel := NormalizeSelector(strings.TrimSpace(a.Selector))
		if do == "" || sel == "" {
			return nil
		}
		st := FlowStep{Do: do, Selector: sel}
		switch do {
		case "fill", "type":
			if len(a.Arguments) > 0 {
				st.Value = a.Arguments[0]
			}
		case "select":
			st.Values = a.Arguments
		}
		steps = append(steps, st)
	}
	for k := range steps {
		*idx++
		steps[k].ID = fmt.Sprintf("s%d", *idx)
		// 兜底只挂在最后一步：选择器失效时按原指令重做整个动作。
		if instr != "" && k == len(steps)-1 {
			steps[k].Fallback = &FlowFallback{Act: instr}
		}
	}
	return steps
}

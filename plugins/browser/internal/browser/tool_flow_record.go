package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"goagent/agent"
)

var flowRecordSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "name":       {"type": "string", "description": "生成的 flow 名（flows/<name>.flow.json）"},
    "session_id": {"type": "string", "description": "从哪个会话录制；省略用当前会话"},
    "limit":      {"type": "integer", "minimum": 1, "description": "只取最近 N 条可见消息"},
    "overwrite":  {"type": "boolean", "description": "已存在同名 flow 时覆盖"},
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
		"带 selector 的 browser_act 按 selector 录；只有自然语言指令的 act 录成 fallback（首次回放要模型补选择器，会花 token）；" +
		"失败的调用跳过。flow 写到配置的 flows 目录（通常在工作区之外），返回里给绝对路径，用 read_file 直接读该路径检查。" +
		"生成后先用 dry_run 校验，再正式跑。"
}

func (*FlowRecordTool) Schema() json.RawMessage { return flowRecordSchema }

func (*FlowRecordTool) Effect() agent.Effect { return agent.EffectRead }

func (t *FlowRecordTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Name      string `json:"name"`
		SessionID string `json:"session_id"`
		Limit     int    `json:"limit"`
		Overwrite bool   `json:"overwrite"`
		Slot      int    `json:"slot"`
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

	f, skipped := BuildFlowFromMessages(msgs, name, in.Slot)
	if len(f.Steps) == 0 {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_flow_record: 这段会话里没有可录制的动作（需要带 selector 的 browser_act 或 browser_extract）"), nil
	}
	if err := ValidateFlow(f, nil); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_record: "+err.Error()), nil
	}

	path := filepath.Join(t.mgr.flowsDirPath(), name+".flow.json")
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
	if err := writeFileAtomic(path, raw); err != nil {
		return toolError("browser_flow_record", err)
	}

	fallback := countFallbackSteps(f.Steps)
	content := fmt.Sprintf("已录制 flow %s：%d 步 → %s", name, len(f.Steps), path)
	if skipped > 0 {
		content += fmt.Sprintf("（跳过 %d 条失败或无法确定性重放的 act）", skipped)
	}
	if fallback > 0 {
		content += fmt.Sprintf("；其中 %d 步只有自然语言指令，首次回放要模型补选择器（会花 token）", fallback)
	}
	if len(f.Steps) > 20 {
		content += "\n步骤较多（可能把探索期的动作也录进来了）：用 limit 只录最近 N 条消息，或删掉与目标流程无关的步骤。"
	}
	content += "\n路径是绝对路径；flows 目录默认在工作区之外，检查内容请直接 read_file 这个路径。"
	content += "\n先 dry_run=true 校验，再正式执行。"
	return agent.ToolResult{
		Content: content,
		Data: mustJSON(map[string]any{
			"flow": name, "path": path, "steps": len(f.Steps),
			"skipped": skipped, "fallbackSteps": fallback,
			"insideWorkspace": insideDir(scope.WorkspaceDir, path),
		}),
	}, nil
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

// buildFlowFromMessages 把消息里的工具调用/结果压成 flow 骨架。
// 带 selector 的 act 记 selector；只有自然语言 instruction 的 act 记成 fallback.act，
// 第一次执行时由动作模型补上真实选择器（写进 lock）。失败的工具调用一律跳过。
func BuildFlowFromMessages(msgs []agent.Message, name string, slot int) (*Flow, int) {
	f := &Flow{Version: 1, Name: name, Slot: slot}
	skipped := 0
	started := false
	idx := 0
	failed := failedToolCalls(msgs)

	for i, m := range msgs {
		if strings.TrimSpace(m.ToolName) == "" {
			continue
		}
		args := parseToolArgs(m.Arguments)
		switch m.ToolName {
		case "browser_open":
			rawURL := stringArg(args["url"])
			if rawURL == "" || failed[i] {
				continue
			}
			if !started {
				f.Start = rawURL
				started = true
				continue
			}
			idx++
			f.Steps = append(f.Steps, FlowStep{
				ID: fmt.Sprintf("s%d", idx), Do: "goto", URL: rawURL, Checkpoint: true,
			})

		case "browser_act":
			if failed[i] {
				skipped++
				continue
			}
			selector := stringArg(args["selector"])
			instr := stringArg(args["instruction"])
			if selector == "" && instr == "" {
				skipped++
				continue
			}
			// 优先用 Stagehand 实际执行的动作（结果里的 actions）：模型只写了
			// 「把 Title 改成 X」时，参数里没有 method，但实际动作是 fill + 值。
			if selector == "" {
				if steps := stepsFromActions(actResultActions(msgs, i), instr, &idx); len(steps) > 0 {
					f.Steps = append(f.Steps, steps...)
					continue
				}
			}
			do := "click"
			if method := strings.ToLower(stringArg(args["method"])); method != "" {
				do = recordMethod(method)
				if do == "" {
					skipped++
					continue
				}
			}
			idx++
			st := FlowStep{ID: fmt.Sprintf("s%d", idx), Do: do, Selector: selector}
			switch do {
			case "fill", "type":
				if v := firstStringArg(args["arguments"]); v != "" {
					st.Value = v
				}
			case "select":
				st.Values = stringArgs(args["arguments"])
			}
			if instr != "" {
				st.Fallback = &FlowFallback{Act: instr}
			}
			f.Steps = append(f.Steps, st)

		case "browser_extract":
			instr := stringArg(args["instruction"])
			if instr == "" || failed[i] {
				continue
			}
			idx++
			f.Steps = append(f.Steps, FlowStep{ID: fmt.Sprintf("s%d", idx), Do: "extract", Instruction: instr})
		}
	}
	return f, skipped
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
	default:
		return ""
	}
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

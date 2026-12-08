package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var observeSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "instruction": {"type": "string", "description": "要找什么可执行动作，例如 找到所有可点击的搜索结果 / 找登录按钮"},
    "page_id":     {"type": "string", "description": "在哪个标签观察；省略时用当前活跃标签"},
    "within":      {"type": "string", "description": "可选：只在这个容器内找（CSS 或 XPath，例如 #main 或 xpath=//table）。页面很大时能显著省 token"},
    "ignore":      {"type": "array", "items": {"type": "string"}, "description": "可选：排除这些子树（CSS 或 XPath，例如导航、cookie 弹窗）"}
  },
  "required": ["instruction"],
  "additionalProperties": false
}`)

// ObserveTool 只读地列出页面上可执行的动作。
type ObserveTool struct{ mgr *Manager }

var _ agent.Tool = (*ObserveTool)(nil)

func NewObserveTool(mgr *Manager) *ObserveTool { return &ObserveTool{mgr: mgr} }

func (*ObserveTool) Name() string { return "browser_observe" }

func (*ObserveTool) Description() string {
	return "观察页面，返回与 instruction 匹配的可执行动作（选择器、描述、可访问名、方法、参数）。" +
		"这是只读操作，不会点击或提交。适合在执行 browser_act 前确认页面上到底有什么：" +
		"把结果里的 selector 和 method 原样传给 browser_act（selector=...），就能确定性执行，不用再让模型找一遍元素。" +
		"图标按钮也会带 name（aria-label / title / placeholder / 可见文本）与 disabled，不用再逐个 hover 猜 tooltip。"
}

func (*ObserveTool) Schema() json.RawMessage { return observeSchema }

func (*ObserveTool) Effect() agent.Effect { return agent.EffectRead }

func (*ObserveTool) ToolTimeout() time.Duration { return 120 * time.Second }

func (t *ObserveTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Instruction string   `json:"instruction"`
		PageID      string   `json:"page_id"`
		Within      string   `json:"within"`
		Ignore      []string `json:"ignore"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_observe: "+err.Error()), nil
	}
	instruction := strings.TrimSpace(in.Instruction)
	if instruction == "" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_observe: instruction is required"), nil
	}

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_observe", err)
	}
	defer h.Release()

	actions, err := h.Page().Observe(ctx, ObserveRequest{
		Instruction: instruction,
		Scope:       Scope{Within: strings.TrimSpace(in.Within), Ignore: in.Ignore},
	})
	if err != nil {
		return toolError("browser_observe", err)
	}
	raw := mustJSON(actions)
	if len(actions) == 0 {
		return agent.ToolResult{
			Content: "没有找到匹配的可执行动作。可以换一种说法，或先用 browser_screenshot 看看页面。",
			Data:    raw,
		}, nil
	}
	return agent.ToolResult{
		Content: fmt.Sprintf("找到 %d 个可执行动作：\n%s", len(actions), prettyJSON(raw)),
		Data:    raw,
	}, nil
}

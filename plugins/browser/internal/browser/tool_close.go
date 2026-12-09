package browser

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var closeSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id": {"type": "string", "description": "要关闭的标签；省略时关闭当前活跃标签"},
    "label":   {"type": "string", "description": "也可以用创建时给的 label 定位标签"},
    "all":     {"type": "boolean", "description": "true 时关闭本会话的所有标签；同工作区没有其他会话在用时连 Chrome 一起关闭"}
  },
  "additionalProperties": false
}`)

// CloseTool 关闭标签或整个浏览器。
type CloseTool struct{ mgr *Manager }

var _ agent.Tool = (*CloseTool)(nil)

func NewCloseTool(mgr *Manager) *CloseTool { return &CloseTool{mgr: mgr} }

func (*CloseTool) Name() string { return "browser_close" }

func (*CloseTool) Description() string {
	return "关闭浏览器标签，或传 all=true 关闭本会话的全部标签。浏览器由同工作区的会话共用（共享登录态），" +
		"只有没有其他会话在用时才会关闭浏览器。Dock 模式下默认只关本会话认领的标签，用户手动开的标签不动；" +
		"关闭后再次调用 browser_open 会自动打开新标签。"
}

func (*CloseTool) Schema() json.RawMessage { return closeSchema }

func (*CloseTool) Effect() agent.Effect { return agent.EffectRead }

func (*CloseTool) ToolTimeout() time.Duration { return 60 * time.Second }

func (t *CloseTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID string `json:"page_id"`
		Label  string `json:"label"`
		All    bool   `json:"all"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_close: "+err.Error()), nil
	}
	scope := scopeOf(ctx)

	if in.All {
		if err := t.mgr.CloseSession(ctx, scope); err != nil {
			return toolError("browser_close", err)
		}
		return agent.ToolResult{Content: "已关闭本会话的所有浏览器。"}, nil
	}

	ref := strings.TrimSpace(in.PageID)
	if ref == "" {
		ref = strings.TrimSpace(in.Label)
	}
	info, err := t.mgr.ClosePage(ctx, scope, ref)
	if err != nil {
		return toolError("browser_close", err)
	}
	return agent.ToolResult{
		Content: "已关闭标签 " + info.ID + "。",
		Data:    mustJSON(map[string]any{"page": info}),
	}, nil
}

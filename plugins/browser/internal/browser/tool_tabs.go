package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var tabsSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "operation": {
      "type": "string",
      "enum": ["list", "new", "switch", "close"],
      "description": "list = 列出所有标签；new = 新建标签；switch = 切换到指定标签；close = 关闭指定标签"
    },
    "page_id": {"type": "string", "description": "目标标签的 page_id；switch / close 可只给 label"},
    "label":   {"type": "string", "description": "给新标签起一个功能名（例如 查价格 / 填表单）；也可作为 switch / close 的定位方式"},
    "url":     {"type": "string", "description": "new 时可选的初始 URL，必须是 http(s)"}
  },
  "required": ["operation"],
  "additionalProperties": false
}`)

// TabsTool 管理多标签：一个功能一个 tab。
type TabsTool struct{ mgr *Manager }

var _ agent.Tool = (*TabsTool)(nil)

func NewTabsTool(mgr *Manager) *TabsTool { return &TabsTool{mgr: mgr} }

func (*TabsTool) Name() string { return "browser_tabs" }

func (*TabsTool) Description() string {
	return "管理浏览器标签页：list 列出所有页面（含 page_id、标题、URL、label、是否活跃），" +
		"new 新建标签（可带 url / label），switch 切换活跃标签，close 关闭标签。" +
		"多页面任务里先用 new 为每个功能开一个 tab，再在 browser_* 工具里用 page_id 指定。" +
		"标签显示在桌面应用右侧的 Dock（没有桌面壳时是独立的本地 Chrome 窗口），用户可以看到并接管。"
}

func (*TabsTool) Schema() json.RawMessage { return tabsSchema }

func (*TabsTool) Effect() agent.Effect { return agent.EffectRead }

func (*TabsTool) ToolTimeout() time.Duration { return 60 * time.Second }

func (t *TabsTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Operation string `json:"operation"`
		PageID    string `json:"page_id"`
		Label     string `json:"label"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_tabs: "+err.Error()), nil
	}
	op := strings.ToLower(strings.TrimSpace(in.Operation))
	scope := scopeOf(ctx)
	ref := strings.TrimSpace(in.PageID)
	if ref == "" {
		ref = strings.TrimSpace(in.Label)
	}

	switch op {
	case "list":
		pages, err := t.mgr.List(ctx, scope)
		if err != nil {
			return toolError("browser_tabs", err)
		}
		return agent.ToolResult{
			Content: formatPageList(pages),
			Data:    mustJSON(map[string]any{"pages": pages}),
		}, nil

	case "new":
		rawURL := strings.TrimSpace(in.URL)
		if rawURL != "" {
			if err := t.mgr.policyCheck(rawURL); err != nil {
				return toolError("browser_tabs", err)
			}
		}
		h, err := t.mgr.NewPage(ctx, scope, rawURL, strings.TrimSpace(in.Label))
		if err != nil {
			return toolError("browser_tabs", err)
		}
		info := t.mgr.pageInfo(ctx, h.ps, true)
		h.Release()
		return agent.ToolResult{
			Content: fmt.Sprintf("已新建标签 %s（%s）", info.ID, firstNonEmpty(info.Title, firstNonEmpty(info.URL, "空白页"))),
			Data:    mustJSON(map[string]any{"page": info}),
		}, nil

	case "switch":
		if ref == "" {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_tabs: switch 需要 page_id 或 label"), nil
		}
		info, err := t.mgr.SetActive(ctx, scope, ref)
		if err != nil {
			return toolError("browser_tabs", err)
		}
		return agent.ToolResult{
			Content: fmt.Sprintf("已切换到标签 %s（%s）", info.ID, firstNonEmpty(info.Title, info.URL)),
			Data:    mustJSON(map[string]any{"page": info}),
		}, nil

	case "close":
		if ref == "" {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_tabs: close 需要 page_id 或 label"), nil
		}
		info, err := t.mgr.ClosePage(ctx, scope, ref)
		if err != nil {
			return toolError("browser_tabs", err)
		}
		return agent.ToolResult{
			Content: "已关闭标签 " + info.ID,
			Data:    mustJSON(map[string]any{"page": info}),
		}, nil

	default:
		return agent.FailCode(agent.CodeInvalidArgs, "browser_tabs: operation 必须是 list / new / switch / close"), nil
	}
}

func formatPageList(pages []PageInfo) string {
	if len(pages) == 0 {
		return "当前没有打开的页面。"
	}
	var b strings.Builder
	b.WriteString("当前页面：")
	for _, p := range pages {
		b.WriteString("\n- slot ")
		b.WriteString(strconv.Itoa(p.Slot))
		b.WriteString(" ")
		b.WriteString(p.ID)
		if p.Label != "" {
			b.WriteString(" [")
			b.WriteString(p.Label)
			b.WriteString("]")
		}
		if p.Active {
			b.WriteString(" (活跃)")
		}
		if p.Title != "" {
			b.WriteString(" ")
			b.WriteString(p.Title)
		}
		if p.URL != "" {
			b.WriteString(" <")
			b.WriteString(p.URL)
			b.WriteString(">")
		}
	}
	return b.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

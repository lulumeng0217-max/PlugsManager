package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var waitSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id":    {"type": "string", "description": "等哪个标签；省略时用当前活跃标签"},
    "mode":       {"type": "string", "enum": ["selector", "load", "function"], "description": "selector = 等元素到达某个状态；load = 等页面加载状态；function = 在页面里轮询一段 JS 表达式直到为真。默认 load"},
    "selector":   {"type": "string", "description": "mode=selector 时的选择器（CSS / XPath / text=）"},
    "state":      {"type": "string", "enum": ["visible", "attached", "hidden", "detached"], "description": "mode=selector 时等待的状态，默认 visible"},
    "load_state": {"type": "string", "enum": ["domcontentloaded", "load", "networkidle"], "description": "mode=load 时等待的加载状态，默认 domcontentloaded（SPA 后台会持续轮询，networkidle 往往永远不到）"},
    "expression": {"type": "string", "description": "mode=function 时轮询的 JS 表达式，返回真值即结束，例如 document.querySelector('#done') !== null"},
    "timeout_ms": {"type": "integer", "minimum": 1000, "maximum": 300000, "description": "等待上限，默认 15000"}
  },
  "required": ["mode"],
  "additionalProperties": false
}`)

// WaitTool 是唯一的显式等待原语：点完保存、翻页之后先等页面稳定，再抽取或截图。
//
// 没有它的时候，模型只能靠反复截图/抽取去撞状态，既贵又容易重复点击。
type WaitTool struct{ mgr *Manager }

var _ agent.Tool = (*WaitTool)(nil)

func NewWaitTool(mgr *Manager) *WaitTool { return &WaitTool{mgr: mgr} }

func (*WaitTool) Name() string { return "browser_wait" }

func (*WaitTool) Description() string {
	return "等待页面到达某个状态，不点击、不消耗模型 token。" +
		"mode=selector 等元素出现/消失（visible/attached/hidden/detached）；" +
		"mode=load 等加载状态（domcontentloaded/load/networkidle，默认 domcontentloaded）；" +
		"mode=function 在浏览器里轮询一段 JS 表达式直到为真（适合等 loading 消失、列表渲染完）。" +
		"点击提交、翻页、切换筛选之后，先 wait 再 browser_extract / browser_screenshot。" +
		"后台类 SPA 常有持续轮询，networkidle 基本到不了；需要精确判断时用 selector / function。"
}

func (*WaitTool) Schema() json.RawMessage { return waitSchema }

func (*WaitTool) Effect() agent.Effect { return agent.EffectRead }

func (*WaitTool) ToolTimeout() time.Duration { return 330 * time.Second }

func (t *WaitTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID     string `json:"page_id"`
		Mode       string `json:"mode"`
		Selector   string `json:"selector"`
		State      string `json:"state"`
		LoadState  string `json:"load_state"`
		Expression string `json:"expression"`
		TimeoutMS  int64  `json:"timeout_ms"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_wait: "+err.Error()), nil
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != "selector" && mode != "load" && mode != "function" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_wait: mode 必须是 selector / load / function"), nil
	}
	timeout := 15 * time.Second
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
	}
	if timeout < time.Second {
		timeout = time.Second
	}
	if timeout > 5*time.Minute {
		timeout = 5 * time.Minute
	}

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_wait", err)
	}
	defer h.Release()

	switch mode {
	case "selector":
		selector := strings.TrimSpace(in.Selector)
		if selector == "" {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_wait: mode=selector 需要 selector"), nil
		}
		state := firstNonEmpty(strings.TrimSpace(in.State), "visible")
		if err := h.Page().WaitFor(ctx, selector, state, timeout); err != nil {
			return toolError("browser_wait", err)
		}
		return agent.ToolResult{
			Content: fmt.Sprintf("已等到 %s 进入 %s（page_id=%s）", selector, state, h.ID),
			Data:    mustJSON(map[string]any{"pageId": h.ID, "mode": mode, "selector": selector, "state": state}),
		}, nil
	case "load":
		state := firstNonEmpty(strings.TrimSpace(in.LoadState), "domcontentloaded")
		if err := h.Page().WaitForLoad(ctx, state, timeout); err != nil {
			// networkidle 在持续轮询的后台里永远到不了。把它当 tool_error 会让模型
			// 以为「刚才的点击/保存失败了」，转而去截图、重试、再验证一遍。
			// 只对「超时」降级：页面已关、CDP 断开这类真错误仍然要报错。
			if state == "networkidle" && waitTimedOut(err) {
				content := fmt.Sprintf("页面仍有持续请求，%s 未达到（已等 %s）；可以继续读取，必要时改用 selector / function 精确等待（page_id=%s）",
					state, timeout, h.ID)
				return agent.ToolResult{
					Content: content,
					Data: mustJSON(map[string]any{
						"pageId": h.ID, "mode": mode, "loadState": state,
						"settled": false, "note": "networkidle_unavailable",
					}),
				}, nil
			}
			return toolError("browser_wait", err)
		}
		return agent.ToolResult{
			Content: fmt.Sprintf("页面已到达 %s（page_id=%s）", state, h.ID),
			Data: mustJSON(map[string]any{"pageId": h.ID, "mode": mode, "loadState": state, "settled": true}),
		}, nil
	default:
		expr := strings.TrimSpace(in.Expression)
		if expr == "" {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_wait: mode=function 需要 expression"), nil
		}
		if err := h.Page().WaitForFunction(ctx, expr, timeout); err != nil {
			return toolError("browser_wait", err)
		}
		return agent.ToolResult{
			Content: fmt.Sprintf("表达式已为真（page_id=%s）", h.ID),
			Data:    mustJSON(map[string]any{"pageId": h.ID, "mode": mode, "expression": expr}),
		}, nil
	}
}

// waitTimedOut 判断等待失败是不是「时间到了」而不是页面/连接坏了。
// 只有超时才允许把 networkidle 降级；页面已关、CDP 断开仍然要报错。
func waitTimedOut(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout")
}

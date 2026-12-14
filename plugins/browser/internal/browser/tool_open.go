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

var openSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "url":      {"type": "string", "description": "要打开的 http(s) 地址；navigation=goto 时必填"},
    "page_id":  {"type": "string", "description": "在已有标签里导航；省略则用当前槽位的活跃标签"},
    "new_tab":  {"type": "boolean", "description": "true 时强制新建一个标签再打开"},
    "slot":     {"type": "integer", "minimum": 1, "description": "浏览器槽位（1..maxBrowsers，默认 3）。不同槽位是独立 Chrome，cookie 互不影响；省略表示沿用当前槽位"},
    "navigation": {
      "type": "string",
      "enum": ["goto", "back", "forward", "reload"],
      "description": "默认 goto 打开 url；back / forward 走标签历史，reload 刷新当前页（这三个不需要 url）"
    }
  },
  "additionalProperties": false
}`)

// OpenTool 打开 / 导航页面。首次调用会懒启动可见的本地 Chrome。
type OpenTool struct{ mgr *Manager }

var _ agent.Tool = (*OpenTool)(nil)

func NewOpenTool(mgr *Manager) *OpenTool { return &OpenTool{mgr: mgr} }

func (*OpenTool) Name() string { return "browser_open" }

func (*OpenTool) Description() string {
	return "打开一个网页或做前进/后退/刷新。第一次调用会在桌面应用右侧的 Dock 里打开浏览器" +
		"（没有桌面壳时启动独立 Chrome 窗口；两种情况用户都能直接接管）。" +
		"默认 navigation=goto 在当前槽位的活跃标签里打开 url；new_tab=true 会新开标签，page_id 指定标签。" +
		"同一会话的标签会一直保留：先用 browser_tabs(list) 看已有标签，同站点同功能就传它的 page_id 复用，" +
		"不同站点或要并排保留的另一个功能再用 new_tab=true。" +
		"navigation=back / forward / reload 走标签历史或刷新，不需要 url。" +
		"需要第二个浏览器（独立 cookie / 独立登录）时传 slot=2（最多 maxBrowsers 个槽位）；" +
		"桌面壳里每个会话默认分到自己的那台浏览器（并发的会话互不抢焦点），不用自己传 slot；" +
		"返回 page_id、标题和最终 URL，后续用 page_id 在 browser_act / browser_observe / browser_extract / browser_screenshot 里指定页面。"
}

func (*OpenTool) Schema() json.RawMessage { return openSchema }

func (*OpenTool) Effect() agent.Effect { return agent.EffectRead }

func (*OpenTool) ToolTimeout() time.Duration { return 120 * time.Second }

func (t *OpenTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		URL        string `json:"url"`
		PageID     string `json:"page_id"`
		NewTab     bool   `json:"new_tab"`
		Slot       int    `json:"slot"`
		Navigation string `json:"navigation"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_open: "+err.Error()), nil
	}
	nav := strings.ToLower(strings.TrimSpace(in.Navigation))
	if nav == "" {
		nav = "goto"
	}
	rawURL := strings.TrimSpace(in.URL)
	switch nav {
	case "goto":
		if rawURL == "" {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_open: url is required"), nil
		}
		if err := t.mgr.policyCheck(rawURL); err != nil {
			return toolError("browser_open", err)
		}
	case "back", "forward", "reload":
		// 走历史 / 刷新，不需要（也不接受）URL。
	default:
		return agent.FailCode(agent.CodeInvalidArgs, "browser_open: navigation 必须是 goto / back / forward / reload"), nil
	}

	scope := scopeOf(ctx)
	ref := strings.TrimSpace(in.PageID)
	note := ""

	if nav != "goto" {
		h, err := t.mgr.AcquirePage(ctx, scope, ref)
		if err != nil {
			return toolError("browser_open", err)
		}
		defer h.Release()
		switch nav {
		case "back":
			err = h.Page().GoBack(ctx)
		case "forward":
			err = h.Page().GoForward(ctx)
		case "reload":
			err = h.Page().Reload(ctx)
		}
		if err != nil {
			return toolError("browser_open", err)
		}
		info := t.mgr.pageInfo(ctx, h.ps, t.mgr.isActive(h))
		label := map[string]string{"back": "已后退", "forward": "已前进", "reload": "已刷新"}[nav]
		return agent.ToolResult{
			Content: fmt.Sprintf("%s：%s（%s，page_id=%s）", label, firstNonEmpty(info.Title, info.URL), info.URL, info.ID),
			Data:    mustJSON(map[string]any{"page": info, "navigation": nav}),
		}, nil
	}

	// 指定标签时优先在它里面导航；标签或整只浏览器已经被用户手动关掉时，
	// 退回新建标签（Manager 会重新拉起浏览器），避免"关掉窗口后再也打不开"。
	if ref != "" || !in.NewTab {
		h, err := t.mgr.AcquirePageIn(ctx, scope, ref, in.Slot)
		if err == nil {
			gotoErr := h.Page().Goto(ctx, rawURL)
			if gotoErr == nil {
				info := t.mgr.pageInfo(ctx, h.ps, t.mgr.isActive(h))
				h.Release()
				return openResult(info, ""), nil
			}
			h.Release()
			if !errors.Is(gotoErr, ErrRuntimeGone) {
				return toolError("browser_open", gotoErr)
			}
			// 浏览器在导航前一刻被关掉：落到下面新建标签。
		} else if !errors.Is(err, ErrPageNotFound) && !errors.Is(err, ErrPageClosed) {
			return toolError("browser_open", err)
		}
		if ref != "" {
			note = "原标签已不存在，已在新标签打开"
		}
	}

	h, err := t.mgr.NewPageIn(ctx, scope, rawURL, "", in.Slot)
	if err != nil {
		return toolError("browser_open", err)
	}
	info := t.mgr.pageInfo(ctx, h.ps, true)
	h.Release()
	return openResult(info, note), nil
}

func openResult(info PageInfo, note string) agent.ToolResult {
	title := firstNonEmpty(info.Title, "未命名")
	content := fmt.Sprintf("已打开 %s（标题：%s，slot=%d，page_id=%s）", info.URL, title, info.Slot, info.ID)
	if note != "" {
		content += "，" + note
	}
	return agent.ToolResult{
		Content: content,
		Data:    mustJSON(map[string]any{"page": info}),
	}
}

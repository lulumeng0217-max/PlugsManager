package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"goagent/agent"
)

var screenshotSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id":   {"type": "string", "description": "截哪个标签；省略时用当前活跃标签"},
    "full_page": {"type": "boolean", "description": "true 截整页（包括滚动区域），默认只截当前视口"}
  },
  "additionalProperties": false
}`)

// ScreenshotTool 截取页面并作为图片附件返回。
type ScreenshotTool struct{ mgr *Manager }

var _ agent.Tool = (*ScreenshotTool)(nil)

func NewScreenshotTool(mgr *Manager) *ScreenshotTool { return &ScreenshotTool{mgr: mgr} }

func (*ScreenshotTool) Name() string { return "browser_screenshot" }

func (*ScreenshotTool) Description() string {
	return "截取指定标签的页面截图，图片会直接展示在对话里。用于确认页面状态、给用户看执行结果，或在 act 失败时排查页面。" +
		"full_page=true 截整页，否则只截当前视口。"
}

func (*ScreenshotTool) Schema() json.RawMessage { return screenshotSchema }

func (*ScreenshotTool) Effect() agent.Effect { return agent.EffectRead }

func (*ScreenshotTool) ToolTimeout() time.Duration { return 60 * time.Second }

func (t *ScreenshotTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID   string `json:"page_id"`
		FullPage bool   `json:"full_page"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_screenshot: "+err.Error()), nil
	}

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), in.PageID)
	if err != nil {
		return toolError("browser_screenshot", err)
	}
	defer h.Release()

	data, err := h.Page().Screenshot(ctx, in.FullPage)
	if err != nil {
		return toolError("browser_screenshot", err)
	}
	name := fmt.Sprintf("browser-%s.png", time.Now().Format("20060102-150405"))
	res := agent.ToolResult{
		Content: fmt.Sprintf("已截取页面截图（page_id=%s，full_page=%v）。", h.ID, in.FullPage),
		Data:    mustJSON(map[string]any{"pageId": h.ID, "fullPage": in.FullPage}),
		Attachments: []agent.ToolAttachment{{
			Kind:     "image",
			Name:     name,
			MIMEType: "image/png",
			Data:     data,
		}},
	}
	if t.mgr.cfg.FeedScreenshots() {
		// 标记回灌：agent 层会压缩后补一条 user 多模态消息，
		// 模型不支持视觉时自动拦掉。
		res = res.FeedToModel("image")
	}
	return res, nil
}

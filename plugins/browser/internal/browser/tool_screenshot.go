package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var screenshotSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id":   {"type": "string", "description": "截哪个标签；省略时用当前活跃标签"},
    "full_page": {"type": "boolean", "description": "true 截整页（包括滚动区域），默认只截当前视口"},
    "format":    {"type": "string", "enum": ["png", "pdf"], "description": "png = 页面截图（默认）；pdf = 走 Chrome 打印管线导出当前页面，适合当交付物"}
  },
  "additionalProperties": false
}`)

// ScreenshotTool 截取页面并作为图片附件返回；format=pdf 时导出 PDF。
type ScreenshotTool struct{ mgr *Manager }

var _ agent.Tool = (*ScreenshotTool)(nil)

func NewScreenshotTool(mgr *Manager) *ScreenshotTool { return &ScreenshotTool{mgr: mgr} }

func (*ScreenshotTool) Name() string { return "browser_screenshot" }

func (*ScreenshotTool) Description() string {
	return "截取指定标签的页面截图，图片会直接展示在对话里。用于确认页面状态、给用户看执行结果，或在 act 失败时排查页面。" +
		"full_page=true 截整页，否则只截当前视口；format=pdf 导出 PDF（适合交付/存档，不做视觉回灌）。"
}

func (*ScreenshotTool) Schema() json.RawMessage { return screenshotSchema }

func (*ScreenshotTool) Effect() agent.Effect { return agent.EffectRead }

func (*ScreenshotTool) ToolTimeout() time.Duration { return 120 * time.Second }

func (t *ScreenshotTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID   string `json:"page_id"`
		FullPage bool   `json:"full_page"`
		Format   string `json:"format"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_screenshot: "+err.Error()), nil
	}
	format := firstNonEmpty(in.Format, "png")

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), in.PageID)
	if err != nil {
		return toolError("browser_screenshot", err)
	}
	defer h.Release()

	stamp := time.Now().Format("20060102-150405")
	if format == "pdf" {
		data, err := h.Page().PDF(ctx, PDFOptions{PrintBackground: true})
		if err != nil {
			return toolError("browser_screenshot", err)
		}
		return agent.ToolResult{
			Content: fmt.Sprintf("已导出 PDF（page_id=%s）。", h.ID),
			Data:    mustJSON(map[string]any{"pageId": h.ID, "format": "pdf"}),
			Attachments: []agent.ToolAttachment{{
				Kind:     "file",
				Name:     fmt.Sprintf("browser-%s.pdf", stamp),
				MIMEType: "application/pdf",
				Data:     data,
			}},
		}, nil
	}

	data, err := h.Page().Screenshot(ctx, in.FullPage)
	if err != nil {
		return toolError("browser_screenshot", err)
	}
	// 顺手在右侧 Dock 开一张截图标签（按 page_id 复用同一个标签）。
	// 图片仍然照常作为附件回给模型/对话，这里只是给人一个常驻的查看入口。
	// 超过 4 MB 的 PNG 跳过：base64 后可能撞上壳 8 MB 的请求体上限。
	t.showInDock(ctx, h.ID, stamp, data)
	res := agent.ToolResult{
		Content: fmt.Sprintf("已截取页面截图（page_id=%s，full_page=%v）。", h.ID, in.FullPage),
		Data:    mustJSON(map[string]any{"pageId": h.ID, "fullPage": in.FullPage}),
		Attachments: []agent.ToolAttachment{{
			Kind:     "image",
			Name:     fmt.Sprintf("browser-%s.png", stamp),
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

// showInDock 把截图推到桌面壳的右侧 Dock：base64 内联，不落盘；
// 按 page_id 生成稳定 key，同一页面反复截图只刷新同一个标签。
func (t *ScreenshotTool) showInDock(ctx context.Context, pageID, stamp string, data []byte) {
	if t.mgr == nil || t.mgr.panel == nil || len(data) == 0 || len(data) > 4<<20 {
		return
	}
	payload := map[string]any{
		"kind":      "image",
		"title":     "页面截图 " + stamp,
		"key":       "screenshot:" + pageID,
		"dataUrl":   "data:image/png;base64," + base64.StdEncoding.EncodeToString(data),
		"mediaType": "image/png",
		"size":      len(data),
	}
	if err := t.mgr.panel.OpenLocal(ctx, payload); err != nil {
		// Dock 打不开不影响截图本身：附件照常返回给模型和对话。
		t.mgr.logger.Warn("browser: 截图没能推到 Dock", "page", pageID, "err", err)
	}
}

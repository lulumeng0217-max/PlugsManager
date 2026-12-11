package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var viewportSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id":             {"type": "string", "description": "在哪个标签设置；省略时用当前活跃标签"},
    "width":               {"type": "integer", "minimum": 200, "maximum": 4096, "description": "视口宽度（CSS 像素），桌面常用 1440"},
    "height":              {"type": "integer", "minimum": 200, "maximum": 4096, "description": "视口高度（CSS 像素），桌面常用 900；手机竖屏常用 390×844"},
    "device_scale_factor": {"type": "number", "description": "可选：设备像素比，默认 1；高清截图可填 2"}
  },
  "required": ["width", "height"],
  "additionalProperties": false
}`)

// ViewportTool 设置标签页视口尺寸（CSS 像素）。
//
// 它是页级设置，一直生效到再次修改或标签关闭：响应式站点在窄屏会换成汉堡菜单/卡片流，
// 想按桌面版抓列表就先把它设回 1440；想确认手机版排版就先设成 390×844 再截图。
type ViewportTool struct{ mgr *Manager }

var _ agent.Tool = (*ViewportTool)(nil)

func NewViewportTool(mgr *Manager) *ViewportTool { return &ViewportTool{mgr: mgr} }

func (*ViewportTool) Name() string { return "browser_viewport" }

func (*ViewportTool) Description() string {
	return "设置当前标签页的视口大小（CSS 像素），用于响应式页面：桌面版列表用 1440×900，" +
		"手机版排版用 390×844；也可以用来让截图尺寸固定。设置会一直生效到再次修改或标签关闭。" +
		"改完尺寸后建议先 browser_wait 再截图/抽取，让页面按新宽度重排完成。" +
		"在 Dock 里由应用按这个尺寸排版，栏位放不下时用户横向滚动、截图仍是完整视口（device_scale_factor 不生效）。"
}

func (*ViewportTool) Schema() json.RawMessage { return viewportSchema }

func (*ViewportTool) Effect() agent.Effect { return agent.EffectRead }

func (t *ViewportTool) ToolTimeout() time.Duration { return time.Minute }

func (t *ViewportTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID            string  `json:"page_id"`
		Width             int     `json:"width"`
		Height            int     `json:"height"`
		DeviceScaleFactor float64 `json:"device_scale_factor"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_viewport: "+err.Error()), nil
	}
	if in.Width < 200 || in.Width > 4096 || in.Height < 200 || in.Height > 4096 {
		return agent.FailCode(agent.CodeInvalidArgs,
			"browser_viewport: width/height 必须在 200..4096 之间"), nil
	}
	if in.DeviceScaleFactor < 0 || in.DeviceScaleFactor > 4 {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_viewport: device_scale_factor 必须在 0..4 之间"), nil
	}

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_viewport", err)
	}
	defer h.Release()

	if err := h.Page().SetViewport(ctx, in.Width, in.Height, in.DeviceScaleFactor); err != nil {
		return toolError("browser_viewport", err)
	}
	content := fmt.Sprintf("视口已设为 %d×%d（page_id=%s）", in.Width, in.Height, h.ID)
	return agent.ToolResult{
		Content: content,
		Data: mustJSON(map[string]any{
			"pageId":            h.ID,
			"width":             in.Width,
			"height":            in.Height,
			"deviceScaleFactor": in.DeviceScaleFactor,
		}),
	}, nil
}

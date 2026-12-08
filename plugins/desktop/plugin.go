// plugin.go 把「桌面壳的子窗口」包装成两个插件工具：
//
//	open_window   打开一个子窗口（加载 URL 或直接渲染 HTML）
//	close_window  关闭子窗口（按 id，或 all=true 全关）
//
// 为什么是进程外插件：窗口能力属于桌面壳（Electron），不是 Agent 核心能力。
// 壳在 loopback 上暴露控制端点，本插件直接用继承来的环境变量调用；
// 工具随着插件启停，宿主核心（agent/tools）不再包含任何 Electron 相关代码。
//
// 没有 GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN 时（CLI / -demo / 单测），
// Setup 返回 0 个工具：插件正常启动，但不会让模型看到不存在的窗口能力。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gitee.com/meng-cl/goagent/plugins/sdk"
)

const (
	pluginName    = "desktop"
	pluginVersion = "1.0.0"

	// shutdownCloseTimeout 是停止时关闭全部子窗口的等待上限。
	shutdownCloseTimeout = 3 * time.Second
)

var (
	openWindowSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "url":    {"type": "string", "description": "要打开的 http(s) 绝对地址；与 html 二选一"},
    "html":   {"type": "string", "description": "直接渲染的 HTML 片段（可含脚本）；与 url 二选一"},
    "title":  {"type": "string", "description": "窗口标题"},
    "width":  {"type": "integer", "minimum": 420, "maximum": 3840, "description": "窗口宽度（像素），省略则用壳的默认值 920；屏幕放不下时壳会压缩到最小 420"},
    "height": {"type": "integer", "minimum": 280, "maximum": 2160, "description": "窗口高度（像素），省略则用壳的默认值 660；屏幕放不下时壳会压缩到最小 280"},
    "id":     {"type": "string", "description": "自定义窗口标识；同名窗口会复用并前置，便于后续 close_window 定位"},
    "modal":  {"type": "boolean", "description": "是否模态（阻塞主窗口交互）"}
  },
  "additionalProperties": false
}`)

	closeWindowSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "id":  {"type": "string", "description": "要关闭的窗口 id（open_window 的返回值）"},
    "all": {"type": "boolean", "description": "为 true 时关闭全部子窗口"}
  },
  "additionalProperties": false
}`)
)

// newPlugin 返回插件定义，交给 sdk.Serve。
func newPlugin() sdk.Plugin {
	p := &plugin{}
	return sdk.Plugin{
		Name:       pluginName,
		Version:    pluginVersion,
		Setup:      p.setup,
		OnShutdown: p.shutdown,
	}
}

type plugin struct {
	mu      sync.RWMutex
	control *shellControl
}

// setup 在桌面壳里返回两个工具；没有壳注入的控制通道时返回 nil（插件仍 active）。
func (p *plugin) setup(_ context.Context, _ *sdk.Handshake) ([]sdk.Tool, error) {
	control, ok := newShellControlFromEnv()
	if !ok {
		slog.Info("desktop shell control is not configured, no window tools provided")
		return nil, nil
	}
	p.mu.Lock()
	p.control = control
	p.mu.Unlock()
	return []sdk.Tool{openWindowTool(control), closeWindowTool(control)}, nil
}

// shutdown 关闭全部子窗口。窗口属于壳，不属于插件进程；插件停止（后端退出或重启）后
// 如果不关，它们会留在桌面上且没有工具能再关掉。
func (p *plugin) shutdown(ctx context.Context) {
	p.mu.RLock()
	control := p.control
	p.mu.RUnlock()
	if control == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownCloseTimeout)
	defer cancel()
	if err := control.closeAll(ctx); err != nil {
		slog.Warn("close child windows on shutdown failed", "err", err)
	}
}

// ── open_window ──────────────────────────────────────────────

func openWindowTool(control *shellControl) sdk.Tool {
	return sdk.Tool{
		Name: "open_window",
		Description: "在用户桌面上打开一个子窗口：加载一个 http(s) 页面，或直接渲染一段 HTML。" +
			"返回窗口 id 与 webContentsId，后续可用 close_window 关闭；" +
			"需要浏览器自动化操作窗口内容时，可把返回值里的 cdp 信息交给外部工具。" +
			"只在桌面客户端内可用。",
		Schema: openWindowSchema,
		// Effect=Read：开窗是可见且可撤销的 UI 行为，不该每次都弹确认卡打断用户。
		// 想改成需要确认，在 configs/permissions.yaml 里给 open_window 写 effect: ask。
		Effect: sdk.EffectRead,
		Run: func(ctx context.Context, call *sdk.Call) (*sdk.Result, error) {
			var in struct {
				URL    string `json:"url"`
				HTML   string `json:"html"`
				Title  string `json:"title"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
				ID     string `json:"id"`
				Modal  bool   `json:"modal"`
			}
			if err := json.Unmarshal(call.Args, &in); err != nil {
				return sdk.Fail("invalid_args", "arguments_invalid: "+err.Error()), nil
			}
			if strings.TrimSpace(in.URL) == "" && strings.TrimSpace(in.HTML) == "" {
				return sdk.Fail("invalid_args", "either url or html is required"), nil
			}
			if u := strings.TrimSpace(in.URL); u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				return sdk.Fail("invalid_args", "url must be an absolute http(s) address"), nil
			}

			payload := map[string]any{
				"url":   strings.TrimSpace(in.URL),
				"html":  in.HTML,
				"title": in.Title,
				"id":    strings.TrimSpace(in.ID),
				"modal": in.Modal,
			}
			// 0 = 调用方没指定：不发这两个字段，让桌面壳用自己的默认尺寸。
			// （发 0 会被壳的 clamp 成最小值 420×280，窗口会小得没法看。）
			if in.Width > 0 {
				payload["width"] = in.Width
			}
			if in.Height > 0 {
				payload["height"] = in.Height
			}

			data, err := control.post(ctx, "/windows/open", payload)
			if err != nil {
				return sdk.Fail("tool_error", "open_window_failed: "+err.Error()), nil
			}

			var info struct {
				ID            string `json:"id"`
				Title         string `json:"title"`
				URL           string `json:"url"`
				WebContentsID int    `json:"webContentsId"`
				Reused        bool   `json:"reused"`
			}
			_ = json.Unmarshal(data, &info)

			verb := "已打开"
			if info.Reused {
				verb = "已复用并前置"
			}
			return &sdk.Result{
				Content: fmt.Sprintf("%s子窗口 %s（标题：%s，webContentsId=%d）",
					verb, info.ID, firstNonEmpty(info.Title, "未命名"), info.WebContentsID),
				DataJson: string(data),
			}, nil
		},
	}
}

// ── close_window ─────────────────────────────────────────────

func closeWindowTool(control *shellControl) sdk.Tool {
	return sdk.Tool{
		Name: "close_window",
		Description: "关闭由 open_window 打开的子窗口：传 id 关闭指定窗口，或传 all=true 全部关闭。" +
			"只在桌面客户端内可用。",
		Schema: closeWindowSchema,
		Effect: sdk.EffectRead,
		Run: func(ctx context.Context, call *sdk.Call) (*sdk.Result, error) {
			var in struct {
				ID  string `json:"id"`
				All bool   `json:"all"`
			}
			if err := json.Unmarshal(call.Args, &in); err != nil {
				return sdk.Fail("invalid_args", "arguments_invalid: "+err.Error()), nil
			}
			if strings.TrimSpace(in.ID) == "" && !in.All {
				return sdk.Fail("invalid_args", "either id or all=true is required"), nil
			}

			data, err := control.post(ctx, "/windows/close", map[string]any{
				"id":  strings.TrimSpace(in.ID),
				"all": in.All,
			})
			if err != nil {
				return sdk.Fail("tool_error", "close_window_failed: "+err.Error()), nil
			}

			var result struct {
				Closed int      `json:"closed"`
				IDs    []string `json:"ids"`
			}
			_ = json.Unmarshal(data, &result)
			if result.Closed == 0 {
				return &sdk.Result{Content: "没有匹配的子窗口（可能已被用户关闭）", DataJson: string(data)}, nil
			}
			return &sdk.Result{
				Content:  fmt.Sprintf("已关闭 %d 个子窗口：%s", result.Closed, strings.Join(result.IDs, ", ")),
				DataJson: string(data),
			}, nil
		},
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

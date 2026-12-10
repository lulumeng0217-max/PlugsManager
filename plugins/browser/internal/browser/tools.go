package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"gitee.com/meng-cl/goagent/agent"
)

// Register 把 browser_* 工具加入注册表。
//
// 这是本包唯一的装配入口：不 import tools/register，也不 import 任何 UI 包。
func (m *Manager) Register(registry *agent.Registry) error {
	if registry == nil {
		return errors.New("browser: nil registry")
	}
	tools := []agent.Tool{}
	// 开页面 / 列标签 / 关标签只在没有 Dock 的独立 Chrome 模式下由插件提供。
	// 有 Dock 时这些是宿主内置工具(dock_open / dock_tabs / dock_navigate / dock_close),
	// 插件只做页面自动化,不再重复提供一套。
	if !m.UsesDock() {
		tools = append(tools, NewTabsTool(m), NewOpenTool(m), NewCloseTool(m))
	}
	tools = append(tools,
		NewActTool(m),
		NewObserveTool(m),
		NewExtractTool(m),
		NewScreenshotTool(m),
		NewWaitTool(m),
		NewUploadTool(m),
		NewViewportTool(m),
		NewFlowTool(m),
		NewFlowBatchTool(m),
		NewFlowRecordTool(m),
	)
	for _, t := range tools {
		if err := registry.Add(t); err != nil {
			return err
		}
	}
	return nil
}

func scopeOf(ctx context.Context) agent.RequestScope {
	scope, _ := agent.ScopeFromContext(ctx)
	return scope
}

// toolError 把内部错误映射成稳定的工具错误码，避免模型只能看到一坨英文。
func toolError(op string, err error) (agent.ToolResult, error) {
	msg := op + ": " + err.Error()
	switch {
	case errors.Is(err, ErrURLBlocked):
		return agent.FailCode(agent.CodeDenied, msg), nil
	case errors.Is(err, ErrPageNotFound), errors.Is(err, ErrPageClosed):
		return agent.FailCode(agent.CodeNotFound, msg+"(没有这个页面:先打开一个页面,再把它的 page_id 传进来)"), nil
	case errors.Is(err, ErrInvalidSlot), errors.Is(err, ErrTooManyBrowsers), errors.Is(err, ErrTooManyPages):
		return agent.FailCode(agent.CodeInvalidArgs, msg), nil
	case errors.Is(err, ErrRuntimeGone):
		// 浏览器窗口被用户关掉了：告诉模型下次调用会自动重启，别放弃这个任务。
		return agent.FailCode(agent.CodeToolError, msg+"（浏览器窗口已关闭，下次调用会自动重新启动）"), nil
	case errors.Is(err, ErrClosed):
		return agent.FailCode(agent.CodeInternal, msg), nil
	case errors.Is(err, context.DeadlineExceeded):
		return agent.FailCode(agent.CodeTimeout, msg), nil
	case errors.Is(err, context.Canceled):
		return agent.FailCode(agent.CodeCanceled, msg), nil
	default:
		return agent.FailCode(agent.CodeToolError, msg), nil
	}
}

// toolErrorResult 是 toolError 的单值版本，供需要在错误结果上再加工的工具使用
// （例如 browser_act 失败后补一张页面截图）。
func toolErrorResult(op string, err error) agent.ToolResult {
	res, _ := toolError(op, err)
	return res
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

// prettyJSON 用于回灌模型的文本；解析失败时退回原始字符串。
func prettyJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}

// Info 返回单个页面的信息（已同步驱动状态）。
func (m *Manager) Info(ctx context.Context, scope agent.RequestScope, ref string) (PageInfo, error) {
	h, err := m.AcquirePage(ctx, scope, ref)
	if err != nil {
		return PageInfo{}, err
	}
	defer h.Release()
	return m.pageInfo(ctx, h.ps, m.isActive(h)), nil
}

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var uploadSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "page_id":  {"type": "string", "description": "在哪个标签上传；省略时用当前活跃标签"},
    "selector": {"type": "string", "description": "<input type=file> 的选择器（CSS / XPath）；browser_observe 返回的 selector 也可直接用"},
    "paths":    {"type": "array", "items": {"type": "string"}, "description": "本地文件路径；相对路径按当前工作区解析，必须在工作区内"}
  },
  "required": ["selector", "paths"],
  "additionalProperties": false
}`)

// maxUploadBytes 与 Stagehand SDK 的单文件上限一致。
const maxUploadBytes = 50 << 20

// UploadTool 给 <input type=file> 挂本地文件（封面图、附件、批量导入）。
type UploadTool struct{ mgr *Manager }

var _ agent.Tool = (*UploadTool)(nil)

func NewUploadTool(mgr *Manager) *UploadTool { return &UploadTool{mgr: mgr} }

func (*UploadTool) Name() string { return "browser_upload" }

func (*UploadTool) Description() string {
	return "给页面上的 <input type=file> 挂本地文件（封面、附件、导入表格）。" +
		"selector 由 browser_observe 找，或直接写 input[type=file]；paths 是本地路径，必须在当前工作区内。" +
		"挂上文件后通常还需要一次 browser_act 点提交或保存。"
}

func (*UploadTool) Schema() json.RawMessage { return uploadSchema }

// Effect 与 browser_act 一致：浏览器本身是这个能力的沙箱，动作不额外弹确认。
func (*UploadTool) Effect() agent.Effect { return agent.EffectRead }

func (*UploadTool) Serial() bool { return true }

func (*UploadTool) ToolTimeout() time.Duration { return 120 * time.Second }

func (t *UploadTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		PageID   string   `json:"page_id"`
		Selector string   `json:"selector"`
		Paths    []string `json:"paths"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_upload: "+err.Error()), nil
	}
	selector := strings.TrimSpace(in.Selector)
	if selector == "" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_upload: selector is required"), nil
	}
	if len(in.Paths) == 0 {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_upload: paths is required"), nil
	}

	scope := scopeOf(ctx)
	files, err := resolveUploadPaths(in.Paths, scope.WorkspaceDir)
	if err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_upload: "+err.Error()), nil
	}

	h, err := t.mgr.AcquirePage(ctx, scope, strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_upload", err)
	}
	defer h.Release()

	if err := h.Page().SetFiles(ctx, selector, files, 30*time.Second); err != nil {
		return toolError("browser_upload", err)
	}
	return agent.ToolResult{
		Content: fmt.Sprintf("已给 %s 挂上 %d 个文件（page_id=%s）：\n%s",
			selector, len(files), h.ID, strings.Join(files, "\n")),
		Data: mustJSON(map[string]any{
			"pageId":   h.ID,
			"selector": selector,
			"files":    files,
		}),
	}, nil
}

// resolveUploadPaths 把入参收敛成绝对路径，并限制在工作区内。
//
// 浏览器插件能读宿主机任意文件，所以这里自己做一道门：给了工作区就只允许
// 工作区内的文件，避免模型被页面内容诱导去上传别人的文件。
func resolveUploadPaths(paths []string, workspaceDir string) ([]string, error) {
	root := strings.TrimSpace(workspaceDir)
	if root != "" {
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, fmt.Errorf("解析工作区失败: %w", err)
		}
		root = abs
	}

	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("解析路径 %q 失败: %w", raw, err)
		}
		if root != "" && !withinDir(root, abs) {
			return nil, fmt.Errorf("%s 不在当前工作区内", abs)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 失败: %w", abs, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s 是目录，需要文件路径", abs)
		}
		if info.Size() > maxUploadBytes {
			return nil, fmt.Errorf("%s 超过 50 MiB 上限", abs)
		}
		out = append(out, abs)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有可用的文件路径")
	}
	return out, nil
}

// withinDir 报告 path 是否在 dir 内（含 dir 本身）。
func withinDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".."
}

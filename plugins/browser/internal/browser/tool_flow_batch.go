package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var flowBatchSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "runs": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "properties": {
          "flow": {"type": "string"},
          "slot": {"type": "integer", "minimum": 1},
          "vars": {"type": "object", "additionalProperties": {"type": "string"}},
          "dry_run": {"type": "boolean"},
          "refresh": {"type": "boolean"},
          "keep_tab": {"type": "boolean"}
        },
        "required": ["flow"],
        "additionalProperties": false
      },
      "description": "要并发执行的 flow 列表；每个 run 可以指定不同的 slot 和 vars"
    },
    "concurrency": {"type": "integer", "minimum": 1, "description": "并发度，默认 min(runs, maxBrowsers)"}
  },
  "required": ["runs"],
  "additionalProperties": false
}`)

// FlowBatchTool 一次执行多组 flow（不同槽位 / 不同变量），免确认。
type FlowBatchTool struct{ mgr *Manager }

var _ agent.Tool = (*FlowBatchTool)(nil)

func NewFlowBatchTool(mgr *Manager) *FlowBatchTool { return &FlowBatchTool{mgr: mgr} }

func (*FlowBatchTool) Name() string { return "browser_flow_batch" }

func (*FlowBatchTool) Description() string {
	return "并发执行多组浏览器流程：每个 run 可以指定不同的 flow / slot / vars，适合同时在两三个浏览器里测不同任务。" +
		"结果按 runs 顺序返回每一步的 via/token；某个 run 失败不影响其他 run。不需要用户确认。"
}

func (*FlowBatchTool) Schema() json.RawMessage { return flowBatchSchema }

func (*FlowBatchTool) Effect() agent.Effect { return agent.EffectRead }

func (t *FlowBatchTool) ToolTimeout() time.Duration {
	return t.mgr.cfg.FlowTimeout.D() + time.Minute
}

type flowBatchItem struct {
	Flow    string           `json:"flow"`
	Slot    int              `json:"slot"`
	OK      bool             `json:"ok"`
	DryRun  bool             `json:"dryRun,omitempty"`
	Missing []string         `json:"missing,omitempty"`
	MS      int64            `json:"ms"`
	Tokens  int              `json:"tokens,omitempty"`
	Error   string           `json:"error,omitempty"`
	Steps   []FlowStepResult `json:"steps,omitempty"`
}

func (t *FlowBatchTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Runs        []FlowRunRequest `json:"runs"`
		Concurrency int              `json:"concurrency"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_batch: "+err.Error()), nil
	}
	if len(in.Runs) == 0 {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow_batch: runs is empty"), nil
	}
	for i := range in.Runs {
		if strings.TrimSpace(in.Runs[i].Flow) == "" {
			return agent.FailCode(agent.CodeInvalidArgs, fmt.Sprintf("browser_flow_batch: runs[%d].flow is required", i)), nil
		}
	}

	conc := in.Concurrency
	if conc <= 0 {
		conc = len(in.Runs)
		if max := t.mgr.cfg.MaxBrowsers; max > 0 && conc > max {
			conc = max
		}
	}
	if conc > 8 {
		conc = 8
	}

	items := make([]flowBatchItem, len(in.Runs))
	shots := make([][][]byte, len(in.Runs))
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range in.Runs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			started := time.Now()
			item := flowBatchItem{Flow: in.Runs[i].Flow, Slot: in.Runs[i].Slot}
			out, err := t.mgr.RunFlow(ctx, in.Runs[i])
			item.MS = time.Since(started).Milliseconds()
			switch {
			case err != nil:
				item.Error = err.Error()
			case out != nil:
				item.Flow = out.Flow
				item.Slot = out.Slot
				item.OK = out.OK
				item.DryRun = out.DryRun
				item.Missing = out.Missing
				shots[i] = out.Screenshots
				if out.Result != nil {
					item.Steps = out.Result.Steps
					item.Tokens = out.Result.Tokens
					item.Error = out.Result.Error
				}
			}
			items[i] = item
		}(i)
	}
	wg.Wait()

	okCount := 0
	for _, it := range items {
		if it.OK {
			okCount++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "flow batch：%d/%d 成功", okCount, len(items))
	attachments := make([]agent.ToolAttachment, 0)
	for i, it := range items {
		b.WriteString("\n- ")
		fmt.Fprintf(&b, "%d. %s（slot %d）", i+1, it.Flow, it.Slot)
		if it.OK {
			fmt.Fprintf(&b, " ✓ %dms", it.MS)
		} else {
			fmt.Fprintf(&b, " ✗ %s", firstNonEmpty(it.Error, "失败"))
		}
		if it.Tokens > 0 {
			fmt.Fprintf(&b, " %dtokens", it.Tokens)
		}
		for j, shot := range shots[i] {
			attachments = append(attachments, agent.ToolAttachment{
				Kind: "image", Name: fmt.Sprintf("batch-%d-%d.png", i+1, j),
				MIMEType: "image/png", Data: shot,
			})
		}
	}
	return agent.ToolResult{
		Content:     b.String(),
		Data:        mustJSON(map[string]any{"ok": okCount == len(items), "total": len(items), "okCount": okCount, "runs": items}),
		Attachments: attachments,
		IsError:     okCount != len(items),
		Code:        flowBatchErrorCode(items),
	}, nil
}

func flowBatchErrorCode(items []flowBatchItem) agent.Code {
	for _, it := range items {
		if !it.OK {
			return agent.CodeToolError
		}
	}
	return ""
}

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"goagent/agent"
)

var extractSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "instruction": {"type": "string", "description": "要从页面抽取什么，用自然语言描述"},
    "page_id":     {"type": "string", "description": "从哪个标签抽取；省略时用当前活跃标签"},
    "fields": {
      "type": "object",
      "description": "可选的字段形状：可以是 {字段名: 类型或说明}，也可以直接给完整 JSON Schema（支持嵌套对象、数组、required、enum）"
    }
  },
  "required": ["instruction"],
  "additionalProperties": false
}`)

// ExtractTool 从页面抽取结构化数据。
type ExtractTool struct{ mgr *Manager }

var _ agent.Tool = (*ExtractTool)(nil)

func NewExtractTool(mgr *Manager) *ExtractTool { return &ExtractTool{mgr: mgr} }

func (*ExtractTool) Name() string { return "browser_extract" }

func (*ExtractTool) Description() string {
	return "从当前页面抽取结构化数据，返回 JSON 对象。适合读取列表、详情、价格、表单值等。" +
		"instruction 说清要抽什么；fields 可给字段形状（字段名 → 类型）或完整 JSON Schema，" +
		"支持嵌套对象、数组、required、enum 等复杂结构，结果会按 schema 校验后返回。" +
		"这是只读操作，不会改变页面状态。"
}

func (*ExtractTool) Schema() json.RawMessage { return extractSchema }

func (*ExtractTool) Effect() agent.Effect { return agent.EffectRead }

func (*ExtractTool) ToolTimeout() time.Duration { return 150 * time.Second }

func (t *ExtractTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Instruction string          `json:"instruction"`
		PageID      string          `json:"page_id"`
		Fields      json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_extract: "+err.Error()), nil
	}
	instruction := strings.TrimSpace(in.Instruction)
	if instruction == "" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_extract: instruction is required"), nil
	}
	schema := buildExtractSchema(in.Fields)

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_extract", err)
	}
	defer h.Release()

	data, err := h.Page().Extract(ctx, instruction, schema)
	if err != nil {
		return toolError("browser_extract", err)
	}
	if len(data) == 0 {
		return agent.ToolResult{Content: "没有抽取到数据。", Data: json.RawMessage(`{}`)}, nil
	}
	return agent.ToolResult{
		Content: prettyJSON(data),
		Data:    data,
	}, nil
}

// buildExtractSchema 把 fields 提示统一成 JSON Schema。
// 已经是包含 type 的 JSON Schema 时原样使用；否则把 {字段: 说明} 展开成 object。
func buildExtractSchema(fields json.RawMessage) json.RawMessage {
	if len(fields) == 0 || !json.Valid(fields) || string(fields) == "null" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(fields, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	if _, ok := obj["type"].(string); ok {
		return fields
	}
	// $ref / $defs / allOf 等也是 JSON Schema 的明确标志，原样使用。
	for _, key := range []string{"$schema", "$ref", "$defs", "definitions", "properties", "allOf", "anyOf", "oneOf"} {
		if _, ok := obj[key]; ok {
			return fields
		}
	}
	props := make(map[string]any, len(obj))
	for name, hint := range obj {
		switch v := hint.(type) {
		case string:
			if looksLikeType(v) {
				props[name] = map[string]any{"type": v}
			} else {
				props[name] = map[string]any{"type": "string", "description": v}
			}
		case map[string]any:
			props[name] = v
		default:
			props[name] = map[string]any{"description": fmt.Sprint(v)}
		}
	}
	schema, err := json.Marshal(map[string]any{
		"type":       "object",
		"properties": props,
	})
	if err != nil {
		return nil
	}
	return schema
}

func looksLikeType(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "string", "number", "integer", "boolean", "array", "object":
		return true
	default:
		return false
	}
}

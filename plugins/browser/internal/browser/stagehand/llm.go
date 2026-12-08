package stagehand

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	sh "github.com/browserbase/stagehand/packages/sdk-go/v4"

	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

// wrapGenerate 把 Stagehand 的 LLM 请求翻译成 browser.GenerateRequest，
// 再把结果翻译回 Stagehand 的联合类型。SDK 类型只出现在这个文件里。
func wrapGenerate(gen browser.GenerateFunc) sh.LLMGenerateFunc {
	return func(ctx context.Context, params sh.LLMGenerateParams) (sh.LLMGenerateResult, error) {
		req, structured, err := fromParams(params)
		if err != nil {
			return sh.LLMGenerateResult{}, err
		}
		resp, err := gen(ctx, req)
		if err != nil {
			return sh.LLMGenerateResult{}, err
		}

		text := resp.Text
		if text == "" && len(resp.Structured) > 0 {
			text = string(resp.Structured)
		}
		content := sh.LLMMessageContent{sh.TextContentBlock(sh.LLMTextContent{Text: text})}
		usage := toLLMUsage(resp.Usage)

		if structured {
			raw := resp.Structured
			if len(raw) == 0 {
				raw = json.RawMessage(text)
			}
			if !json.Valid(raw) {
				return sh.LLMGenerateResult{}, errors.New("stagehand: model returned invalid structured JSON")
			}
			return sh.StructuredGenerateResult(sh.LLMStructuredGenerateResult{
				Role:              sh.LLMRoleAssistant,
				Content:           content,
				StructuredContent: raw,
				Usage:             usage,
			}), nil
		}

		return sh.MessageGenerateResult(sh.LLMMessageGenerateResult{
			Role:    sh.LLMRoleAssistant,
			Content: content,
			Usage:   usage,
		}), nil
	}
}

func fromParams(params sh.LLMGenerateParams) (browser.GenerateRequest, bool, error) {
	if p, ok := params.AsStructured(); ok {
		return browser.GenerateRequest{
			System:      deref(p.SystemPrompt),
			Messages:    convertMessages(p.Messages),
			Schema:      p.ResponseFormat.Schema,
			SchemaName:  p.ResponseFormat.Name,
			Temperature: p.Temperature,
		}, true, nil
	}
	if p, ok := params.AsMessage(); ok {
		req := browser.GenerateRequest{
			System:      deref(p.SystemPrompt),
			Messages:    convertMessages(p.Messages),
			Temperature: p.Temperature,
		}
		for _, t := range p.Tools {
			schema, err := json.Marshal(t.InputSchema)
			if err != nil {
				continue
			}
			desc := ""
			if t.Description != nil {
				desc = *t.Description
			}
			req.Tools = append(req.Tools, browser.GenerateTool{
				Name:        t.Name,
				Description: desc,
				Schema:      schema,
			})
		}
		if p.ToolChoice != nil && p.ToolChoice.Mode != nil {
			req.ToolChoice = string(*p.ToolChoice.Mode)
		}
		return req, false, nil
	}
	return browser.GenerateRequest{}, false, errors.New("stagehand: 无法识别的 LLM 请求类型")
}

func convertMessages(messages []sh.LLMMessage) []browser.GenerateMessage {
	out := make([]browser.GenerateMessage, 0, len(messages))
	for _, m := range messages {
		out = append(out, browser.GenerateMessage{
			Role:  string(m.Role),
			Parts: convertContent(m.Content),
		})
	}
	return out
}

func convertContent(content sh.LLMMessageContent) []browser.GeneratePart {
	parts := make([]browser.GeneratePart, 0, len(content))
	for _, block := range content {
		if t, ok := block.AsText(); ok {
			if t.Text != "" {
				parts = append(parts, browser.GeneratePart{Type: "text", Text: t.Text})
			}
			continue
		}
		if img, ok := block.AsImage(); ok {
			parts = append(parts, browser.GeneratePart{
				Type:       "image",
				MIMEType:   img.MIMEType,
				DataBase64: img.Data,
			})
			continue
		}
		if use, ok := block.AsToolUse(); ok {
			raw, _ := json.Marshal(map[string]any{"tool": use.Name, "input": use.Input})
			parts = append(parts, browser.GeneratePart{Type: "text", Text: string(raw)})
			continue
		}
		if result, ok := block.AsToolResult(); ok {
			var texts []string
			for _, c := range result.Content {
				if t, ok := c.AsText(); ok && t.Text != "" {
					texts = append(texts, t.Text)
				}
			}
			if len(texts) > 0 {
				parts = append(parts, browser.GeneratePart{
					Type: "text",
					Text: "[tool result] " + strings.Join(texts, "\n"),
				})
			}
		}
	}
	return parts
}

func toLLMUsage(u llm.Usage) *sh.LLMUsage {
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 {
		return nil
	}
	out := &sh.LLMUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
	}
	if u.CacheReadTokens > 0 {
		v := u.CacheReadTokens
		out.CachedInputTokens = &v
	}
	if u.ReasoningTokens > 0 {
		v := u.ReasoningTokens
		out.ReasoningTokens = &v
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

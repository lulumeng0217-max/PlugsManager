package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gitee.com/meng-cl/goagent/llm"
	"gitee.com/meng-cl/goagent/llm/provider"
)

// Model 是 Stagehand 推理使用的一个 LLM 出口。
// 组合根从 goagent 的模型目录里选一个条目填进来，browser 包不读配置文件。
type Model struct {
	Provider        provider.Provider
	Model           string
	ProviderType    string
	EnableReasoning bool
	ReasoningEffort string
}

// ModelResolver 在真正调用时再解析模型，这样组合根可以先建配置、后决定默认模型，
// 也方便运行期切换（例如换成一个更便宜的 Stagehand 专用模型）。
type ModelResolver func() (Model, error)

// GenerateOption 预留生成回调的调优开关。
type GenerateOption func(*generator)

// WithJSONRepairAttempts 设置结构化输出解析失败后的修复次数（默认 1 次）。
func WithJSONRepairAttempts(n int) GenerateOption {
	return func(g *generator) {
		if n >= 0 {
			g.repairAttempts = n
		}
	}
}

type generator struct {
	resolve        ModelResolver
	repairAttempts int
}

// NewGenerate 把一次中立的生成请求桥到 goagent 的 provider。
//
// 结构化输出（req.Schema 非空）走“提示词约束 + 解析 + 一次修复”：
// 不依赖 provider 是否支持 response_format，magpie / deepseek / openai 都能用。
func NewGenerate(resolve ModelResolver, opts ...GenerateOption) GenerateFunc {
	g := &generator{resolve: resolve, repairAttempts: 1}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g.generate
}

func (g *generator) generate(ctx context.Context, req GenerateRequest) (GenerateResponse, error) {
	if g == nil || g.resolve == nil {
		return GenerateResponse{}, errors.New("browser: no model resolver configured")
	}
	model, err := g.resolve()
	if err != nil {
		return GenerateResponse{}, err
	}
	if model.Provider == nil {
		return GenerateResponse{}, errors.New("browser: model provider is nil")
	}

	messages := buildMessages(req)
	attempts := 1 + g.repairAttempts
	var lastText string
	for attempt := 0; attempt < attempts; attempt++ {
		resp, err := callModel(ctx, model, messages, req)
		if err != nil {
			return GenerateResponse{}, err
		}
		if req.Schema == nil {
			return resp, nil
		}

		var schemaErr error
		switch {
		case len(resp.Structured) > 0 && json.Valid(resp.Structured):
			schemaErr = ValidateJSONSchema(req.Schema, resp.Structured)
		default:
			if raw, ok := extractJSONObject(resp.Text); ok {
				resp.Structured = raw
				schemaErr = ValidateJSONSchema(req.Schema, raw)
			} else {
				schemaErr = errors.New("回复里没有可解析的 JSON 对象")
			}
		}
		if schemaErr == nil {
			return resp, nil
		}

		lastText = resp.Text
		if attempt+1 < attempts {
			messages = append(messages,
				llm.Message{Role: llm.RoleAssistant, Content: resp.Text},
				llm.Message{
					Role: llm.RoleUser,
					Content: "上一条回复不符合要求：" + truncate(schemaErr.Error(), 800) +
						"\n只返回一个符合给定 JSON Schema 的 JSON 对象，不要代码块、不要解释。",
				},
			)
		}
	}
	return GenerateResponse{}, fmt.Errorf("browser: model did not return schema-valid JSON after %d attempt(s), last text: %s",
		attempts, truncate(lastText, 300))
}

func buildMessages(req GenerateRequest) []llm.Message {
	system := strings.TrimSpace(req.System)
	if len(req.Schema) > 0 {
		hint := "You must answer with a single JSON object that matches this JSON Schema exactly. " +
			"Do not wrap it in Markdown fences and do not add explanations.\n\nJSON Schema:\n" + string(req.Schema)
		if system == "" {
			system = hint
		} else {
			system = system + "\n\n" + hint
		}
	}

	out := make([]llm.Message, 0, len(req.Messages)+1)
	if system != "" {
		out = append(out, llm.Message{Role: llm.RoleSystem, Content: system})
	}
	for _, m := range req.Messages {
		role := llm.RoleUser
		if strings.EqualFold(m.Role, string(llm.RoleAssistant)) {
			role = llm.RoleAssistant
		}
		text := make([]string, 0, len(m.Parts))
		parts := make([]llm.ContentPart, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Type {
			case "image":
				if p.DataBase64 != "" {
					mime := p.MIMEType
					if mime == "" {
						mime = "image/png"
					}
					parts = append(parts, llm.ContentPart{
						Type: "image_url",
						ImageURL: &llm.ImageURL{
							URL: "data:" + mime + ";base64," + p.DataBase64,
						},
					})
				}
			default:
				if p.Text != "" {
					text = append(text, p.Text)
				}
			}
		}
		msg := llm.Message{Role: role, Content: strings.Join(text, "\n")}
		if len(parts) > 0 {
			// 图片放在文本后面；llm.Message 的 wire 形态由 ContentParts 决定。
			if msg.Content != "" {
				parts = append([]llm.ContentPart{{Type: "text", Text: msg.Content}}, parts...)
			}
			msg.Content = ""
			msg.ContentParts = parts
		}
		if msg.Content == "" && len(msg.ContentParts) == 0 {
			continue
		}
		out = append(out, msg)
	}
	if len(out) == 0 {
		out = append(out, llm.Message{Role: llm.RoleUser, Content: "Continue."})
	}
	return out
}

func callModel(ctx context.Context, model Model, messages []llm.Message, req GenerateRequest) (GenerateResponse, error) {
	llmReq := llm.Request{
		Model:      model.Model,
		Messages:   messages,
		Stream:     false,
		ToolChoice: req.ToolChoice,
	}
	for _, t := range req.Tools {
		llmReq.Tools = append(llmReq.Tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Schema,
			},
		})
	}

	frames, err := model.Provider.Chat(ctx, llmReq)
	if err != nil {
		return GenerateResponse{}, fmt.Errorf("browser: model call: %w", err)
	}
	collected, err := llm.Collect(ctx, frames)
	if err != nil {
		return GenerateResponse{}, fmt.Errorf("browser: model stream: %w", err)
	}

	var (
		text  strings.Builder
		usage llm.Usage
	)
	for _, f := range collected {
		switch f.Kind {
		case llm.FrameContentDelta:
			text.WriteString(f.Content)
		case llm.FrameUsage:
			if f.Usage != nil {
				usage.Add(*f.Usage)
			}
		case llm.FrameError:
			if f.Err != nil {
				return GenerateResponse{}, fmt.Errorf("browser: model error: %w", f.Err)
			}
		}
	}
	return GenerateResponse{Text: text.String(), Usage: usage}, nil
}

// extractJSONObject 从模型输出里抠出第一个合法 JSON 对象。
// 兼容 ```json 代码块和前后解释文字。
func extractJSONObject(text string) (json.RawMessage, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil, false
	}
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if idx := strings.LastIndex(s, "```"); idx >= 0 {
			s = s[:idx]
		}
		s = strings.TrimSpace(s)
	}
	if json.Valid([]byte(s)) && strings.HasPrefix(s, "{") {
		return json.RawMessage(s), true
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return nil, false
	}
	candidate := s[start : end+1]
	if !json.Valid([]byte(candidate)) {
		return nil, false
	}
	return json.RawMessage(candidate), true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

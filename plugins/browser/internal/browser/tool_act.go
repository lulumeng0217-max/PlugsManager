package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

var actSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "instruction": {"type": "string", "description": "要做的一件事，用自然语言描述（例如 点击登录按钮 / 在搜索框输入 Stagehand）；也用于向用户说明这次动作"},
    "page_id":     {"type": "string", "description": "在哪个标签执行；省略时用当前活跃标签"},
    "selector":    {"type": "string", "description": "可选：browser_observe 返回的 selector。给出后按 method/arguments 直接执行，不再让模型重新找元素；元素在 SVG 里时会自动退到其 HTML 包装元素"},
    "method":      {"type": "string", "description": "配合 selector 的动作，默认 click。支持 click / double_click / hover / fill / type / select / press / scroll_to / next_chunk / prev_chunk / drag；browser_observe 返回的 method 可原样传入"},
    "arguments":   {"type": "array", "items": {"type": "string"}, "description": "配合 selector 的参数：fill/type 传文本，select 传选项值，press 传键名（例如 Enter），scroll_to 传百分比（例如 50 或 50%），drag 传落点 selector 或两个数字（to_x, to_y）"},
    "variables":   {"type": "object", "additionalProperties": {"type": "string"}, "description": "可选的变量，例如 {\"email\":\"a@b.com\"}；instruction 里用 %name% 引用，敏感值不会进入提示词"},
    "cache":       {"type": "boolean", "description": "可选：false 跳过本地动作缓存（默认跟随 browser.json 的 actCache）"},
    "within":      {"type": "string", "description": "可选：只在这个容器内找元素（CSS 或 XPath，例如 #main 或 xpath=//table）。页面很大时能显著减少 token 与耗时"},
    "ignore":      {"type": "array", "items": {"type": "string"}, "description": "可选：排除这些子树（CSS 或 XPath，例如导航、cookie 弹窗、广告位）"},
    "timeout_ms":  {"type": "integer", "minimum": 5000, "maximum": 600000, "description": "本次动作的预算，默认 180000"}
  },
  "required": ["instruction"],
  "additionalProperties": false
}`)

// ActTool 执行单步动作；不弹确认，但保持串行（点击有先后依赖）。
type ActTool struct{ mgr *Manager }

var _ agent.Tool = (*ActTool)(nil)

func NewActTool(mgr *Manager) *ActTool { return &ActTool{mgr: mgr} }

func (*ActTool) Name() string { return "browser_act" }

func (*ActTool) Description() string {
	return "在浏览器里执行一个动作（点击、输入、滚动、拖拽、提交等），直接执行，不需要用户确认。" +
		"最稳的用法：先用 browser_observe 找到元素，再把返回的 selector 和 method 传给本工具，走确定性执行；" +
		"不给 selector 时按 instruction 让动作模型自己找元素，适合确实不知道元素在哪的场景。" +
		"同一 instruction + 页面 + 变量名的调用会走本地动作缓存：第二次起直接回放已学到的 selector，0 token；回放失败会自动重学。" +
		"含 fill/type 字面量（不是 %变量%）的调用默认不缓存，避免把密码写进缓存；敏感输入请用 variables。" +
		"页面很大时用 within 把范围收在一个容器里，用 ignore 排除导航/弹窗/广告，token 与耗时都会明显下降。" +
		"instruction 只描述一件事；多步操作拆成多次调用，便于定位失败。执行前建议先用 browser_extract / browser_screenshot 确认页面状态。"
}

func (*ActTool) Schema() json.RawMessage { return actSchema }

func (*ActTool) Effect() agent.Effect { return agent.EffectRead }

// Serial 让 browser_act 保持串行：免确认之后 EffectRead 会进入并行调度，
// 但点击/输入有先后依赖，并发会打乱顺序。
func (*ActTool) Serial() bool { return true }

func (t *ActTool) ToolTimeout() time.Duration { return t.mgr.cfg.ActTimeout.D() + 30*time.Second }

func (t *ActTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var in struct {
		Instruction string            `json:"instruction"`
		PageID      string            `json:"page_id"`
		Selector    string            `json:"selector"`
		Method      string            `json:"method"`
		Arguments   []string          `json:"arguments"`
		Variables   map[string]string `json:"variables"`
		Cache       *bool             `json:"cache"`
		Within      string            `json:"within"`
		Ignore      []string          `json:"ignore"`
		TimeoutMS   int64             `json:"timeout_ms"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_act: "+err.Error()), nil
	}
	instruction := strings.TrimSpace(in.Instruction)
	if instruction == "" {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_act: instruction is required"), nil
	}
	timeout := t.mgr.cfg.ActTimeout.D()
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
	}
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}

	h, err := t.mgr.AcquirePage(ctx, scopeOf(ctx), strings.TrimSpace(in.PageID))
	if err != nil {
		return toolError("browser_act", err)
	}
	defer h.Release()

	// 确定性路径：模型从 browser_observe 拿到了具体元素，就直接执行它。
	// 这条路径不经过 Stagehand 的动作模型，避免它把选择器重新“猜”错，
	// 也让“先 observe 再 act”真的像工具描述里说的那样可用。
	if selector := strings.TrimSpace(in.Selector); selector != "" {
		method, ok := canonicalActMethod(in.Method)
		if !ok {
			return agent.FailCode(agent.CodeInvalidArgs,
				"browser_act: method 只能是 click/double_click/hover/fill/type/select/press/scroll_to/next_chunk/prev_chunk/drag，收到 "+
					strings.TrimSpace(in.Method)), nil
		}
		action := ObserveAction{
			Selector:  NormalizeSelector(selector),
			Method:    method,
			Arguments: in.Arguments,
		}
		if err := h.Page().Exec(ctx, action); err != nil {
			return t.withFailureScreenshot(ctx, h, toolErrorResult("browser_act", err)), nil
		}
		content := fmt.Sprintf("已执行 %s（selector=%s，page_id=%s）", method, action.Selector, h.ID)
		// 确定性路径不再绕 Stagehand，但把它顺手记成「这句话 → 这个动作」。
		// 之前这里直接返回 DISABLED，等于推荐的 selector 路径永远教不会缓存；
		// 模型下次同一句话不传 selector 时仍要重新 observe / 让动作模型找元素。
		info := ActCacheInfo{Status: "DISABLED", MissReason: "selector"}
		if method != "drag" && t.mgr.actCache != nil && (in.Cache == nil || *in.Cache) {
			if pageURL, err := h.Page().URL(ctx); err == nil && strings.TrimSpace(pageURL) != "" {
				scope := Scope{Within: strings.TrimSpace(in.Within), Ignore: in.Ignore}
				if key, kerr := buildActCacheKey(instruction, pageURL, in.Variables, scope); kerr == nil {
					if ok, reason := cacheableActions([]ObserveAction{action}, in.Variables); ok {
						entry := &actCacheEntry{
							Instruction:  instruction,
							URL:          pageURL,
							VariableKeys: sortedKeys(in.Variables),
							Actions:      []ObserveAction{action},
							Learns:       1,
						}
						if prev, _ := t.mgr.actCache.Get(key); prev != nil {
							entry.Hits = prev.Hits
							entry.Learns = prev.Learns + 1
						}
						if err := t.mgr.actCache.Put(key, entry); err == nil {
							info = ActCacheInfo{Status: "MISS", MissReason: "selector_learned", Threshold: t.cacheThreshold()}
						}
					} else {
						info = ActCacheInfo{Status: "DISABLED", MissReason: reason, Threshold: t.cacheThreshold()}
					}
				}
			}
		}
		return agent.ToolResult{
			Content: content,
			Data: mustJSON(map[string]any{
				"pageId":   h.ID,
				"success":  true,
				"message":  content,
				"selector": action.Selector,
				"method":   method,
				"cache":    info,
			}),
		}, nil
	}

	page := h.Page()
	scope := Scope{Within: strings.TrimSpace(in.Within), Ignore: in.Ignore}
	pageURL, _ := page.URL(ctx)

	useCache := t.mgr.actCache != nil && (in.Cache == nil || *in.Cache)
	var (
		cacheKey  string
		cached    *actCacheEntry
		cacheMiss string
	)
	if useCache && strings.TrimSpace(pageURL) != "" {
		if key, kerr := buildActCacheKey(instruction, pageURL, in.Variables, scope); kerr == nil {
			cacheKey = key
			cached, cacheMiss = t.mgr.actCache.Get(key)
			if cached != nil && cacheMiss == "" {
				rendered, rerr := renderActionsVars(cached.Actions, in.Variables)
				if rerr == nil {
					if rerr := page.Replay(ctx, rendered); rerr == nil {
						cached.Hits++
						t.mgr.actCache.Touch(cacheKey, cached)
						info := t.cacheInfo("HIT", "", cached)
						content := fmt.Sprintf("已执行（cache HIT，0 tokens；page_id=%s）", h.ID)
						return agent.ToolResult{
							Content: content,
							Data: mustJSON(map[string]any{
								"pageId": h.ID, "success": true, "message": content,
								"actions": cached.Actions, "cache": info,
							}),
						}, nil
					}
					cacheMiss = "replay_failed"
					t.mgr.actCache.NoteFailure(cacheKey, cached)
				} else {
					cacheMiss = "missing_var"
				}
			}
		}
	}

	info := ActCacheInfo{Status: "DISABLED", MissReason: "cache_off"}
	if useCache {
		info = t.cacheInfo("MISS", cacheMiss, cached)
		if cacheKey == "" {
			info = ActCacheInfo{Status: "DISABLED", MissReason: "url_unavailable"}
		} else if info.MissReason == "" {
			info.MissReason = "not_found"
		}
	} else if in.Cache != nil && !*in.Cache {
		info.MissReason = "disabled_by_call"
	}

	outcome, err := page.Act(ctx, ActRequest{
		Instruction: instruction,
		Variables:   in.Variables,
		Timeout:     timeout,
		Scope:       scope,
	})
	if err != nil {
		return t.withFailureScreenshot(ctx, h, toolErrorResult("browser_act", err)), nil
	}
	content := strings.TrimSpace(outcome.Message)
	if content == "" {
		content = "动作已执行"
	}
	if !outcome.Success {
		return t.withFailureScreenshot(ctx, h, agent.ToolResult{
			Content: "动作未成功：" + content,
			IsError: true,
			Code:    agent.CodeToolError,
			Data: mustJSON(map[string]any{
				"pageId": h.ID, "success": false, "message": content,
				"actions": outcome.Actions, "usage": outcome.Usage, "cache": info,
			}),
		}), nil
	}

	// 写入缓存：含 fill/type 字面量的动作默认不落盘（可能是密码）。
	if useCache && cacheKey != "" && len(outcome.Actions) > 0 {
		if ok, reason := cacheableActions(outcome.Actions, in.Variables); ok {
			entry := &actCacheEntry{
				Instruction:  instruction,
				URL:          pageURL,
				VariableKeys: sortedKeys(in.Variables),
				Actions:      outcome.Actions,
				Tokens:       outcome.Usage.TotalTokens,
				Learns:       1,
			}
			if cached != nil {
				entry.Hits = cached.Hits
				entry.Learns = cached.Learns + 1
			}
			if err := t.mgr.actCache.Put(cacheKey, entry); err != nil {
				t.mgr.logger.Warn("写动作缓存失败", "page", h.ID, "err", err)
				info.MissReason = "write_failed"
			} else {
				info = t.cacheInfo("MISS", cacheMiss, entry)
				if info.MissReason == "" {
					info.MissReason = "not_found"
				}
			}
		} else {
			info = ActCacheInfo{Status: "DISABLED", MissReason: reason, Threshold: t.cacheThreshold()}
		}
	} else if useCache && cacheKey != "" && len(outcome.Actions) == 0 {
		info = ActCacheInfo{Status: "DISABLED", MissReason: "no_actions", Threshold: t.cacheThreshold()}
	}

	return agent.ToolResult{
		Content: fmt.Sprintf("%s（page_id=%s）", content, h.ID),
		Data: mustJSON(map[string]any{
			"pageId":      h.ID,
			"success":     true,
			"message":     content,
			"description": outcome.Description,
			"actions":     outcome.Actions,
			"usage":       outcome.Usage,
			"cache":       info,
		}),
	}, nil
}

func (t *ActTool) cacheThreshold() int {
	if t.mgr.actCache == nil {
		return 0
	}
	return t.mgr.actCache.minHits
}

func (t *ActTool) cacheInfo(status, reason string, entry *actCacheEntry) ActCacheInfo {
	info := ActCacheInfo{Status: status, MissReason: reason, Threshold: t.cacheThreshold()}
	if entry == nil {
		return info
	}
	info.HitCount = entry.Hits
	if reason == "threshold" {
		info.HitCount = entry.Hits + entry.Learns
	}
	if status == "HIT" {
		info.TokensSaved = entry.Tokens
	}
	if at := entry.verifiedAt(); !at.IsZero() {
		if age := time.Since(at); age > 0 {
			info.AgeMS = age.Milliseconds()
		}
	}
	return info
}

// canonicalActMethod 把模型和 observe 传来的 method 归一成内部写法。
//
// observe 返回 camelCase（doubleClick、scrollTo、selectOptionFromDropdown），
// flow 文件里写的是下划线形式，这里统一成一套再交给驱动，避免同一个动作
// 因为写法不同被判成“不支持的动作”。
func canonicalActMethod(method string) (string, bool) {
	switch strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(method))) {
	case "", "click":
		return "click", true
	case "doubleclick":
		return "double_click", true
	case "hover":
		return "hover", true
	case "fill":
		return "fill", true
	case "type":
		return "type", true
	case "select", "selectoption", "selectoptionfromdropdown":
		return "select", true
	case "press":
		return "press", true
	case "scrollto", "scroll":
		return "scroll_to", true
	case "nextchunk":
		return "next_chunk", true
	case "prevchunk":
		return "prev_chunk", true
	case "drag", "dragto", "draganddrop":
		return "drag", true
	default:
		return "", false
	}
}

// withFailureScreenshot 给失败的动作补一张视口截图，让模型能看到失败现场。
//
// 对齐 computer-use 的做法：一次动作一张图，失败时最有价值。
// 截图本身失败（ctx 超时 / 页面已关）时原样返回错误结果，不额外报错。
func (t *ActTool) withFailureScreenshot(ctx context.Context, h *PageHandle, res agent.ToolResult) agent.ToolResult {
	if !res.IsError || !t.mgr.cfg.FeedScreenshots() {
		return res
	}
	shot, err := h.Page().Screenshot(ctx, false)
	if err != nil || len(shot) == 0 {
		return res
	}
	res.Attachments = append(res.Attachments, agent.ToolAttachment{
		Kind:     "image",
		Name:     fmt.Sprintf("browser-act-failed-%s.png", time.Now().Format("20060102-150405")),
		MIMEType: "image/png",
		Data:     shot,
	})
	res = res.FeedToModel("image")
	res.Content = strings.TrimSpace(res.Content) + "\n（已附上失败时的页面截图）"
	return res
}

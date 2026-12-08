package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FlowStepResult 是一步的执行记录；via 说明这次是确定性回放还是推理兜底。
type FlowStepResult struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Via    string `json:"via"` // builtin | selector | act | cache | skipped
	MS     int64  `json:"ms"`
	Tokens int    `json:"tokens,omitempty"`
	Error  string `json:"error,omitempty"`
}

// FlowResult 是一次 flow 执行的结构化结果。
type FlowResult struct {
	OK         bool                       `json:"ok"`
	Steps      []FlowStepResult           `json:"steps"`
	Data       map[string]json.RawMessage `json:"data,omitempty"`
	FailedStep string                     `json:"failedStep,omitempty"`
	Error      string                     `json:"error,omitempty"`
	Tokens     int                        `json:"tokens"`
	// Checkpoint 是最近一次成功的 checkpoint 步骤下标，崩溃恢复从这里重跑。
	Checkpoint int `json:"-"`
	// Screenshots 是失败时抓的图，由工具层转成附件。
	Screenshots [][]byte `json:"-"`
	// Cause 保留原始错误，工具层用 errors.Is 判断是否 runtime 失联。
	Cause error `json:"-"`
}

type FlowRunOptions struct {
	Vars         map[string]string
	Lock         *flowLock
	ExtractCache *flowExtractCache
	// CheckURL 对每次 goto 做域名策略校验（工具层传 Manager.policyCheck）。
	CheckURL func(string) error
}

type flowRun struct {
	page     Page
	flow     *Flow
	res      *FlowResult
	lock     *flowLock
	cache    *flowExtractCache
	vars     map[string]string
	via      map[string]string
	tokens   map[string]int
	checkURL func(string) error
}

// RunFlow 执行 flow；startIndex 用于崩溃恢复（从最近的 checkpoint 重跑）。
// 传 nil res 会新建结果；恢复时把上一次的 res 传回来即可保留之前的步骤记录。
func RunFlow(ctx context.Context, page Page, f *Flow, startIndex int, res *FlowResult, opts FlowRunOptions) *FlowResult {
	if res == nil {
		res = &FlowResult{Data: map[string]json.RawMessage{}}
	}
	if res.Data == nil {
		res.Data = map[string]json.RawMessage{}
	}
	// 续跑/重试时清掉上一次的失败标记；Steps 与 Tokens 保留。
	res.FailedStep = ""
	res.Error = ""
	res.Cause = nil
	vars := make(map[string]string, len(f.Vars)+len(opts.Vars)+1)
	for k, v := range f.Vars {
		vars[k] = v
	}
	for k, v := range opts.Vars {
		vars[k] = v
	}
	if f.Start != "" {
		vars["start"] = f.Start
	}

	r := &flowRun{
		page: page, flow: f, res: res, lock: opts.Lock, cache: opts.ExtractCache, vars: vars,
		via: map[string]string{}, tokens: map[string]int{}, checkURL: opts.CheckURL,
	}

	// start 是隐式的第一个 checkpoint：恢复时如果 checkpoint 就在第一步，不必重复导航。
	if startIndex == 0 && strings.TrimSpace(f.Start) != "" {
		started := time.Now()
		if opts.CheckURL != nil {
			if err := opts.CheckURL(f.Start); err != nil {
				res.OK = false
				res.FailedStep = "start"
				res.Error = err.Error()
				res.Cause = err
				return res
			}
		}
		if err := page.Goto(ctx, f.Start); err != nil {
			res.OK = false
			res.FailedStep = "start"
			res.Error = "打开起始页失败: " + err.Error()
			res.Cause = err
			res.Steps = append(res.Steps, FlowStepResult{ID: "start", Via: "builtin", MS: time.Since(started).Milliseconds(), Error: res.Error})
			return res
		}
		res.Steps = append(res.Steps, FlowStepResult{ID: "start", OK: true, Via: "builtin", MS: time.Since(started).Milliseconds()})
	}

	if startIndex < 0 {
		startIndex = 0
	}
	ok := true
	for i := startIndex; i < len(f.Steps); i++ {
		st := f.Steps[i]
		started := time.Now()
		err := r.execStep(ctx, st, vars)
		sr := FlowStepResult{ID: st.ID, OK: err == nil, MS: time.Since(started).Milliseconds()}
		if v, ok := r.via[st.ID]; ok {
			sr.Via = v
		}
		if v, ok := r.tokens[st.ID]; ok {
			sr.Tokens = v
			res.Tokens += v
		}
		if err != nil {
			sr.Error = err.Error()
			res.Steps = append(res.Steps, sr)
			if strings.EqualFold(strings.TrimSpace(st.OnFail), "continue") {
				ok = false
				continue
			}
			res.OK = false
			res.FailedStep = st.ID
			res.Error = err.Error()
			res.Cause = err
			if r.screenshotOnFailure() {
				if shot, shotErr := page.Screenshot(ctx, false); shotErr == nil {
					res.Screenshots = append(res.Screenshots, shot)
				}
			}
			return res
		}
		res.Steps = append(res.Steps, sr)
		if st.Checkpoint {
			res.Checkpoint = i
		}
	}
	res.OK = ok
	return res
}

func (r *flowRun) execStep(ctx context.Context, st FlowStep, vars map[string]string) error {
	do := strings.ToLower(strings.TrimSpace(st.Do))
	switch do {
	case "goto":
		u, err := RenderVars(st.URL, vars)
		if err != nil {
			return err
		}
		if r.checkURL != nil {
			if err := r.checkURL(u); err != nil {
				return err
			}
		}
		r.via[st.ID] = "builtin"
		return r.page.Goto(ctx, u)
	case "click", "dblclick", "hover", "fill", "type", "select":
		return r.execAction(ctx, st, do, vars)
	case "press":
		key, err := RenderVars(firstNonEmpty(st.Key, st.Value), vars)
		if err != nil {
			return err
		}
		r.via[st.ID] = "builtin"
		return r.page.Press(ctx, st.Selector, key, stepTimeout(st, 20*time.Second))
	case "waitfor":
		r.via[st.ID] = "builtin"
		return r.page.WaitFor(ctx, st.Selector, st.State, stepTimeout(st, 30*time.Second))
	case "wait":
		r.via[st.ID] = "builtin"
		d := stepTimeout(st, time.Second)
		if d > 5*time.Minute {
			d = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	case "text":
		text, err := r.page.InnerText(ctx, st.Selector, stepTimeout(st, 20*time.Second))
		if err != nil {
			return err
		}
		r.via[st.ID] = "selector"
		if err := r.putData(st.ID, text); err != nil {
			return err
		}
		return r.checkExpect(ctx, st, vars)
	case "texts":
		texts, err := r.page.InnerTexts(ctx, st.Selector, stepTimeout(st, 30*time.Second))
		if err != nil {
			return err
		}
		r.via[st.ID] = "selector"
		if err := r.putData(st.ID, texts); err != nil {
			return err
		}
		return r.checkExpect(ctx, st, vars)
	case "attr":
		val, err := r.page.Attr(ctx, st.Selector, st.Name, stepTimeout(st, 20*time.Second))
		if err != nil {
			return err
		}
		r.via[st.ID] = "selector"
		if err := r.putData(st.ID, val); err != nil {
			return err
		}
		return r.checkExpect(ctx, st, vars)
	case "extract":
		return r.execExtract(ctx, st, vars)
	case "assert":
		r.via[st.ID] = "builtin"
		return r.execAssert(ctx, st, vars)
	case "screenshot":
		shot, err := r.page.Screenshot(ctx, true)
		if err != nil {
			return err
		}
		r.res.Screenshots = append(r.res.Screenshots, shot)
		r.via[st.ID] = "builtin"
		return nil
	case "foreach":
		return r.execForeach(ctx, st, vars)
	default:
		return fmt.Errorf("flow: step %q 不支持 do=%q", st.ID, st.Do)
	}
}

func (r *flowRun) execAction(ctx context.Context, st FlowStep, do string, vars map[string]string) error {
	timeout := stepTimeout(st, 20*time.Second)
	fp := r.currentFingerprint(ctx)

	args, err := r.actionArgs(st, vars)
	if err != nil {
		return err
	}

	// 1) lock 命中：确定性回放，0 推理。
	if actions, ok := r.lock.Apply(st, fp); ok {
		if err := r.page.Replay(ctx, actions); err == nil {
			r.via[st.ID] = "selector"
			return r.checkExpect(ctx, st, vars)
		}
		r.lock.NoteFailure(st)
	}

	// 2) 直接按 flow 里的 selector 执行（仍不推理）。
	// 没有 selector（录制出来的意图步骤）就直接进 fallback，省掉一次必然失败的点击。
	if sel := strings.TrimSpace(st.Selector); sel != "" {
		if err := r.direct(ctx, do, sel, args, timeout); err == nil {
			r.via[st.ID] = "selector"
			r.lock.Learn(st, fp, []ObserveAction{{
				Selector:    NormalizeSelector(sel),
				Method:      flowActionMethod(do),
				Arguments:   args,
				Description: st.ID,
			}}, "authored")
			return r.checkExpect(ctx, st, vars)
		} else if st.Fallback == nil {
			return err
		}
	} else if st.Fallback == nil {
		return fmt.Errorf("flow: step %q 既没有 selector 也没有 fallback.act", st.ID)
	}

	// 3) 兜底：让动作模型找一次元素，成功后把新动作写进 lock。
	instruction, err := RenderVars(st.Fallback.Act, vars)
	if err != nil {
		return err
	}
	out, actErr := r.page.Act(ctx, ActRequest{
		Instruction: instruction,
		Timeout:     timeout,
		Scope:       st.Scope(),
	})
	if actErr != nil {
		return actErr
	}
	if !out.Success {
		return fmt.Errorf("fallback act 未成功: %s", firstNonEmpty(out.Message, "未找到动作"))
	}
	r.via[st.ID] = "act"
	r.tokens[st.ID] = out.Usage.TotalTokens
	if len(out.Actions) > 0 {
		r.lock.Learn(st, fp, out.Actions, "fallback-act")
	}
	return r.checkExpect(ctx, st, vars)
}

func (r *flowRun) actionArgs(st FlowStep, vars map[string]string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(st.Do)) {
	case "fill", "type":
		v, err := RenderVars(st.Value, vars)
		if err != nil {
			return nil, err
		}
		return []string{v}, nil
	case "select":
		values := st.Values
		if len(values) == 0 {
			values = []string{st.Value}
		}
		out := make([]string, 0, len(values))
		for _, raw := range values {
			v, err := RenderVars(raw, vars)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	default:
		return nil, nil
	}
}

func (r *flowRun) direct(ctx context.Context, do, selector string, args []string, timeout time.Duration) error {
	switch do {
	case "click":
		return r.page.Click(ctx, selector, timeout)
	case "dblclick":
		return r.page.DblClick(ctx, selector, timeout)
	case "hover":
		return r.page.Hover(ctx, selector, timeout)
	case "fill":
		return r.page.Fill(ctx, selector, args[0], timeout)
	case "type":
		return r.page.Type(ctx, selector, args[0], timeout)
	case "select":
		return r.page.Select(ctx, selector, args, timeout)
	default:
		return fmt.Errorf("flow: 不支持的动作 %q", do)
	}
}

func (r *flowRun) execExtract(ctx context.Context, st FlowStep, vars map[string]string) error {
	instruction, err := RenderVars(st.Instruction, vars)
	if err != nil {
		return err
	}
	u, _ := r.page.URL(ctx)
	title, _ := r.page.Title(ctx)
	scopeKey := st.Within + "\x00" + strings.Join(st.Ignore, "\x00") + "\x00" + strconv.FormatBool(st.Visual)
	key := extractCacheKey(u, title, instruction, scopeKey, st.Schema)
	if v, ok := r.cache.Get(key); ok {
		r.via[st.ID] = "cache"
		return r.putRaw(st.ID, v)
	}
	raw, err := r.page.Extract(ctx, ExtractRequest{
		Instruction: instruction,
		Schema:      st.Schema,
		Visual:      st.Visual,
		Scope:       st.Scope(),
	})
	if err != nil {
		return err
	}
	r.via[st.ID] = "extract"
	r.cache.Set(key, raw)
	return r.putRaw(st.ID, raw)
}

func (r *flowRun) execAssert(ctx context.Context, st FlowStep, vars map[string]string) error {
	raw, ok := r.res.Data[st.From]
	if !ok {
		return fmt.Errorf("flow: assert %q 找不到来源 step %q 的结果", st.ID, st.From)
	}
	want, err := RenderVars(st.Value, vars)
	if err != nil {
		return err
	}
	op := strings.ToLower(strings.TrimSpace(st.Op))
	switch op {
	case "not_empty":
		if isEmptyJSON(raw) {
			return fmt.Errorf("断言失败: %s 结果为空", st.From)
		}
		return nil
	case "contains":
		if !jsonContains(raw, want) {
			return fmt.Errorf("断言失败: %s 不包含 %q", st.From, want)
		}
		return nil
	case "equals":
		if strings.TrimSpace(string(raw)) != strconv.Quote(want) && !jsonEquals(raw, want) {
			return fmt.Errorf("断言失败: %s != %q", st.From, want)
		}
		return nil
	case "len_gt", "len_eq":
		n, _ := strconv.Atoi(want)
		got := jsonLen(raw)
		if (op == "len_gt" && got <= n) || (op == "len_eq" && got != n) {
			return fmt.Errorf("断言失败: %s 长度 %d，期望 %s %d", st.From, got, op, n)
		}
		return nil
	default:
		return fmt.Errorf("flow: assert %q 不支持 op=%q", st.ID, st.Op)
	}
}

func (r *flowRun) execForeach(ctx context.Context, st FlowStep, vars map[string]string) error {
	raw, ok := r.res.Data[st.From]
	if !ok {
		return fmt.Errorf("flow: foreach %q 找不到来源 step %q 的结果", st.ID, st.From)
	}
	var items []any
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("flow: foreach %q 的结果不是数组: %w", st.ID, err)
	}
	r.via[st.ID] = "builtin"
	for idx, item := range items {
		loopVars := make(map[string]string, len(vars)+8)
		for k, v := range vars {
			loopVars[k] = v
		}
		loopVars[st.Foreach.As] = scalarString(item)
		if obj, ok := item.(map[string]any); ok {
			for k, v := range obj {
				loopVars[st.Foreach.As+"."+k] = scalarString(v)
			}
		}
		for _, inner := range st.Foreach.Steps {
			if err := r.execStep(ctx, inner, loopVars); err != nil {
				return fmt.Errorf("flow: foreach %q 第 %d 项在 step %q 失败: %w", st.ID, idx+1, inner.ID, err)
			}
		}
	}
	return nil
}

func (r *flowRun) checkExpect(ctx context.Context, st FlowStep, vars map[string]string) error {
	if st.Expect == nil {
		return nil
	}
	selector := st.Expect.Selector
	if selector == "" {
		selector = st.Selector
	}
	timeout := stepTimeout(st, 10*time.Second)
	// expect 是「最终会成立」：SPA 的路由、标题、列表都是异步长出来的，
	// 所以统一轮询一小段时间再判失败（最多 10s，避免长 timeout 把错误拖很久）。
	wait := timeout
	if wait > 30*time.Second {
		wait = 30 * time.Second
	}
	poll := func(check func() (bool, error)) error {
		deadline := time.Now().Add(wait)
		var lastErr error
		for {
			ok, err := check()
			if err == nil && ok {
				return nil
			}
			if err != nil {
				lastErr = err
			}
			if time.Now().After(deadline) {
				if lastErr != nil {
					return lastErr
				}
				return errExpectNotReady
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	if want := st.Expect.URLContains; want != "" {
		target, err := RenderVars(want, vars)
		if err != nil {
			return err
		}
		if err := poll(func() (bool, error) {
			u, _ := r.page.URL(ctx)
			return strings.Contains(u, target), nil
		}); err != nil {
			u, _ := r.page.URL(ctx)
			return fmt.Errorf("期望 URL 包含 %q，实际 %q", target, u)
		}
	}
	if st.Expect.Visible != nil {
		want := *st.Expect.Visible
		if err := poll(func() (bool, error) {
			vis, err := r.page.IsVisible(ctx, selector, timeout)
			return vis == want, err
		}); err != nil {
			if errors.Is(err, errExpectNotReady) {
				vis, _ := r.page.IsVisible(ctx, selector, timeout)
				return fmt.Errorf("期望 %s 可见=%v，实际 %v", selector, want, vis)
			}
			return err
		}
	}
	if st.Expect.Count != nil {
		want := *st.Expect.Count
		if err := poll(func() (bool, error) {
			got, err := r.page.Count(ctx, selector, timeout)
			return got == want, err
		}); err != nil {
			if errors.Is(err, errExpectNotReady) {
				got, _ := r.page.Count(ctx, selector, timeout)
				return fmt.Errorf("期望 %s 数量 %d，实际 %d", selector, want, got)
			}
			return err
		}
	}
	if want := st.Expect.TextContains; want != "" {
		target, err := RenderVars(want, vars)
		if err != nil {
			return err
		}
		if selector == "" {
			selector = "body"
		}
		if err := poll(func() (bool, error) {
			text, err := r.page.InnerText(ctx, selector, timeout)
			if err != nil {
				return false, err
			}
			return strings.Contains(text, target), nil
		}); err != nil {
			text, _ := r.page.InnerText(ctx, selector, timeout)
			return fmt.Errorf("期望 %s 文本包含 %q，实际 %q", selector, target, truncateRunes(text, 120))
		}
	}
	return nil
}

// errExpectNotReady 只用于 expect 轮询：到时间了但页面没报错，说明条件一直没成立。
var errExpectNotReady = errors.New("expect 未在超时内成立")

func (r *flowRun) currentFingerprint(ctx context.Context) flowFingerprint {
	u, _ := r.page.URL(ctx)
	title, _ := r.page.Title(ctx)
	return fingerprintFrom(u, title)
}

func (r *flowRun) screenshotOnFailure() bool {
	if r.flow.Options.ScreenshotOnFailure == nil {
		return true
	}
	return *r.flow.Options.ScreenshotOnFailure
}

func (r *flowRun) putData(id string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.res.Data[id] = raw
	return nil
}

func (r *flowRun) putRaw(id string, raw json.RawMessage) error {
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	r.res.Data[id] = raw
	return nil
}

func isEmptyJSON(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null" || s == `""` || s == "[]" || s == "{}"
}

func jsonLen(raw json.RawMessage) int {
	var arr []any
	if err := json.Unmarshal(raw, &arr); err == nil {
		return len(arr)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return len([]rune(s))
	}
	return 0
}

func jsonContains(raw json.RawMessage, want string) bool {
	var arr []any
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, item := range arr {
			if strings.Contains(scalarString(item), want) {
				return true
			}
		}
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.Contains(s, want)
	}
	return strings.Contains(string(raw), want)
}

func jsonEquals(raw json.RawMessage, want string) bool {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s == want
	}
	return strings.TrimSpace(string(raw)) == want
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(raw)
	}
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

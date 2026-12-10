package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitee.com/meng-cl/goagent/agent"
)

// ErrFlowInvalid 表示 flow 本身有问题（找不到 / 解析失败 / 校验不过），
// 工具层映射成 invalid_args，CLI 直接退出 1。
var ErrFlowInvalid = errors.New("browser: invalid flow")

var flowSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "flow":     {"type": "string", "description": "flow 名（先找工作区 flows/<name>.flow.json，再找全局 flows 目录）或绝对/相对路径"},
    "slot":     {"type": "integer", "minimum": 1, "description": "在哪个浏览器槽位执行；省略时用 flow 里的 slot，再省略用当前槽位"},
    "vars":     {"type": "object", "additionalProperties": {"type": "string"}, "description": "覆盖 flow 里 vars 的实参"},
    "dry_run":  {"type": "boolean", "description": "只校验 schema / 变量 / selector 是否存在，不点击不输入"},
    "refresh":  {"type": "boolean", "description": "true 时忽略 extract 缓存重新抽取（默认 24h 内命中缓存，省 token）"},
    "keep_tab": {"type": "boolean", "description": "true 时保留 flow 的标签页，默认跑完关闭"}
  },
  "required": ["flow"],
  "additionalProperties": false
}`)

// FlowRunRequest 是执行一份 flow 的入参；工具、批量、CLI 共用。
type FlowRunRequest struct {
	Flow    string            `json:"flow"`
	Slot    int               `json:"slot,omitempty"`
	Vars    map[string]string `json:"vars,omitempty"`
	DryRun  bool              `json:"dry_run,omitempty"`
	Refresh bool              `json:"refresh,omitempty"`
	KeepTab bool              `json:"keep_tab,omitempty"`
}

// FlowRunOutcome 是执行结果；Result 为 nil 表示 dry_run。
type FlowRunOutcome struct {
	Flow    string   `json:"flow"`
	Path    string   `json:"path"`
	Slot    int      `json:"slot"`
	OK      bool     `json:"ok"`
	DryRun  bool     `json:"dryRun,omitempty"`
	Missing []string `json:"missing,omitempty"`
	// IntentOnly 是 dry_run 时统计的「没有 selector、首次执行要靠 fallback.act」的步数。
	IntentOnly int `json:"intentOnly,omitempty"`
	// Unverified 是 dry_run 时因前面步骤会改页面、无法在此刻校验选择器的步数。
	Unverified  int         `json:"unverified,omitempty"`
	Result      *FlowResult `json:"result,omitempty"`
	Screenshots [][]byte    `json:"-"`
	// PDFs 是 screenshot(format=pdf) 导出的文件，工具层转成文件附件。
	PDFs    [][]byte `json:"-"`
	Content string   `json:"-"`
}

// FlowTool 执行固化后的浏览器流程：selector 优先、act 兜底，不弹确认。
type FlowTool struct{ mgr *Manager }

var _ agent.Tool = (*FlowTool)(nil)

func NewFlowTool(mgr *Manager) *FlowTool { return &FlowTool{mgr: mgr} }

func (*FlowTool) Name() string { return "browser_flow" }

func (*FlowTool) Description() string {
	return "执行一份固化后的浏览器流程（<name>.flow.json：先找工作区 flows/，再找全局 flows 目录；同名时工作区优先）。" +
		"规则：每步先按记录的选择器确定性执行（0 推理），命中不了才用 fallback.act 推理一次，并把新选择器写进同名 lock 文件。" +
		"返回每一步的 via（selector/act/cache）、耗时和 token；失败时带截图。" +
		"执行前可用 dry_run=true 校验变量和选择器；不需要用户确认。"
}

func (*FlowTool) Schema() json.RawMessage { return flowSchema }

func (*FlowTool) Effect() agent.Effect { return agent.EffectRead }

func (t *FlowTool) ToolTimeout() time.Duration {
	return t.mgr.cfg.FlowTimeout.D() + time.Minute
}

func (t *FlowTool) Run(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	var req FlowRunRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return agent.FailCode(agent.CodeInvalidArgs, "browser_flow: "+err.Error()), nil
	}
	out, err := t.mgr.RunFlow(ctx, req)
	if err != nil {
		if errors.Is(err, ErrFlowInvalid) {
			return agent.FailCode(agent.CodeInvalidArgs, "browser_flow: "+err.Error()), nil
		}
		return toolError("browser_flow", err)
	}

	attachments := make([]agent.ToolAttachment, 0, len(out.Screenshots)+len(out.PDFs))
	for i, shot := range out.Screenshots {
		attachments = append(attachments, agent.ToolAttachment{
			Kind: "image", Name: fmt.Sprintf("flow-%s-%d.png", out.Flow, i),
			MIMEType: "image/png", Data: shot,
		})
	}
	for i, doc := range out.PDFs {
		attachments = append(attachments, agent.ToolAttachment{
			Kind: "file", Name: fmt.Sprintf("flow-%s-%d.pdf", out.Flow, i),
			MIMEType: "application/pdf", Data: doc,
		})
	}
	data := map[string]any{
		"flow": out.Flow, "path": out.Path, "slot": out.Slot, "ok": out.OK,
	}
	if out.DryRun {
		data["dryRun"] = true
		data["missing"] = out.Missing
		data["unverified"] = out.Unverified
	} else {
		data["result"] = out.Result
	}
	return agent.ToolResult{
		Content:     out.Content,
		Data:        mustJSON(data),
		Attachments: attachments,
		IsError:     !out.OK && !out.DryRun && !out.Result.yielded(),
		Code:        flowErrorCode(out.Result),
	}, nil
}

// RunFlow 是 flow 执行的唯一入口（工具 / batch / CLI 共用）。
func (m *Manager) RunFlow(ctx context.Context, req FlowRunRequest) (*FlowRunOutcome, error) {
	if strings.TrimSpace(req.Flow) == "" {
		return nil, fmt.Errorf("%w: flow is required", ErrFlowInvalid)
	}
	path, err := m.resolveFlowPath(scopeOf(ctx).WorkspaceDir, req.Flow)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFlowInvalid, err)
	}
	raw, err := readFileNoBOM(path)
	if err != nil {
		return nil, fmt.Errorf("%w: 读取 flow: %v", ErrFlowInvalid, err)
	}
	var f Flow
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%w: 解析 flow: %v", ErrFlowInvalid, err)
	}
	vars := make(map[string]string, len(f.Vars)+len(req.Vars))
	for k, v := range f.Vars {
		vars[k] = v
	}
	for k, v := range req.Vars {
		vars[k] = v
	}
	if err := ValidateFlow(&f, vars); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFlowInvalid, err)
	}

	lockPath := LockPath(path)
	lock, err := LoadLock(lockPath)
	if err != nil {
		return nil, err
	}
	cachePath := filepath.Join(m.flowsDirPath(), ".extract-cache.json")
	cache := LoadExtractCache(cachePath)

	scope := scopeOf(ctx)
	slot := req.Slot
	if slot <= 0 {
		slot = f.Slot
	}
	label := fmt.Sprintf("flow:%s#%d", f.Name, time.Now().UnixNano()%1_000_000)
	first, err := m.NewPageIn(ctx, scope, "", label, slot)
	if err != nil {
		return nil, err
	}
	h := first
	slot = h.Slot
	defer func() {
		if h == nil {
			return
		}
		id := h.ID
		h.Release()
		h = nil
		if !req.KeepTab {
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = m.ClosePage(closeCtx, scope, id)
		}
	}()

	out := &FlowRunOutcome{Flow: f.Name, Path: path, Slot: slot}

	if req.DryRun {
		missing, unverified, err := dryRunFlow(ctx, h.Page(), &f, vars, m.policyCheck)
		if err != nil {
			return nil, err
		}
		out.DryRun = true
		out.Missing = missing
		out.Unverified = len(unverified)
		out.IntentOnly = countIntentOnly(f.Steps)
		out.OK = len(missing) == 0
		out.Content = dryRunContent(f.Name, len(f.Steps), missing, out.IntentOnly, out.Unverified, len(lock.Entries))
		return out, nil
	}

	opts := FlowRunOptions{
		Vars:            vars,
		Lock:            lock,
		ExtractCache:    cache,
		ExtractCacheTTL: m.cfg.FlowExtractCacheTTL.D(),
		Refresh:         req.Refresh,
		CheckURL:        m.policyCheck,
		ResolveFiles: func(paths []string) ([]string, error) {
			return resolveUploadPaths(paths, scope.WorkspaceDir)
		},
		SteerPending: agent.SteerPending,
	}
	started := time.Now()
	res := RunFlow(ctx, h.Page(), &f, 0, nil, opts)

	// 浏览器在流程中途被关掉：丢掉失败记录，从最近的 checkpoint 重新拉起并续跑。
	if errors.Is(res.Cause, ErrRuntimeGone) {
		h.Release()
		h = nil
		next, err := m.NewPageIn(ctx, scope, "", label, slot)
		if err != nil {
			return nil, err
		}
		h = next
		if n := len(res.Steps); n > 0 {
			res.Steps = res.Steps[:n-1]
		}
		res = RunFlow(ctx, h.Page(), &f, res.Checkpoint, res, opts)
	}

	if err := SaveLock(lockPath, lock); err != nil {
		m.logger.Warn("保存 flow lock 失败", "flow", f.Name, "err", err)
	}
	cache.prune(time.Now(), m.cfg.FlowExtractCacheTTL.D())
	saveExtractCache(cachePath, cache)

	rec := flowRunRecord{
		Time: time.Now().Format(time.RFC3339), Flow: f.Name, Hash: flowHash(&f),
		Slot: slot, OK: res.OK, MS: time.Since(started).Milliseconds(),
		Tokens: res.Tokens, FailedStep: res.FailedStep, Error: res.Error, Steps: res.Steps,
	}
	if err := appendFlowRun(m.flowsDirPath(), rec); err != nil {
		m.logger.Warn("写 flow run 记录失败", "flow", f.Name, "err", err)
	}

	out.OK = res.OK
	out.Result = res
	out.Screenshots = res.Screenshots
	out.PDFs = res.Files
	out.Content = flowResultContent(&f, slot, res)
	return out, nil
}

func dryRunContent(name string, steps int, missing []string, intentOnly, unverified, learned int) string {
	content := fmt.Sprintf("flow %s 校验通过：%d 步，%d 个 selector 未命中", name, steps, len(missing))
	if len(missing) > 0 {
		content += "\n- " + strings.Join(missing, "\n- ")
	}
	if intentOnly > 0 {
		content += fmt.Sprintf("\n%d 步没有 selector，首次执行会走 fallback.act 现学（lock 已有 %d 条记录）", intentOnly, learned)
	}
	if unverified > 0 {
		content += fmt.Sprintf("\n%d 步的选择器要等前面步骤真实执行后才能校验（dry-run 只验当前页面）", unverified)
	}
	return content
}

// countIntentOnly 数出「只写了 fallback.act、还没有选择器」的动作步（含 foreach 内层）。
func countIntentOnly(steps []FlowStep) int {
	n := 0
	for i := range steps {
		st := &steps[i]
		if st.Selector == "" && st.Fallback != nil && strings.TrimSpace(st.Fallback.Act) != "" {
			switch strings.ToLower(strings.TrimSpace(st.Do)) {
			case "click", "dblclick", "hover", "fill", "type", "select":
				n++
			}
		}
		if st.Foreach != nil {
			n += countIntentOnly(st.Foreach.Steps)
		}
	}
	return n
}
func flowResultContent(f *Flow, slot int, res *FlowResult) string {
	var b strings.Builder
	if res.OK {
		fmt.Fprintf(&b, "flow %s（slot %d）成功：%d 步，%d tokens", f.Name, slot, len(res.Steps), res.Tokens)
	} else if res.Yielded {
		fmt.Fprintf(&b, "yielded_to_new_instruction: flow %s（slot %d）收到新指令，在 step %s 之前停止："+
			"已执行 %d 步（下列步骤的页面操作已经发生），后续步骤未执行。按新指令决定下一步", f.Name, slot, res.YieldedBefore, len(res.Steps))
	} else {
		fmt.Fprintf(&b, "flow %s（slot %d）失败于 step %s：%s", f.Name, slot, res.FailedStep, res.Error)
	}
	for _, st := range res.Steps {
		b.WriteString("\n- ")
		b.WriteString(st.ID)
		b.WriteString(" [")
		b.WriteString(firstNonEmpty(st.Via, "builtin"))
		b.WriteString("] ")
		b.WriteString(fmt.Sprintf("%dms", st.MS))
		if st.Tokens > 0 {
			b.WriteString(fmt.Sprintf(" %dtokens", st.Tokens))
		}
		if st.Error != "" {
			b.WriteString(" ✗ ")
			b.WriteString(st.Error)
		}
	}
	return b.String()
}

// yielded 报告流程是否在协作检查点让路（不是失败）。
func (r *FlowResult) yielded() bool { return r != nil && r.Yielded }

func flowErrorCode(res *FlowResult) agent.Code {
	if res == nil || res.OK {
		return ""
	}
	if res.Yielded {
		return agent.Code("yielded_to_new_instruction")
	}
	if errors.Is(res.Cause, context.DeadlineExceeded) {
		return agent.CodeTimeout
	}
	if errors.Is(res.Cause, context.Canceled) {
		return agent.CodeCanceled
	}
	return agent.CodeToolError
}

func saveExtractCache(path string, cache *flowExtractCache) {
	if cache == nil {
		return
	}
	raw, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, raw)
}

// dryRunSelectorWait 是 dry-run 等 SPA 渲染单个 selector 的上限（单测里会调小）。
var dryRunSelectorWait = 8 * time.Second

// dryRunFlow 只做「不改变页面状态」的校验：导航到起始页和各 goto 步骤的地址，
// 检查「此时页面上应该存在」的选择器。
//
// 一旦遇到会改变页面的步骤（click/fill/... 或只有 fallback.act 的意图步骤），
// 后面的选择器就不再具备判断条件，记为 unverified 而不是 missing，
// 免得把「点进 Content Manage 之后才有的元素」误报成选择器写错了。
func dryRunFlow(ctx context.Context, page Page, f *Flow, vars map[string]string, checkURL func(string) error) (missing, unverified []string, err error) {
	navigate := func(raw string) error {
		u, err := RenderVars(raw, vars)
		if err != nil {
			return err
		}
		if checkURL != nil {
			if err := checkURL(u); err != nil {
				return err
			}
		}
		return page.Goto(ctx, u)
	}
	active := false
	if strings.TrimSpace(f.Start) != "" {
		if err := navigate(f.Start); err != nil {
			return nil, nil, err
		}
		active = true
	}
	missing = make([]string, 0)
	unverified = make([]string, 0)

	var walk func(steps []FlowStep) error
	walk = func(steps []FlowStep) error {
		for _, st := range steps {
			do := strings.ToLower(strings.TrimSpace(st.Do))
			if do == "goto" {
				switch strings.ToLower(strings.TrimSpace(st.Navigation)) {
				case "reload":
					// 刷新后仍是同一页，选择器还能继续校验。
				case "", "goto":
					if err := navigate(st.URL); err != nil {
						return fmt.Errorf("step %s: %w", st.ID, err)
					}
					active = true
					continue
				default:
					// back/forward 之后是哪个页面无法预测，后续选择器不再可验。
					active = false
					unverified = append(unverified, st.ID)
					continue
				}
			}
			if !active {
				unverified = append(unverified, st.ID)
				continue
			}
			selector := st.Selector
			if st.Expect != nil && st.Expect.Selector != "" {
				selector = st.Expect.Selector
			}
			if selector != "" {
				// SPA 渲染是异步的：给一个轮询窗口，避免把「还没渲染出来」误报成写错。
				deadline := time.Now().Add(dryRunSelectorWait)
				var (
					n   int
					err error
				)
				for {
					n, err = page.Count(ctx, selector, 5*time.Second)
					if err != nil || n > 0 || time.Now().After(deadline) {
						break
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(300 * time.Millisecond):
					}
				}
				if err != nil {
					return fmt.Errorf("step %s: %w", st.ID, err)
				}
				if n == 0 {
					missing = append(missing, st.ID+": "+selector)
				}
			}
			// 这一步执行完页面就可能变了（也可能要等 LLM 现找元素），后续选择器不再可验。
			switch do {
			case "click", "dblclick", "hover", "fill", "type", "select", "press", "drag", "upload":
				active = false
			default:
				if hasFallbackAct(&st) {
					active = false
				}
			}
			if st.Foreach != nil {
				if err := walk(st.Foreach.Steps); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(f.Steps); err != nil {
		return nil, nil, err
	}
	return missing, unverified, nil
}

func (m *Manager) flowsDirPath() string {
	if d := strings.TrimSpace(m.cfg.FlowsDir); d != "" {
		return d
	}
	return "flows"
}

// WorkspaceFlowsDirName 是工作区里放 flow / lock 的目录名。
//
// 用普通目录而不是 .goagent/flows：隐藏目录会被 grep / glob 默认跳过，
// 模型和人都要能直接搜到、编辑这些文件。
const WorkspaceFlowsDirName = "flows"

// WorkspaceFlowsDir 返回工作区的 flows 目录；workspaceDir 为空时返回空串。
func WorkspaceFlowsDir(workspaceDir string) string {
	if strings.TrimSpace(workspaceDir) == "" {
		return ""
	}
	return filepath.Join(workspaceDir, WorkspaceFlowsDirName)
}

// resolveFlowPath 依次尝试：绝对路径 → 工作区 flows/ → 全局 flowsDir → 相对路径。
func (m *Manager) resolveFlowPath(workspaceDir, name string) (string, error) {
	return ResolveFlowPathIn(workspaceDir, m.flowsDirPath(), name)
}

// ResolveFlowPath 只查全局 flowsDir（不带工作区），保留给旧调用方。
func ResolveFlowPath(flowsDir, name string) (string, error) {
	return ResolveFlowPathIn("", flowsDir, name)
}

// ResolveFlowPathIn 供 CLI / 工具复用的 flow 查找：
//
//	绝对路径
//	→ <workspace>/flows/<name>[.flow.json]（flow 跟项目走，可以直接编辑、进 git）
//	→ <flowsDir>/<name>[.flow.json]（全局目录：旧 flow 和跨项目通用的 flow）
//	→ <workspace>/<name>、当前目录下的相对路径
//
// 工作区优先：同名时工作区版本遮住全局版本。lock 由 LockPath 从命中的 flow 路径推导，
// 所以总是和 flow 放在一起。
func ResolveFlowPathIn(workspaceDir, flowsDir, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("缺少 flow 名称或路径")
	}
	if flowsDir == "" {
		flowsDir = "flows"
	}
	candidates := make([]string, 0, 8)
	if filepath.IsAbs(name) {
		candidates = append(candidates, name)
	} else {
		if wsFlows := WorkspaceFlowsDir(workspaceDir); wsFlows != "" {
			candidates = append(candidates,
				filepath.Join(wsFlows, name),
				filepath.Join(wsFlows, name+".flow.json"),
			)
		}
		candidates = append(candidates,
			filepath.Join(flowsDir, name),
			filepath.Join(flowsDir, name+".flow.json"),
		)
		if strings.TrimSpace(workspaceDir) != "" {
			candidates = append(candidates,
				filepath.Join(workspaceDir, name),
				filepath.Join(workspaceDir, name+".flow.json"),
			)
		}
		candidates = append(candidates, name, name+".flow.json")
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("找不到 flow %q（试过 %s）", name, strings.Join(candidates, ", "))
}

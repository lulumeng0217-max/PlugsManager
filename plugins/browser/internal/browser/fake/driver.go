// Package fake 提供 browser.Driver 的内存实现，用于单测和离线演示。
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"goagent/plugins/external/browser/internal/browser"
)

// Options 定制假页面的返回值。
type Options struct {
	Act        *browser.ActOutcome
	Observe    []browser.ObserveAction
	Extract    map[string]any
	Screenshot []byte
	// Selectors 是确定性层的选择器状态；缺失时按“不存在”处理。
	Selectors map[string]SelectorState
	// StrictSelectors 为 true 时，动作命中不存在的 selector 会返回错误，
	// 用来测试 flow 的 fallback 与 lock 学习。
	StrictSelectors bool
}

// SelectorState 描述一个假元素。
type SelectorState struct {
	Count   int
	Visible bool
	Text    string
	Texts   []string
	Attr    map[string]string
	Value   string
}

// Driver 是进程内的假驱动，不启动浏览器。
type Driver struct {
	mu       sync.Mutex
	opt      Options
	seq      atomic.Int64
	runtimes []*runtime
	executed []browser.ObserveAction
	launches []browser.LaunchConfig
	// lastScope 是最近一次 Act / Observe 收到的作用域，用来断言 within/ignore 传到了驱动。
	lastScope browser.Scope
}

var _ browser.Driver = (*Driver)(nil)

// New 创建假驱动。零值 Options 会返回一组固定结果。
func New(opts ...Options) *Driver {
	d := &Driver{}
	if len(opts) > 0 {
		d.opt = opts[0]
	}
	if d.opt.Act == nil {
		d.opt.Act = &browser.ActOutcome{Success: true, Message: "动作已执行（fake）"}
	}
	if d.opt.Observe == nil {
		d.opt.Observe = []browser.ObserveAction{{Selector: "#submit", Description: "提交按钮", Method: "click"}}
	}
	if d.opt.Extract == nil {
		d.opt.Extract = map[string]any{"title": "Example Domain", "ok": true}
	}
	if len(d.opt.Screenshot) == 0 {
		d.opt.Screenshot = []byte("fake-png")
	}
	return d
}

// Launch 创建一个新的假运行时，并预置一个空白标签。
func (d *Driver) Launch(_ context.Context, cfg browser.LaunchConfig) (browser.Runtime, error) {
	rt := &runtime{driver: d, pages: make(map[string]*page)}
	p := rt.newPage("about:blank")
	rt.order = append(rt.order, p.ID())
	rt.active = p.ID()
	d.mu.Lock()
	d.runtimes = append(d.runtimes, rt)
	d.launches = append(d.launches, cfg)
	d.mu.Unlock()
	return rt, nil
}

// LaunchConfigs 返回每次 Launch 收到的启动参数，用来断言槽位 profile 是否隔离。
func (d *Driver) LaunchConfigs() []browser.LaunchConfig {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]browser.LaunchConfig, len(d.launches))
	copy(out, d.launches)
	return out
}

// Kill 模拟用户手动关掉浏览器窗口：之后每个运行时方法都返回 browser.ErrRuntimeGone，
// 但驱动仍然可以再次 Launch。用来验证 Manager 的“失联后自动重启”。
func (d *Driver) Kill() {
	d.mu.Lock()
	runtimes := append([]*runtime(nil), d.runtimes...)
	d.mu.Unlock()
	for _, rt := range runtimes {
		rt.crash()
	}
}

// Launches 返回累计 Launch 次数，用来断言确实重新拉起过浏览器。
func (d *Driver) Launches() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.runtimes)
}

type runtime struct {
	driver *Driver
	mu     sync.Mutex
	pages  map[string]*page
	order  []string
	active string
	closed bool
	// crashed 表示模拟的浏览器窗口已经被用户关掉。
	crashed bool
}

// err 返回运行时当前应有的状态错误：先看是否被模拟关闭，再看是否被 Manager 正常关闭。
func (r *runtime) err() error {
	if r.crashed {
		return fmt.Errorf("%w: fake browser window closed", browser.ErrRuntimeGone)
	}
	if r.closed {
		return browser.ErrClosed
	}
	return nil
}

func (r *runtime) crash() {
	r.mu.Lock()
	r.crashed = true
	r.mu.Unlock()
}

func (r *runtime) newPage(rawURL string) *page {
	id := fmt.Sprintf("page-%d", r.driver.seq.Add(1))
	p := &page{driver: r.driver, id: id, url: rawURL}
	r.pages[id] = p
	return p
}

func (r *runtime) NewPage(_ context.Context, rawURL string) (browser.Page, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err(); err != nil {
		return nil, err
	}
	p := r.newPage(rawURL)
	r.order = append(r.order, p.id)
	r.active = p.id
	return p, nil
}

func (r *runtime) Pages(_ context.Context) ([]browser.Page, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err(); err != nil {
		return nil, err
	}
	out := make([]browser.Page, 0, len(r.order))
	for _, id := range r.order {
		if p, ok := r.pages[id]; ok && !p.closed {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r *runtime) ActivePage(_ context.Context) (browser.Page, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err(); err != nil {
		return nil, err
	}
	if p, ok := r.pages[r.active]; ok && !p.closed {
		return p, nil
	}
	return nil, nil
}

func (r *runtime) SetActivePage(_ context.Context, p browser.Page) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err(); err != nil {
		return err
	}
	if _, ok := r.pages[p.ID()]; !ok {
		return browser.ErrPageNotFound
	}
	r.active = p.ID()
	return nil
}

func (r *runtime) Close(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, p := range r.pages {
		p.closed = true
	}
	return nil
}

type page struct {
	driver *Driver
	mu     sync.Mutex
	id     string
	url    string
	title  string
	closed bool
}

func (p *page) ID() string { return p.id }

func (p *page) URL(context.Context) (string, error) { return p.url, nil }

func (p *page) Title(context.Context) (string, error) {
	if p.title != "" {
		return p.title, nil
	}
	return p.url, nil
}

func (p *page) Goto(_ context.Context, rawURL string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.url = rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		p.title = u.Hostname()
	}
	return nil
}

func (p *page) Act(_ context.Context, req browser.ActRequest) (browser.ActOutcome, error) {
	p.driver.mu.Lock()
	p.driver.lastScope = req.Scope
	p.driver.mu.Unlock()
	out := *p.driver.opt.Act
	if out.Message == "" {
		out.Message = req.Instruction
	}
	return out, nil
}

func (p *page) Observe(_ context.Context, req browser.ObserveRequest) ([]browser.ObserveAction, error) {
	p.driver.mu.Lock()
	p.driver.lastScope = req.Scope
	p.driver.mu.Unlock()
	return p.driver.opt.Observe, nil
}

// Exec 记录确定性动作，供测试断言 selector / method 是否原样传到驱动。
func (p *page) Exec(_ context.Context, a browser.ObserveAction) error {
	if p.driver.opt.StrictSelectors {
		if _, ok := p.driver.selectorState(a.Selector); !ok {
			return fmt.Errorf("selector not found: %s", a.Selector)
		}
	}
	p.driver.mu.Lock()
	p.driver.executed = append(p.driver.executed, a)
	p.driver.mu.Unlock()
	return nil
}

func (d *Driver) selectorState(selector string) (SelectorState, bool) {
	if d.opt.Selectors == nil {
		return SelectorState{}, false
	}
	st, ok := d.opt.Selectors[browser.NormalizeSelector(selector)]
	return st, ok
}

func (p *page) Replay(ctx context.Context, actions []browser.ObserveAction) error {
	for _, a := range actions {
		if err := p.Exec(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

func (p *page) Click(ctx context.Context, selector string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "click"})
}

func (p *page) DblClick(ctx context.Context, selector string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "double_click"})
}

func (p *page) Hover(ctx context.Context, selector string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "hover"})
}

func (p *page) Fill(ctx context.Context, selector, value string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "fill", Arguments: []string{value}})
}

func (p *page) Type(ctx context.Context, selector, text string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "type", Arguments: []string{text}})
}

func (p *page) Press(ctx context.Context, selector, _ string, _ time.Duration) error {
	if selector == "" {
		return nil
	}
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "click"})
}

func (p *page) Select(ctx context.Context, selector string, values []string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "select", Arguments: values})
}

func (p *page) WaitFor(_ context.Context, selector, _ string, _ time.Duration) error {
	if p.driver.opt.StrictSelectors {
		if _, ok := p.driver.selectorState(selector); !ok {
			return fmt.Errorf("selector not found: %s", selector)
		}
	}
	return nil
}

func (p *page) Count(_ context.Context, selector string, _ time.Duration) (int, error) {
	if st, ok := p.driver.selectorState(selector); ok {
		return st.Count, nil
	}
	return 0, nil
}

func (p *page) IsVisible(_ context.Context, selector string, _ time.Duration) (bool, error) {
	if st, ok := p.driver.selectorState(selector); ok {
		return st.Visible, nil
	}
	return false, nil
}

func (p *page) InnerText(_ context.Context, selector string, _ time.Duration) (string, error) {
	if st, ok := p.driver.selectorState(selector); ok {
		return st.Text, nil
	}
	return "", nil
}

func (p *page) InnerTexts(_ context.Context, selector string, _ time.Duration) ([]string, error) {
	st, ok := p.driver.selectorState(selector)
	if !ok {
		return nil, nil
	}
	if len(st.Texts) > 0 {
		out := make([]string, len(st.Texts))
		copy(out, st.Texts)
		return out, nil
	}
	if st.Text != "" && st.Count > 0 {
		out := make([]string, st.Count)
		for i := range out {
			out[i] = st.Text
		}
		return out, nil
	}
	return nil, nil
}

func (p *page) Attr(_ context.Context, selector, name string, _ time.Duration) (string, error) {
	if st, ok := p.driver.selectorState(selector); ok {
		return st.Attr[name], nil
	}
	return "", nil
}

func (p *page) LocatorValue(_ context.Context, selector string, _ time.Duration) (string, error) {
	if st, ok := p.driver.selectorState(selector); ok {
		return st.Value, nil
	}
	return "", nil
}

// Executed 返回 Exec 收到的动作副本。
func (d *Driver) Executed() []browser.ObserveAction {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]browser.ObserveAction, len(d.executed))
	copy(out, d.executed)
	return out
}

func (p *page) Extract(_ context.Context, req browser.ExtractRequest) (json.RawMessage, error) {
	p.driver.mu.Lock()
	p.driver.lastScope = req.Scope
	p.driver.mu.Unlock()
	return json.Marshal(p.driver.opt.Extract)
}

func (p *page) Screenshot(context.Context, bool) ([]byte, error) {
	return p.driver.opt.Screenshot, nil
}

func (p *page) PDF(context.Context, browser.PDFOptions) ([]byte, error) {
	return []byte("fake-pdf"), nil
}

func (p *page) Reload(context.Context) error    { return nil }
func (p *page) GoBack(context.Context) error    { return nil }
func (p *page) GoForward(context.Context) error { return nil }

func (p *page) WaitForLoad(context.Context, string, time.Duration) error { return nil }

func (p *page) WaitForFunction(context.Context, string, time.Duration) error { return nil }

// SetFiles 记录一次上传动作，参数就是文件路径。
func (p *page) SetFiles(ctx context.Context, selector string, paths []string, _ time.Duration) error {
	return p.Exec(ctx, browser.ObserveAction{Selector: selector, Method: "upload", Arguments: paths})
}

// LastScope 返回最近一次 Act / Observe / Extract 收到的作用域。
func (d *Driver) LastScope() browser.Scope {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastScope
}

func (r *runtime) Metrics(context.Context) (browser.Metrics, error) {
	return browser.Metrics{}, nil
}

func (p *page) Close(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

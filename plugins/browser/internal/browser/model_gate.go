package browser

import (
	"context"
	"encoding/json"
	"sync"
)

// 模型调用的归属。
//
// Stagehand 的模型回调（llm.generate）是它自己发起的反向 RPC：回调的 ctx 与参数里都没有
// 「这是哪次工具调用」的信息。为了让每次模型调用都记到发起它的会话（模型继承、用量），
// 这里做两件事：
//   - 每个浏览器（运行时）一个 modelGate：Act / Observe / Extract 期间独占它，并登记调用方；
//   - 启动浏览器时把 Generate 包一层，回调时从这个浏览器的 gate 取出调用方，放进 ctx。
//
// 一个浏览器同一时刻只有一个调用方在跑模型层动作，所以回调一定属于它。
// 代价：同一浏览器上的模型层动作串行（确定性动作、截图、导航不受影响；不同浏览器之间仍并行）。

type callerKey struct{}

// WithCaller 把调用方标识挂到 ctx。值对 browser 包是不透明的（插件放的是带 call_token 的 Host）。
func WithCaller(ctx context.Context, caller any) context.Context {
	if caller == nil {
		return ctx
	}
	return context.WithValue(ctx, callerKey{}, caller)
}

// CallerFrom 取出 WithCaller 放进去的调用方；没有时返回 nil。
func CallerFrom(ctx context.Context) any {
	if ctx == nil {
		return nil
	}
	return ctx.Value(callerKey{})
}

// modelGate 串行化一个浏览器上的模型层动作，并记录当前调用方。
type modelGate struct {
	run sync.Mutex // 模型层动作独占

	mu     sync.Mutex
	caller any
}

func (g *modelGate) enter(ctx context.Context) func() {
	g.run.Lock()
	g.mu.Lock()
	g.caller = CallerFrom(ctx)
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.caller = nil
		g.mu.Unlock()
		g.run.Unlock()
	}
}

func (g *modelGate) current() any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.caller
}

// generate 包装 Deps.Generate：回调 ctx 里补上这个浏览器当前的调用方。
func (g *modelGate) generate(gen GenerateFunc) GenerateFunc {
	if gen == nil {
		return nil
	}
	return func(ctx context.Context, req GenerateRequest) (GenerateResponse, error) {
		if CallerFrom(ctx) == nil {
			ctx = WithCaller(ctx, g.current())
		}
		return gen(ctx, req)
	}
}

// gatedPage 是 PageHandle.Page() 返回的页面：模型层方法先进 gate，其余方法原样转发。
type gatedPage struct {
	Page
	gate *modelGate
}

func (p gatedPage) Act(ctx context.Context, req ActRequest) (ActOutcome, error) {
	defer p.gate.enter(ctx)()
	return p.Page.Act(ctx, req)
}

func (p gatedPage) Observe(ctx context.Context, req ObserveRequest) ([]ObserveAction, error) {
	defer p.gate.enter(ctx)()
	return p.Page.Observe(ctx, req)
}

func (p gatedPage) Extract(ctx context.Context, req ExtractRequest) (json.RawMessage, error) {
	defer p.gate.enter(ctx)()
	return p.Page.Extract(ctx, req)
}

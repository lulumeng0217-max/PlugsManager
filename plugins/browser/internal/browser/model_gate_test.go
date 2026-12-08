package browser

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stagehandLikePage 模拟 Stagehand：Act 期间用一个与调用无关的 ctx 回调模型。
type stagehandLikePage struct {
	Page
	gen     GenerateFunc
	running atomic.Int32
	overlap atomic.Bool
}

func (p *stagehandLikePage) Act(context.Context, string, map[string]string, time.Duration) (ActOutcome, error) {
	if p.running.Add(1) > 1 {
		p.overlap.Store(true)
	}
	defer p.running.Add(-1)
	time.Sleep(2 * time.Millisecond) // 让并发调用有机会交错
	// 回调 ctx 来自 Stagehand 自己的 RPC，不带调用方。
	_, err := p.gen(context.Background(), GenerateRequest{})
	return ActOutcome{Success: true}, err
}

// 同一浏览器上并发的模型层动作：每次回调都拿到自己的调用方，且动作不重叠。
func TestModelGateAttributesCallbacksToCaller(t *testing.T) {
	gate := &modelGate{}
	var mu sync.Mutex
	seen := map[string][]any{}
	page := &stagehandLikePage{}
	page.gen = gate.generate(func(ctx context.Context, _ GenerateRequest) (GenerateResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		c := CallerFrom(ctx)
		seen[fmt.Sprint(c)] = append(seen[fmt.Sprint(c)], c)
		return GenerateResponse{}, nil
	})
	gated := gatedPage{Page: page, gate: gate}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		caller := fmt.Sprintf("session-%d", i%4)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := WithCaller(context.Background(), caller)
			if _, err := gated.Act(ctx, "x", nil, 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if page.overlap.Load() {
		t.Fatal("model-layer actions overlapped on one browser")
	}
	total := 0
	for key, callers := range seen {
		if key == "<nil>" {
			t.Fatalf("%d callback(s) lost their caller", len(callers))
		}
		total += len(callers)
	}
	if total != 20 || len(seen) != 4 {
		t.Fatalf("callbacks = %v", seen)
	}
	if gate.current() != nil {
		t.Fatal("caller must be cleared after the action")
	}
}

// 回调 ctx 里已有调用方（进程内直接调）时不覆盖。
func TestModelGateKeepsExplicitCaller(t *testing.T) {
	gate := &modelGate{}
	var got any
	gen := gate.generate(func(ctx context.Context, _ GenerateRequest) (GenerateResponse, error) {
		got = CallerFrom(ctx)
		return GenerateResponse{}, nil
	})
	release := gate.enter(WithCaller(context.Background(), "gate-caller"))
	_, _ = gen(WithCaller(context.Background(), "explicit"), GenerateRequest{})
	release()
	if got != "explicit" {
		t.Fatalf("caller = %v, want explicit", got)
	}
}

package browser_test

import (
	"testing"

	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// selector 路径原本直接返回 cache=DISABLED，等于推荐的确定性路径永远教不会缓存。
// 现在顺手把「这句话 → 这个动作」记下来：下次同一句话不给 selector 也能直接回放。
// 同时 instruction 的句尾标点/空白差异不应导致 miss。
func TestActCacheLearnsFromSelectorPath(t *testing.T) {
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#btn": {Count: 1, Visible: true}},
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已点击",
			Actions: []browser.ObserveAction{{Selector: "#btn", Method: "click"}},
			Usage:   llm.Usage{TotalTokens: 120},
		},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	act, _ := registry.Get("browser_act")

	first := runActPayload(t, act, ctx, `{"instruction":"点击提交。","selector":"#btn","method":"click"}`)
	if first.Cache.MissReason != "selector_learned" {
		t.Fatalf("selector 路径应写入缓存: %+v", first.Cache)
	}

	second := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if second.Cache.Status != "HIT" {
		t.Fatalf("第二次应命中缓存: %+v", second.Cache)
	}
	if driver.ActCalls() != 0 {
		t.Fatalf("命中后不应再调动作模型: ActCalls = %d", driver.ActCalls())
	}
	executed := driver.Executed()
	if len(executed) != 2 || executed[1].Selector != "#btn" || executed[1].Method != "click" {
		t.Fatalf("执行动作 = %+v", executed)
	}
}

// 字面量 fill/type 仍不能从 selector 路径写进缓存，避免密码落盘。
func TestSelectorPathStillSkipsLiteralInput(t *testing.T) {
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#q": {Count: 1, Visible: true}},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/login")
	act, _ := registry.Get("browser_act")

	p := runActPayload(t, act, ctx,
		`{"instruction":"在密码框输入 secret","selector":"#q","method":"fill","arguments":["secret"]}`)
	if p.Cache.Status != "DISABLED" || p.Cache.MissReason != "literal_input" {
		t.Fatalf("字面量输入不应写入缓存: %+v", p.Cache)
	}
}

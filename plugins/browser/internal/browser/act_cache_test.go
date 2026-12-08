package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

func newActCacheRegistry(t *testing.T, driver browser.Driver, cfg browser.Config) (*agent.Registry, context.Context, string) {
	t.Helper()
	if cfg.FlowsDir == "" {
		cfg.FlowsDir = t.TempDir()
	}
	cacheDir := cfg.ActCacheDir
	if cacheDir == "" {
		cacheDir = t.TempDir()
		cfg.ActCacheDir = cacheDir
	}
	cfg.Enabled = true
	mgr, err := browser.New(cfg, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatal(err)
	}
	return registry, agent.WithScope(context.Background(), testScope()), cacheDir
}

type actPayload struct {
	Cache browser.ActCacheInfo `json:"cache"`
}

func openExample(t *testing.T, registry *agent.Registry, ctx context.Context, rawURL string) {
	t.Helper()
	open, _ := registry.Get("browser_open")
	res, err := open.Run(ctx, json.RawMessage(`{"url":"`+rawURL+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("open: %v %+v", err, res)
	}
}

func runActPayload(t *testing.T, act agent.Tool, ctx context.Context, body string) actPayload {
	t.Helper()
	res, err := act.Run(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("browser_act: %v", err)
	}
	var p actPayload
	if len(res.Data) > 0 {
		if err := json.Unmarshal(res.Data, &p); err != nil {
			t.Fatalf("解析结果失败: %v (%s)", err, res.Data)
		}
	}
	return p
}

func TestActCacheHitAndReplay(t *testing.T) {
	driver := fake.New(fake.Options{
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

	first := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if first.Cache.Status != "MISS" || first.Cache.MissReason != "not_found" {
		t.Fatalf("first cache = %+v", first.Cache)
	}
	if driver.ActCalls() != 1 {
		t.Fatalf("first ActCalls = %d, want 1", driver.ActCalls())
	}

	second := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if second.Cache.Status != "HIT" || second.Cache.TokensSaved != 120 {
		t.Fatalf("second cache = %+v", second.Cache)
	}
	if driver.ActCalls() != 1 {
		t.Fatalf("缓存命中后不应再调模型: ActCalls = %d", driver.ActCalls())
	}
	executed := driver.Executed()
	if len(executed) != 1 || executed[0].Selector != "#btn" || executed[0].Method != "click" {
		t.Fatalf("回放动作 = %+v", executed)
	}
}

func TestActCacheSkipsLiteralFill(t *testing.T) {
	driver := fake.New(fake.Options{
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已输入",
			Actions: []browser.ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"secret"}}},
			Usage:   llm.Usage{TotalTokens: 50},
		},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/login")
	act, _ := registry.Get("browser_act")

	for i := 0; i < 2; i++ {
		p := runActPayload(t, act, ctx, `{"instruction":"在密码框输入 secret"}`)
		if p.Cache.Status != "DISABLED" || p.Cache.MissReason != "literal_input" {
			t.Fatalf("第 %d 次 cache = %+v", i+1, p.Cache)
		}
	}
	if driver.ActCalls() != 2 {
		t.Fatalf("字面量输入不应缓存，ActCalls = %d", driver.ActCalls())
	}
}

func TestActCacheVariableTemplateReplay(t *testing.T) {
	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#q": {Count: 1, Visible: true}},
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已输入",
			Actions: []browser.ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"%email%"}}},
			Usage:   llm.Usage{TotalTokens: 80},
		},
	})
	registry, ctx, cacheDir := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/login")
	act, _ := registry.Get("browser_act")

	first := runActPayload(t, act, ctx, `{"instruction":"在邮箱框输入 %email%","variables":{"email":"a@b.com"}}`)
	if first.Cache.Status != "MISS" {
		t.Fatalf("first cache = %+v", first.Cache)
	}
	second := runActPayload(t, act, ctx, `{"instruction":"在邮箱框输入 %email%","variables":{"email":"b@c.com"}}`)
	if second.Cache.Status != "HIT" || second.Cache.TokensSaved != 80 {
		t.Fatalf("second cache = %+v", second.Cache)
	}
	if driver.ActCalls() != 1 {
		t.Fatalf("变量模板应命中缓存，ActCalls = %d", driver.ActCalls())
	}
	executed := driver.Executed()
	if len(executed) != 1 || executed[0].Arguments[0] != "b@c.com" {
		t.Fatalf("回放应注入当前变量: %+v", executed)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("缓存文件 = %v, %v", entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "a@b.com") || strings.Contains(string(raw), "b@c.com") {
		t.Fatalf("缓存不应保存变量值: %s", raw)
	}
	if !strings.Contains(string(raw), "%email%") {
		t.Fatalf("缓存应保存模板: %s", raw)
	}
}

func TestActCacheReplayFailureRelearns(t *testing.T) {
	driver := fake.New(fake.Options{
		StrictSelectors: true, // 选择器不存在，回放会失败
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已点击",
			Actions: []browser.ObserveAction{{Selector: "#btn", Method: "click"}},
			Usage:   llm.Usage{TotalTokens: 60},
		},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	act, _ := registry.Get("browser_act")

	if p := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`); p.Cache.Status != "MISS" {
		t.Fatalf("first cache = %+v", p.Cache)
	}
	second := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if second.Cache.Status != "MISS" || second.Cache.MissReason != "replay_failed" {
		t.Fatalf("second cache = %+v", second.Cache)
	}
	if driver.ActCalls() != 2 {
		t.Fatalf("回放失败后应重新调模型，ActCalls = %d", driver.ActCalls())
	}
}

func TestActCacheThreshold(t *testing.T) {
	driver := fake.New(fake.Options{
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已点击",
			Actions: []browser.ObserveAction{{Selector: "#btn", Method: "click"}},
			Usage:   llm.Usage{TotalTokens: 30},
		},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{ActCacheMinHits: 2})
	openExample(t, registry, ctx, "https://example.com/")
	act, _ := registry.Get("browser_act")

	first := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if first.Cache.Status != "MISS" || first.Cache.MissReason != "not_found" {
		t.Fatalf("first cache = %+v", first.Cache)
	}
	second := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if second.Cache.Status != "MISS" || second.Cache.MissReason != "threshold" {
		t.Fatalf("second cache = %+v", second.Cache)
	}
	third := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if third.Cache.Status != "HIT" {
		t.Fatalf("third cache = %+v", third.Cache)
	}
	if driver.ActCalls() != 2 {
		t.Fatalf("threshold=2 时前两次应走模型，ActCalls = %d", driver.ActCalls())
	}
}

func TestActCacheDisabledByCall(t *testing.T) {
	driver := fake.New(fake.Options{
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已点击",
			Actions: []browser.ObserveAction{{Selector: "#btn", Method: "click"}},
			Usage:   llm.Usage{TotalTokens: 30},
		},
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	act, _ := registry.Get("browser_act")

	p := runActPayload(t, act, ctx, `{"instruction":"点击提交","cache":false}`)
	if p.Cache.Status != "DISABLED" || p.Cache.MissReason != "disabled_by_call" {
		t.Fatalf("per-call cache=false = %+v", p.Cache)
	}
	second := runActPayload(t, act, ctx, `{"instruction":"点击提交"}`)
	if second.Cache.Status != "MISS" || second.Cache.MissReason != "not_found" {
		t.Fatalf("第二次应重新学: %+v", second.Cache)
	}
}

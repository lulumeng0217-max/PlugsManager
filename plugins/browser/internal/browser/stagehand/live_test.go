//go:build stagehand_e2e

package stagehand_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	llmconfig "gitee.com/meng-cl/goagent/llm/config"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// 运行方式（会打开一个真实的本地 Chrome）：
//
//	go test -tags=stagehand_e2e ./agent/browser/stagehand -run TestLive -v
//
// 想顺带验证 act / extract：
//
//	$env:STAGEHAND_E2E_LLM_PATH="configs/llm.json"
//	$env:STAGEHAND_E2E_MODEL="magpie/auto/deepseek-v4.1-flash"
//
// 默认 headless=false，方便观察；STAGEHAND_HEADLESS=1 可切无头。
func TestLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	gen := browser.GenerateFunc(func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
		return browser.GenerateResponse{Text: "{}", Structured: json.RawMessage(`{}`)}, nil
	})
	if path := strings.TrimSpace(os.Getenv("STAGEHAND_E2E_LLM_PATH")); path != "" {
		gen = liveGenerate(t, path)
	}

	driver := stagehand.NewDriver(stagehand.Options{})
	rt, err := driver.Launch(ctx, browser.LaunchConfig{
		Headless:    os.Getenv("STAGEHAND_HEADLESS") == "1",
		UserDataDir: t.TempDir(),
		Generate:    gen,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer rt.Close(context.WithoutCancel(ctx))

	urls := []string{"https://example.com", "https://example.org", "https://example.net"}
	pages := make([]browser.Page, 0, len(urls))
	for _, u := range urls {
		p, err := rt.NewPage(ctx, u)
		if err != nil {
			t.Fatalf("NewPage(%s): %v", u, err)
		}
		if err := p.Goto(ctx, u); err != nil {
			t.Fatalf("Goto(%s): %v", u, err)
		}
		if p.ID() == "" {
			t.Fatal("empty page id")
		}
		if p.ID() != p.ID() {
			t.Fatalf("page id not stable: %q", p.ID())
		}
		title, err := p.Title(ctx)
		if err != nil {
			t.Fatalf("Title: %v", err)
		}
		if !strings.Contains(strings.ToLower(title), "example") {
			t.Fatalf("unexpected title for %s: %q", u, title)
		}
		pages = append(pages, p)
	}

	all, err := rt.Pages(ctx)
	if err != nil {
		t.Fatalf("Pages: %v", err)
	}
	if len(all) < len(urls) {
		t.Fatalf("pages = %d, want >= %d", len(all), len(urls))
	}

	shot, err := pages[0].Screenshot(ctx, false)
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.HasPrefix(shot, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("screenshot is not PNG: %x", shot[:min(8, len(shot))])
	}

	if strings.TrimSpace(os.Getenv("STAGEHAND_E2E_LLM_PATH")) == "" {
		t.Log("跳过 act/extract：未设置 STAGEHAND_E2E_LLM_PATH")
		return
	}

	page := pages[0]
	data, err := page.Extract(ctx, browser.ExtractRequest{
		Instruction: "Extract the page heading (the h1) and the first paragraph",
		Schema: json.RawMessage(`{
      "type":"object",
      "properties":{"heading":{"type":"string"},"paragraph":{"type":"string"}},
      "required":["heading"]
    }`),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	t.Logf("extract = %s", data)

	outcome, err := page.Act(ctx, browser.ActRequest{
		Instruction: "Click the 'More information...' link on the page",
		Timeout:     2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Act: %v", err)
	}
	if !outcome.Success {
		t.Fatalf("Act failed: %s", outcome.Message)
	}
}

// TestLiveManagerRelativeProfile 覆盖真实组合路径：Manager 收到相对的 ProfileRoot 时，
// 必须转成绝对路径再交给 Stagehand，否则 Chrome 不监听调试端口、启动超时。
func TestLiveManagerRelativeProfile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	gen := browser.GenerateFunc(func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
		return browser.GenerateResponse{Text: "{}", Structured: json.RawMessage(`{}`)}, nil
	})
	t.Chdir(t.TempDir())
	driver := stagehand.NewDriver(stagehand.Options{})
	mgr, err := browser.New(browser.Config{
		Enabled:     true,
		Headless:    os.Getenv("STAGEHAND_HEADLESS") == "1",
		ProfileRoot: "profiles",
	}, browser.Deps{Driver: driver, Generate: gen})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close()

	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	scope := agent.WithScope(ctx, agent.RequestScope{
		UserID: "user-live", SessionID: "session-live-relative", TaskID: "task-live", WorkspaceDir: "workspace",
	})
	open, _ := registry.Get("browser_open")
	res, runErr := open.Run(scope, json.RawMessage(`{"url":"https://example.com"}`))
	if runErr != nil || res.IsError {
		t.Fatalf("browser_open: %v %+v", runErr, res)
	}
}

func liveGenerate(t *testing.T, path string) browser.GenerateFunc {
	t.Helper()
	cfg, err := llmconfig.Load(path)
	if err != nil {
		t.Fatalf("load llm config: %v", err)
	}
	resolver, err := llmconfig.NewResolver(cfg, llmconfig.WithTimeout(2*time.Minute))
	if err != nil {
		t.Fatalf("new resolver: %v", err)
	}
	modelID := strings.TrimSpace(os.Getenv("STAGEHAND_E2E_MODEL"))
	if modelID == "" {
		modelID = "magpie/auto/deepseek-v4.1-flash"
	}
	target, err := resolver.Resolve(modelID)
	if err != nil {
		t.Fatalf("resolve %s: %v", modelID, err)
	}
	return browser.NewGenerate(func() (browser.Model, error) {
		return browser.Model{
			Provider:        target.Provider,
			Model:           target.Model,
			ProviderType:    target.ProviderType,
			EnableReasoning: target.EnableReasoning,
			ReasoningEffort: target.ReasoningEffort,
		}, nil
	})
}

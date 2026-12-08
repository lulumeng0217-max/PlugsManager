//go:build stagehand_e2e

package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	llmconfig "gitee.com/meng-cl/goagent/llm/config"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	stagehanddriver "github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// 全链路验证：Manager + 7 个工具 + Stagehand 真 Chrome。
//
//	$env:STAGEHAND_E2E_LLM_PATH="D:\...\configs\llm.json"
//	$env:STAGEHAND_E2E_MODEL="magpie/auto/deepseek-v4.1-flash"
//	go test -tags=stagehand_e2e ./agent/browser -run TestLiveToolStack -v -timeout 10m
func TestLiveToolStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	cfg := browser.Config{
		Enabled:     true,
		Headless:    os.Getenv("STAGEHAND_HEADLESS") == "1",
		IdleTimeout: browser.Duration(10 * time.Minute),
		MaxPages:    5,
	}
	mgr, err := browser.New(cfg, browser.Deps{
		Driver:   stagehanddriver.NewDriver(stagehanddriver.Options{}),
		Generate: liveToolGenerate(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close()

	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx = agent.WithScope(ctx, agent.RequestScope{
		UserID: "live-user", SessionID: "live-session", TaskID: "live-task",
	})

	open, _ := registry.Get("browser_open")
	res, err := open.Run(ctx, json.RawMessage(`{"url":"https://example.com"}`))
	if err != nil || res.IsError {
		t.Fatalf("open: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "example.com") {
		t.Fatalf("open content = %s", res.Content)
	}

	extract, _ := registry.Get("browser_extract")
	res, err = extract.Run(ctx, json.RawMessage(`{
      "instruction":"Extract the page heading and every link on the page",
      "fields":{
        "type":"object",
        "properties":{
          "heading":{"type":"string"},
          "links":{
            "type":"array",
            "minItems":1,
            "items":{
              "type":"object",
              "properties":{
                "text":{"type":"string"},
                "href":{"type":"string"}
              },
              "required":["text","href"],
              "additionalProperties":false
            }
          }
        },
        "required":["heading","links"],
        "additionalProperties":false
      }
    }`))
	if err != nil || res.IsError {
		t.Fatalf("extract: %v %+v", err, res)
	}
	var extracted struct {
		Heading string `json:"heading"`
		Links   []struct {
			Text string `json:"text"`
			Href string `json:"href"`
		} `json:"links"`
	}
	if err := json.Unmarshal([]byte(res.Content), &extracted); err != nil {
		t.Fatalf("extract content is not JSON: %v\n%s", err, res.Content)
	}
	if extracted.Heading == "" || len(extracted.Links) == 0 {
		t.Fatalf("complex extract returned %+v", extracted)
	}
	if !strings.Contains(extracted.Heading, "Example Domain") {
		t.Fatalf("heading = %q", extracted.Heading)
	}

	tabs, _ := registry.Get("browser_tabs")
	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"new","url":"https://example.org","label":"second"}`))
	if err != nil || res.IsError {
		t.Fatalf("tabs new: %v %+v", err, res)
	}

	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatalf("tabs list: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "second") {
		t.Fatalf("list missing label: %s", res.Content)
	}

	shot, _ := registry.Get("browser_screenshot")
	res, err = shot.Run(ctx, json.RawMessage(`{"page_id":"`+firstPageID(t, tabs, ctx)+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("screenshot: %v %+v", err, res)
	}
	if len(res.Attachments) != 1 || len(res.Attachments[0].Data) < 8 {
		t.Fatalf("screenshot attachment = %+v", res.Attachments)
	}

	closeTool, _ := registry.Get("browser_close")
	res, err = closeTool.Run(ctx, json.RawMessage(`{"all":true}`))
	if err != nil || res.IsError {
		t.Fatalf("close: %v %+v", err, res)
	}
}

func firstPageID(t *testing.T, tabs agent.Tool, ctx context.Context) string {
	t.Helper()
	res, err := tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatalf("list: %v %+v", err, res)
	}
	var payload struct {
		Pages []struct {
			ID string `json:"id"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil || len(payload.Pages) == 0 {
		t.Fatalf("list data = %s (%v)", res.Data, err)
	}
	return payload.Pages[0].ID
}

func liveToolGenerate(t *testing.T) browser.GenerateFunc {
	t.Helper()
	path := strings.TrimSpace(os.Getenv("STAGEHAND_E2E_LLM_PATH"))
	if path == "" {
		t.Skip("未设置 STAGEHAND_E2E_LLM_PATH，跳过真实模型的全链路测试")
	}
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

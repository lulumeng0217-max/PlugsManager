package browser_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/llm"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// fill 的 lock 必须存模板：换 --var 要输入新值，而不是第一次的 "China"。
func TestFlowFillReplaysWithCurrentVar(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "vars", `{
  "version": 1,
  "name": "vars",
  "start": "https://example.com/",
  "vars": {"keyword": "China"},
  "steps": [
    {"id": "fill", "do": "fill", "selector": "#q", "value": "%keyword%"}
  ]
}`)

	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#q": {Count: 1, Visible: true}},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	first := runFlow(t, ctx, tool, `{"flow":"vars","vars":{"keyword":"China"}}`)
	if !first.OK || !first.Result.OK {
		t.Fatalf("first run: %+v", first)
	}
	second := runFlow(t, ctx, tool, `{"flow":"vars","vars":{"keyword":"Japan"}}`)
	if !second.OK || !second.Result.OK {
		t.Fatalf("second run: %+v", second)
	}

	fills := fillArgs(driver.Executed())
	if len(fills) != 2 || fills[0] != "China" || fills[1] != "Japan" {
		t.Fatalf("fill 参数 = %v，第二次应使用当前变量 Japan", fills)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "vars.lock.json"))
	if err != nil {
		t.Fatalf("lock 未生成: %v", err)
	}
	lock := string(raw)
	if strings.Contains(lock, "China") || strings.Contains(lock, "Japan") {
		t.Fatalf("lock 不应保存渲染后的值: %s", lock)
	}
	if !strings.Contains(lock, "%keyword%") || !strings.Contains(lock, `"templateArgs": true`) {
		t.Fatalf("lock 应保存模板和 templateArgs 标记: %s", lock)
	}
}

// fallback.act 要把模板和 Variables 一起交给模型；模型即使返回实参，
// 写进 lock 的也必须是 flow 里的 %var%。
func TestFlowFallbackLearnsTemplateArgs(t *testing.T) {
	dir := t.TempDir()
	writeFlowFile(t, dir, "fb", `{
  "version": 1,
  "name": "fb",
  "start": "https://example.com/",
  "steps": [
    {"id": "fill", "do": "fill", "value": "%keyword%",
     "fallback": {"act": "在搜索框输入 %keyword%"}}
  ]
}`)

	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Act: &browser.ActOutcome{
			Success: true,
			Message: "已执行",
			Actions: []browser.ObserveAction{{
				Selector: "#q", Method: "fill", Arguments: []string{"literal-from-model"},
			}},
			Usage: llm.Usage{TotalTokens: 42},
		},
		Selectors: map[string]fake.SelectorState{"#q": {Count: 1, Visible: true}},
	})
	_, tool := newFlowManager(t, dir, driver)
	ctx := flowToolContext(t)

	first := runFlow(t, ctx, tool, `{"flow":"fb","vars":{"keyword":"China"}}`)
	if !first.OK || !first.Result.OK {
		t.Fatalf("first run: %+v", first)
	}
	if got := stepByID(t, first, "fill").Via; got != "act" {
		t.Fatalf("第一次应走 fallback act: %q", got)
	}

	actReq := driver.LastAct()
	if !strings.Contains(actReq.Instruction, "%keyword%") {
		t.Fatalf("fallback act 应收到模板而非渲染值: %q", actReq.Instruction)
	}
	if actReq.Variables["keyword"] != "China" {
		t.Fatalf("fallback act 应收到 Variables: %+v", actReq.Variables)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "fb.lock.json"))
	if err != nil {
		t.Fatalf("lock 未生成: %v", err)
	}
	if strings.Contains(string(raw), "literal-from-model") || strings.Contains(string(raw), "China") {
		t.Fatalf("lock 不应保存实参: %s", raw)
	}
	if !strings.Contains(string(raw), "%keyword%") {
		t.Fatalf("lock 应保存模板: %s", raw)
	}

	second := runFlow(t, ctx, tool, `{"flow":"fb","vars":{"keyword":"Japan"}}`)
	if !second.OK || !second.Result.OK {
		t.Fatalf("second run: %+v", second)
	}
	got := stepByID(t, second, "fill")
	if got.Via != "selector" || got.Tokens != 0 {
		t.Fatalf("第二次应命中 lock 回放: %+v", got)
	}
	fills := fillArgs(driver.Executed())
	if len(fills) != 1 || fills[0] != "Japan" {
		t.Fatalf("回放应使用当前变量 Japan: %v", fills)
	}
}

func fillArgs(actions []browser.ObserveAction) []string {
	out := make([]string, 0)
	for _, a := range actions {
		if strings.EqualFold(strings.TrimSpace(a.Method), "fill") && len(a.Arguments) > 0 {
			out = append(out, a.Arguments[0])
		}
	}
	return out
}

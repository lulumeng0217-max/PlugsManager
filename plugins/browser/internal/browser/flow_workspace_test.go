package browser_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

const workspaceFlowJSON = `{
  "version": 1,
  "name": "demo",
  "description": "%s",
  "start": "https://example.com/",
  "steps": [
    {"id": "click", "do": "click", "selector": "#btn", "fallback": {"act": "点击按钮"}}
  ]
}`

// 查找顺序：工作区 flows/ 优先，找不到再回落全局 flowsDir（旧 flow 不用迁移）。
func TestResolveFlowPathPrefersWorkspace(t *testing.T) {
	ws, global := t.TempDir(), t.TempDir()
	wsFlows := filepath.Join(ws, "flows")
	writeFlowFile(t, global, "demo", strings.Replace(workspaceFlowJSON, "%s", "global", 1))
	writeFlowFile(t, global, "only-global", strings.Replace(workspaceFlowJSON, "%s", "global", 1))
	if err := os.MkdirAll(wsFlows, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFlowFile(t, wsFlows, "demo", strings.Replace(workspaceFlowJSON, "%s", "workspace", 1))

	got, err := browser.ResolveFlowPathIn(ws, global, "demo")
	if err != nil || !strings.EqualFold(got, filepath.Join(wsFlows, "demo.flow.json")) {
		t.Fatalf("同名时应命中工作区: %q %v", got, err)
	}
	got, err = browser.ResolveFlowPathIn(ws, global, "only-global")
	if err != nil || !strings.EqualFold(got, filepath.Join(global, "only-global.flow.json")) {
		t.Fatalf("工作区没有时应回落全局: %q %v", got, err)
	}
	got, err = browser.ResolveFlowPathIn("", global, "demo")
	if err != nil || !strings.EqualFold(got, filepath.Join(global, "demo.flow.json")) {
		t.Fatalf("没有工作区时只查全局: %q %v", got, err)
	}
	if _, err := browser.ResolveFlowPathIn(ws, global, "missing"); err == nil {
		t.Fatal("找不到时应报错")
	}
}

// 回放工作区里的 flow 时，lock 写在 flow 旁边（工作区里），不写到全局目录。
func TestWorkspaceFlowWritesLockNextToFlow(t *testing.T) {
	ws, global := t.TempDir(), t.TempDir()
	wsFlows := filepath.Join(ws, "flows")
	if err := os.MkdirAll(wsFlows, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFlowFile(t, wsFlows, "demo", strings.Replace(workspaceFlowJSON, "%s", "workspace", 1))

	driver := fake.New(fake.Options{
		StrictSelectors: true,
		Selectors:       map[string]fake.SelectorState{"#btn": {Count: 1, Visible: true}},
	})
	_, tool := newFlowManager(t, global, driver)
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "u", SessionID: "s", TaskID: "t", WorkspaceDir: ws,
	})

	out := runFlow(t, ctx, tool, `{"flow":"demo"}`)
	if !out.OK || !out.Result.OK {
		t.Fatalf("run failed: %+v", out)
	}
	if _, err := os.Stat(filepath.Join(wsFlows, "demo.lock.json")); err != nil {
		t.Fatalf("lock 应写在工作区 flow 旁边: %v", err)
	}
	if _, err := os.Stat(filepath.Join(global, "demo.lock.json")); err == nil {
		t.Fatal("lock 不应写到全局目录")
	}
	// 运行记录仍落在全局目录：它是运行时文件，不进工作区。
	if _, err := os.Stat(filepath.Join(wsFlows, "runs")); err == nil {
		t.Fatal("runs/ 不应出现在工作区")
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --workspace：工作区 flows/ 里的 flow 排在前面并遮住全局同名 flow；validate 命中工作区版本。
func TestFlowCLIWorkspaceFlows(t *testing.T) {
	_, flowsDir := flowEnv(t, true)
	ws := t.TempDir()
	wsFlows := filepath.Join(ws, "flows")
	must(t, os.MkdirAll(wsFlows, 0o755))

	global := demoFlow()
	global.Description = "global copy"
	writeFlow(t, flowsDir, global)
	other := demoFlow()
	other.Name, other.Description = "other", "only global"
	writeFlow(t, flowsDir, other)
	local := demoFlow()
	local.Description = "workspace copy"
	writeFlow(t, wsFlows, local)

	code, out, errOut := runCLI("list", "--workspace", ws)
	if code != 0 {
		t.Fatalf("list: %d %q", code, errOut)
	}
	if !strings.Contains(out, "[workspace]") || !strings.Contains(out, "workspace copy") {
		t.Fatalf("应列出工作区 flow:\n%s", out)
	}
	if strings.Contains(out, "global copy") {
		t.Fatalf("被工作区同名遮住的全局 flow 不应再列出:\n%s", out)
	}
	if !strings.Contains(out, "only global") || !strings.Contains(out, "[global]") {
		t.Fatalf("全局独有的 flow 仍要列出:\n%s", out)
	}

	code, out, errOut = runCLI("validate", "demo", "--workspace", ws)
	if code != 0 || !strings.Contains(out, filepath.Join(wsFlows, "demo.flow.json")) {
		t.Fatalf("validate 应命中工作区版本: %d %q %q", code, out, errOut)
	}
}

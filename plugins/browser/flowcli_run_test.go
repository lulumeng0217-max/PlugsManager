package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// flowEnv 准备一个带 flows 目录和 browser.json 的工作目录,并通过 AIAGENT_BROWSER_CONFIG 指向它。
func flowEnv(t *testing.T, enabled bool) (dir, flowsDir string) {
	t.Helper()
	dir = t.TempDir()
	flowsDir = filepath.Join(dir, "flows")
	must(t, os.MkdirAll(flowsDir, 0o755))
	cfg, _ := json.Marshal(map[string]any{"enabled": enabled, "headless": true, "flowsDir": flowsDir})
	path := filepath.Join(dir, "browser.json")
	must(t, os.WriteFile(path, cfg, 0o644))
	t.Setenv("AIAGENT_BROWSER_CONFIG", path)
	t.Setenv("AIAGENT_BROWSER_ENABLED", "")
	return dir, flowsDir
}

func writeFlow(t *testing.T, flowsDir string, f browser.Flow) {
	t.Helper()
	raw, err := json.Marshal(f)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(flowsDir, f.Name+".flow.json"), raw, 0o644))
}

func runCLI(args ...string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = flowCLI{out: &o, errOut: &e, newDriver: func() browser.Driver { return fake.New() }}.run(args)
	return code, o.String(), e.String()
}

func demoFlow() browser.Flow {
	return browser.Flow{Version: 1, Name: "demo", Description: "a demo", Start: "https://example.com",
		Steps: []browser.FlowStep{{ID: "s1", Do: "click", Selector: "#submit"}}}
}

func TestFlowCLIListAndValidate(t *testing.T) {
	_, flowsDir := flowEnv(t, true)
	if code, out, _ := runCLI("list"); code != 0 || !strings.Contains(out, "没有 flow") {
		t.Fatalf("empty list: %d %q", code, out)
	}
	writeFlow(t, flowsDir, demoFlow())
	must(t, os.WriteFile(filepath.Join(flowsDir, "broken.flow.json"), []byte("{"), 0o644))
	code, out, _ := runCLI("list")
	if code != 0 || !strings.Contains(out, "demo") || !strings.Contains(out, " 1 步") || !strings.Contains(out, "broken") ||
		!strings.Contains(out, "解析失败") {
		t.Fatalf("list: %d\n%s", code, out)
	}
	if code, out, errOut := runCLI("validate", "demo"); code != 0 || !strings.HasPrefix(out, "OK demo") {
		t.Fatalf("validate: %d %q %q", code, out, errOut)
	}
	if code, _, errOut := runCLI("validate", "missing"); code != 1 || errOut == "" {
		t.Fatalf("validate missing: %d %q", code, errOut)
	}
	if code, _, errOut := runCLI("validate", "demo", "--var", "novalue"); code != 1 || !strings.Contains(errOut, "k=v") {
		t.Fatalf("bad var: %d %q", code, errOut)
	}
}

func TestFlowCLIRunWithFakeDriver(t *testing.T) {
	dir, flowsDir := flowEnv(t, true)
	writeFlow(t, flowsDir, demoFlow())
	code, out, errOut := runCLI("run", "demo", "--workspace", dir, "--json")
	if code != 0 {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	var res struct{ OK bool }
	if err := json.Unmarshal([]byte(out), &res); err != nil || !res.OK {
		t.Fatalf("json output %q: %v", out, err)
	}
	// 假驱动里没有 #submit:dry-run 报告 selector 未命中,退出码 1。
	if code, out, _ := runCLI("run", "demo", "--workspace", dir, "--dry-run"); code != 1 || !strings.Contains(out, "未命中") {
		t.Fatalf("dry-run: %d %q", code, out)
	}
}

func TestFlowCLIRunNeedsEnabledBrowser(t *testing.T) {
	_, flowsDir := flowEnv(t, false)
	writeFlow(t, flowsDir, demoFlow())
	if code, _, errOut := runCLI("run", "demo"); code != 1 || !strings.Contains(errOut, "未启用") {
		t.Fatalf("disabled: %d %q", code, errOut)
	}
}

func TestFlowCLIUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"record", "x"}, {"validate"}, {"run"}, {"run", "a", "b"}} {
		if code, _, errOut := runCLI(args...); code != 2 || !strings.Contains(errOut, "用法") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
}

func TestDecodeDataURL(t *testing.T) {
	mime, data, err := decodeDataURL("data:image/png;base64,AQID")
	if err != nil || mime != "image/png" || !bytes.Equal(data, []byte{1, 2, 3}) {
		t.Fatalf("%q %v %v", mime, data, err)
	}
	for _, bad := range []string{"https://x/y.png", "data:image/png,AQID", "data:image/png;base64", "data:image/png;base64,***"} {
		if _, _, err := decodeDataURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

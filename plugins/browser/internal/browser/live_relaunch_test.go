//go:build stagehand_e2e

package browser_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	stagehanddriver "github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// 回归验证：用户手动关掉 Chrome 窗口后，browser_open 必须能自己重新拉起浏览器。
//
//	go test -tags=stagehand_e2e ./agent/browser -run TestLiveRelaunchAfterBrowserClosed -v -timeout 10m
func TestLiveRelaunchAfterBrowserClosed(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("用 taskkill 模拟用户关窗口，只在 Windows 上跑")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	profile := t.TempDir()
	cfg := browser.Config{
		Enabled:             true,
		Headless:            true,
		UserDataDir:         profile,
		PreserveUserDataDir: true,
		IdleTimeout:         browser.Duration(10 * time.Minute),
		MaxPages:            5,
	}
	mgr, err := browser.New(cfg, browser.Deps{
		Driver: stagehanddriver.NewDriver(stagehanddriver.Options{}),
		// 只为满足 Launch 的依赖；这个用例不走模型。
		Generate: func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
			return browser.GenerateResponse{Text: "{}"}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close()

	registry := agent.NewRegistry()
	if err := mgr.Register(registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx = agent.WithScope(ctx, agent.RequestScope{UserID: "live-relaunch"})
	open, _ := registry.Get("browser_open")

	res, err := open.Run(ctx, json.RawMessage(`{"url":"https://example.com"}`))
	if err != nil || res.IsError {
		t.Fatalf("首次 open: %v %+v", err, res)
	}
	var first struct {
		Page struct {
			ID string `json:"id"`
		} `json:"page"`
	}
	_ = json.Unmarshal(res.Data, &first)
	t.Logf("首次打开: %s", res.Content)

	// 模拟用户直接关掉浏览器窗口。
	if out, err := runPowerShell(killChromeScript(profile)); err != nil {
		t.Fatalf("关闭 Chrome: %v\n%s", err, out)
	}
	time.Sleep(2 * time.Second) // 等 SDK 读到 WebSocket EOF

	res, err = open.Run(ctx, json.RawMessage(fmt.Sprintf(
		`{"url":"https://example.com/?after=close","page_id":%q}`, first.Page.ID)))
	if err != nil || res.IsError {
		t.Fatalf("关窗口后 open 失败（这就是 bug 本身）: %v %+v", err, res)
	}
	if strings.Contains(res.Content, "CDP") {
		t.Fatalf("仍在报 CDP 断连: %s", res.Content)
	}
	t.Logf("关窗口后重新打开: %s", res.Content)

	tabs, _ := registry.Get("browser_tabs")
	res, err = tabs.Run(ctx, json.RawMessage(`{"operation":"list"}`))
	if err != nil || res.IsError {
		t.Fatalf("关窗口后 list: %v %+v", err, res)
	}
	t.Logf("list: %s", res.Content)
}

func runPowerShell(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	return string(out), err
}

func killChromeScript(profile string) string {
	// 只杀命令行里带着我们隔离 profile 的 chrome，不碰用户日常 Chrome。
	escaped := strings.ReplaceAll(profile, "'", "''")
	return fmt.Sprintf(
		`Get-CimInstance Win32_Process -Filter "Name='chrome.exe'" | Where-Object { $_.CommandLine -like '*%s*' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }`,
		escaped)
}

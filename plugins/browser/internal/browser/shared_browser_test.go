package browser_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// 同一工作区的两个会话（主会话 + 子 Agent）共用一个 Chrome：只启动一次（同一个 profile
// 不能起两个进程），登录态共享；标签页按会话隔离，彼此看不到、按 page_id 也拿不到。
func TestSessionsInSameWorkspaceShareBrowser(t *testing.T) {
	driver := fake.New()
	ws := t.TempDir()
	mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: driver})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	reg := agent.NewRegistry()
	if err := mgr.Register(reg); err != nil {
		t.Fatal(err)
	}
	scope := func(session string) context.Context {
		return agent.WithScope(context.Background(), agent.RequestScope{
			UserID: "u", SessionID: session, TaskID: "t-" + session, WorkspaceDir: ws,
		})
	}
	run := func(ctx context.Context, tool, args string) agent.ToolResult {
		t.Helper()
		tl, _ := reg.Get(tool)
		res, err := tl.Run(ctx, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return res
	}
	main, child := scope("session-main"), scope("session-child")

	opened := run(main, "browser_open", `{"url":"https://cms.example/login"}`)
	if opened.IsError {
		t.Fatalf("main open = %+v", opened)
	}
	var page struct {
		Page struct{ ID string } `json:"page"`
	}
	_ = json.Unmarshal(opened.Data, &page)
	if res := run(child, "browser_open", `{"url":"https://cms.example/page"}`); res.IsError {
		t.Fatalf("child open = %+v", res)
	}
	if n := len(driver.LaunchConfigs()); n != 1 {
		t.Fatalf("launches = %d, want 1 shared Chrome for the workspace", n)
	}

	mainTabs := run(main, "browser_tabs", `{"operation":"list"}`)
	childTabs := run(child, "browser_tabs", `{"operation":"list"}`)
	if !strings.Contains(string(mainTabs.Data), "/login") || strings.Contains(string(mainTabs.Data), "/page") {
		t.Fatalf("main sees: %s", mainTabs.Data)
	}
	if !strings.Contains(string(childTabs.Data), "/page") || strings.Contains(string(childTabs.Data), "/login") {
		t.Fatalf("child sees: %s", childTabs.Data)
	}
	// 拿别的会话的 page_id 也不行。
	if res := run(child, "browser_screenshot", `{"page_id":"`+page.Page.ID+`"}`); !res.IsError {
		t.Fatalf("child used main's page: %+v", res)
	}

	// 子 Agent 关闭自己的浏览器：主会话的标签还在，浏览器不重启。
	if res := run(child, "browser_close", `{"all":true}`); res.IsError {
		t.Fatalf("child close = %+v", res)
	}
	if res := run(main, "browser_screenshot", `{"page_id":"`+page.Page.ID+`"}`); res.IsError {
		t.Fatalf("main page gone after child closed: %+v", res)
	}
	if n := len(driver.LaunchConfigs()); n != 1 {
		t.Fatalf("launches = %d after child close, want 1", n)
	}
}

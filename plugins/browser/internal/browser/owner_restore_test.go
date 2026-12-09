package browser_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/agent"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// dockShell 模拟桌面壳：标签（底层假运行时）和归属记录都活在壳里，插件重启不影响它们。
type dockShell struct {
	mu     sync.Mutex
	rt     browser.Runtime
	owners map[string][2]string
}

func (s *dockShell) Launch(ctx context.Context, cfg browser.LaunchConfig) (browser.Runtime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rt == nil {
		rt, err := fake.New().Launch(ctx, cfg)
		if err != nil {
			return nil, err
		}
		s.rt = rt
	}
	return &dockRuntime{Runtime: s.rt, shell: s}, nil
}

func (s *dockShell) owner(id string) [2]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owners[id]
}

// dockRuntime 是接管模式的运行时：Close 只断开连接，不关标签。
type dockRuntime struct {
	browser.Runtime
	shell *dockShell
}

func (r *dockRuntime) Close(context.Context) error { return nil }

func (r *dockRuntime) PageOwner(id string) (string, string, bool) {
	o := r.shell.owner(id)
	return o[0], o[1], o[0] != ""
}

func (r *dockRuntime) SetPageOwner(_ context.Context, id, session, label string) error {
	r.shell.mu.Lock()
	defer r.shell.mu.Unlock()
	if r.shell.owners == nil {
		r.shell.owners = make(map[string][2]string)
	}
	r.shell.owners[id] = [2]string{session, label}
	return nil
}

var _ browser.TabOwners = (*dockRuntime)(nil)

// 插件重启（新 Manager）后，会话按壳里记的归属找回自己的标签；别的会话仍然看不到它。
func TestTabOwnershipSurvivesPluginRestart(t *testing.T) {
	shell := &dockShell{}
	ws := t.TempDir()
	scope := func(session string) context.Context {
		return agent.WithScope(context.Background(), agent.RequestScope{
			UserID: "u", SessionID: session, TaskID: "t-" + session, WorkspaceDir: ws,
		})
	}
	start := func() (*browser.Manager, *agent.Registry) {
		mgr, err := browser.New(browser.Config{Enabled: true, FlowsDir: t.TempDir()}, browser.Deps{Driver: shell})
		if err != nil {
			t.Fatal(err)
		}
		reg := agent.NewRegistry()
		if err := mgr.Register(reg); err != nil {
			t.Fatal(err)
		}
		return mgr, reg
	}
	run := func(reg *agent.Registry, ctx context.Context, tool, args string) agent.ToolResult {
		t.Helper()
		tl, _ := reg.Get(tool)
		res, err := tl.Run(ctx, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return res
	}

	mgr, reg := start()
	opened := run(reg, scope("session-a"), "browser_open", `{"url":"https://cms.example/page","new_tab":true}`)
	if opened.IsError {
		t.Fatalf("open = %+v", opened)
	}
	var out struct {
		Page struct{ ID string } `json:"page"`
	}
	_ = json.Unmarshal(opened.Data, &out)
	if out.Page.ID == "" {
		t.Fatalf("no page id in %s", opened.Data)
	}
	// 归属是异步写进壳的。
	deadline := time.Now().Add(2 * time.Second)
	for shell.owner(out.Page.ID)[0] != "session-a" {
		if time.Now().After(deadline) {
			t.Fatalf("owner not recorded: %v", shell.owner(out.Page.ID))
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = mgr.Close()

	// 「重启插件」：新 Manager，同一个壳。
	mgr2, reg2 := start()
	t.Cleanup(func() { _ = mgr2.Close() })

	if res := run(reg2, scope("session-b"), "browser_screenshot", `{"page_id":"`+out.Page.ID+`"}`); !res.IsError {
		t.Fatalf("another session must not get session-a's tab after restart: %+v", res)
	}
	if res := run(reg2, scope("session-a"), "browser_screenshot", `{"page_id":"`+out.Page.ID+`"}`); res.IsError {
		t.Fatalf("session-a should get its tab back after restart: %+v", res)
	}
}

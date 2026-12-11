package browser_test

// 宿主能力的接线测试:Manager 收到的 Deps.Host 必须原样交给 Driver。
//
// 插件里"是不是桌面壳"只体现为这一个字段:stagehand 用它接管 Dock,其余代码
// (工具、策略、flow)都不知道壳的存在。

import (
	"context"
	"errors"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

type fakeHost struct{}

func (fakeHost) Session(context.Context) (browser.HostSession, error) {
	return browser.HostSession{CDPURL: "http://127.0.0.1:9222", ExtensionID: "ext-1"}, nil
}

func (fakeHost) Tabs(context.Context) ([]browser.HostTab, error) { return nil, nil }

func (fakeHost) OpenTab(context.Context, string, string, string) (browser.HostTab, error) {
	return browser.HostTab{}, nil
}

func (fakeHost) CloseTab(context.Context, string) error { return nil }

func (fakeHost) ActivateTab(context.Context, string) error { return nil }

func (fakeHost) PinTab(context.Context, string, bool) error { return nil }

func (fakeHost) LabelTab(context.Context, string, string, string) error { return nil }

func (fakeHost) Navigate(context.Context, string, string) error { return nil }

func (fakeHost) PublishExtension(context.Context, string) (string, string, error) {
	return "ext-1", "1.0.0", nil
}

func (fakeHost) SetViewport(context.Context, string, int, int) error { return nil }
func (fakeHost) ReloadExtension(_ context.Context, id string) (string, error) { return id, nil }

func TestManagerInjectsHostIntoLaunchConfig(t *testing.T) {
	driver := fake.New()
	host := fakeHost{}
	mgr, err := browser.New(browser.Config{Enabled: true, Mode: "electron", FlowsDir: t.TempDir()},
		browser.Deps{Driver: driver, Host: host})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	reg := agent.NewRegistry()
	if err := mgr.Register(reg); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithScope(context.Background(), agent.RequestScope{
		UserID: "u", SessionID: "s", TaskID: "t", WorkspaceDir: t.TempDir(),
	})
	// 有 Dock 时开页面 / 标签管理是宿主内置工具,插件只登记页面自动化工具。
	if !mgr.UsesDock() {
		t.Fatal("a manager with a host browser should use the Dock")
	}
	for _, name := range []string{"browser_open", "browser_tabs", "browser_close"} {
		if _, ok := reg.Get(name); ok {
			t.Fatalf("%s is registered in Dock mode; the host dock_* tools own it", name)
		}
	}
	if _, ok := reg.Get("browser_act"); !ok {
		t.Fatal("browser_act not registered")
	}
	// 任何要取页面的调用都会触发接管;没有页面时报"找不到页面",不是启动失败。
	if _, err := mgr.AcquirePage(ctx, agent.RequestScope{UserID: "u", SessionID: "s", TaskID: "t", WorkspaceDir: t.TempDir()}, ""); err != nil && !errors.Is(err, browser.ErrPageNotFound) {
		t.Fatalf("AcquirePage: %v", err)
	}

	cfgs := driver.LaunchConfigs()
	if len(cfgs) != 1 {
		t.Fatalf("launches = %d", len(cfgs))
	}
	if cfgs[0].Host == nil {
		t.Fatal("Deps.Host was not passed to the driver")
	}
	if cfgs[0].Mode != "electron" {
		t.Fatalf("mode = %q", cfgs[0].Mode)
	}
}

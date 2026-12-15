package main

// sdkhost.go 把宿主的 browser 能力客户端适配成 browser.Host。
//
// 这是插件里唯一跟 JSON-RPC 打交道的地方:internal/browser 与 stagehand 都不认识
// sdk,也不认识 Electron。要换宿主实现(比如测试里的内存版)只换这一层。
//
// 每台浏览器是壳里一个独立分区。sdkHost 带一个浏览器名(空 = 默认那台 main),
// 所有调用都发往这一台;Manager 按 slot 用 ForBrowser 取各自的视图。

import (
	"context"

	"gitee.com/meng-cl/goagent/plugins/sdk"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

type sdkHost struct {
	h *sdk.Host
	// browser 是这个视图固定的壳浏览器名;空 = 默认那台。
	browser string
}

var (
	_ browser.Host          = sdkHost{}
	_ browser.HostFactory   = sdkHost{}
	_ browser.SessionBinder = sdkHost{}
	_ browser.BusyReporter  = sdkHost{}
)

// ReportBusy 把「某台浏览器正在被自动化操作」的心跳发给壳。
func (s sdkHost) ReportBusy(ctx context.Context, key, browserName string, busy bool) error {
	return s.h.BrowserHeartbeat(ctx, key, browserName, busy)
}

// BindSession 向壳要会话 key 绑定的浏览器。壳是唯一的分配者，宿主的 dock_open 与这里的
// browser_* 问同一个 key 得到同一台，所以两边开的标签在同一个浏览器里。
func (s sdkHost) BindSession(ctx context.Context, key string) (string, bool, error) {
	b, err := s.h.BrowserBind(ctx, key)
	if err != nil {
		return "", false, err
	}
	return b.Browser, b.Shared, nil
}

// ReleaseSession 会话结束时把浏览器还给壳。
func (s sdkHost) ReleaseSession(ctx context.Context, key string) error {
	return s.h.BrowserReleaseBinding(ctx, key)
}

// ForBrowser 返回固定在 name 这台浏览器上的 Host。
func (s sdkHost) ForBrowser(name string) browser.Host {
	return sdkHost{h: s.h, browser: name}
}

func hostTabs(tabs []sdk.BrowserTab) []browser.HostTab {
	out := make([]browser.HostTab, 0, len(tabs))
	for _, t := range tabs {
		out = append(out, hostTab(t))
	}
	return out
}

func hostTab(t sdk.BrowserTab) browser.HostTab {
	return browser.HostTab{
		ID: t.ID, TargetID: t.TargetID, Title: t.Title, URL: t.URL,
		Loading: t.Loading, Owner: t.Owner, Label: t.Label, Browser: t.Browser,
	}
}

func (s sdkHost) Session(ctx context.Context) (browser.HostSession, error) {
	sess, err := s.h.BrowserSession(ctx, s.browser)
	if err != nil {
		return browser.HostSession{}, err
	}
	return browser.HostSession{
		CDPURL:           sess.CDPURL,
		ExtensionID:      sess.ExtensionID,
		ExtensionVersion: sess.ExtensionVersion,
		Partition:        sess.Partition,
		Tabs:             hostTabs(sess.Tabs),
	}, nil
}

func (s sdkHost) Tabs(ctx context.Context) ([]browser.HostTab, error) {
	tabs, err := s.h.BrowserTabs(ctx, s.browser)
	if err != nil {
		return nil, err
	}
	return hostTabs(tabs), nil
}

func (s sdkHost) OpenTab(ctx context.Context, url, owner, label string) (browser.HostTab, error) {
	tab, err := s.h.BrowserOpenTab(ctx, url, owner, label, s.browser)
	if err != nil {
		return browser.HostTab{}, err
	}
	return hostTab(tab), nil
}

func (s sdkHost) CloseTab(ctx context.Context, id string) error {
	return s.h.BrowserCloseTab(ctx, id)
}

func (s sdkHost) ActivateTab(ctx context.Context, id string) error {
	return s.h.BrowserActivateTab(ctx, id)
}

func (s sdkHost) PinTab(ctx context.Context, id string, pinned bool) error {
	return s.h.BrowserPinTab(ctx, id, pinned)
}

func (s sdkHost) LabelTab(ctx context.Context, id, owner, label string) error {
	return s.h.BrowserLabelTab(ctx, id, owner, label)
}

func (s sdkHost) Navigate(ctx context.Context, id, url string) error {
	return s.h.BrowserNavigate(ctx, id, url)
}

func (s sdkHost) SetViewport(ctx context.Context, id string, width, height int) error {
	_, err := s.h.BrowserSetViewport(ctx, id, width, height)
	return err
}

func (s sdkHost) PublishExtension(ctx context.Context, dir string) (string, string, error) {
	return s.h.BrowserPublishExtension(ctx, dir, s.browser)
}

func (s sdkHost) ReloadExtension(ctx context.Context, id string) (string, error) {
	return s.h.BrowserReloadExtension(ctx, id, s.browser)
}

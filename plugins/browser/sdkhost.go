package main

// sdkhost.go 把宿主的 browser 能力客户端适配成 browser.Host。
//
// 这是插件里唯一跟 JSON-RPC 打交道的地方:internal/browser 与 stagehand 都不认识
// sdk,也不认识 Electron。要换宿主实现(比如测试里的内存版)只换这一层。

import (
	"context"

	"gitee.com/meng-cl/goagent/plugins/sdk"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

type sdkHost struct {
	h *sdk.Host
}

var _ browser.Host = sdkHost{}

func hostTabs(tabs []sdk.BrowserTab) []browser.HostTab {
	out := make([]browser.HostTab, 0, len(tabs))
	for _, t := range tabs {
		out = append(out, browser.HostTab{
			ID: t.ID, TargetID: t.TargetID, Title: t.Title, URL: t.URL,
			Loading: t.Loading, Owner: t.Owner, Label: t.Label,
		})
	}
	return out
}

func hostTab(t sdk.BrowserTab) browser.HostTab {
	return browser.HostTab{
		ID: t.ID, TargetID: t.TargetID, Title: t.Title, URL: t.URL,
		Loading: t.Loading, Owner: t.Owner, Label: t.Label,
	}
}

func (s sdkHost) Session(ctx context.Context) (browser.HostSession, error) {
	sess, err := s.h.BrowserSession(ctx)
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
	tabs, err := s.h.BrowserTabs(ctx)
	if err != nil {
		return nil, err
	}
	return hostTabs(tabs), nil
}

func (s sdkHost) OpenTab(ctx context.Context, url, owner, label string) (browser.HostTab, error) {
	tab, err := s.h.BrowserOpenTab(ctx, url, owner, label)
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
	return s.h.BrowserPublishExtension(ctx, dir)
}

func (s sdkHost) ReloadExtension(ctx context.Context, id string) (string, error) {
	return s.h.BrowserReloadExtension(ctx, id)
}

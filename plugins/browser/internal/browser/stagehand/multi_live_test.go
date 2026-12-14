//go:build stagehand_e2e

package stagehand_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// 多浏览器真机验证:连着一个正在运行的桌面壳。
//
//   - TestLiveTwoBrowsers:同时接管壳里的 main 与 slot-2(独立分区),各开页面,确认各自
//     驱动自己的页面,没有因为扩展 id 相同而串到对方的浏览器。
//   - TestLiveSessionsBindToDifferentBrowsers:两个并发会话向壳要浏览器,拿到不同的两台,
//     且同一会话反复问答案不变;释放后别的会话能拿到。
//
// 运行(壳要在跑,%APPDATA%\Go Agent\shell-runtime.json 存在):
//
//	go test -tags=stagehand_e2e ./plugins/browser/internal/browser/stagehand -run TestLive -v
type shellHost struct {
	t       *testing.T
	base    string
	token   string
	browser string
	http    *http.Client
}

var (
	_ browser.Host          = (*shellHost)(nil)
	_ browser.SessionBinder = (*shellHost)(nil)
)

func newShellHost(t *testing.T, name string) *shellHost {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("APPDATA"), "Go Agent", "shell-runtime.json"))
	if err != nil {
		t.Skipf("没有在跑的壳: %v", err)
	}
	var rt struct {
		ControlBase string `json:"controlBase"`
		Token       string `json:"token"`
	}
	if err := json.Unmarshal(raw, &rt); err != nil || rt.ControlBase == "" {
		t.Skipf("shell-runtime.json 不可用: %v", err)
	}
	return &shellHost{t: t, base: rt.ControlBase, token: rt.Token, browser: name, http: &http.Client{Timeout: 30 * time.Second}}
}

func (h *shellHost) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(ctx, method, h.base+path, body)
	req.Header.Set("Authorization", "Bearer "+h.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := h.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if !env.OK {
		return fmt.Errorf("%s: %s", path, env.Error)
	}
	if out != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

type liveTab struct {
	ID       string `json:"id"`
	TargetID string `json:"targetId"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Loading  bool   `json:"loading"`
	Owner    string `json:"owner"`
	Label    string `json:"label"`
	Browser  string `json:"browser"`
}

func toHostTabs(in []liveTab) []browser.HostTab {
	out := make([]browser.HostTab, 0, len(in))
	for _, t := range in {
		out = append(out, toHostTab(t))
	}
	return out
}

func toHostTab(t liveTab) browser.HostTab {
	return browser.HostTab{ID: t.ID, TargetID: t.TargetID, Title: t.Title, URL: t.URL, Loading: t.Loading, Owner: t.Owner, Label: t.Label, Browser: t.Browser}
}

func (h *shellHost) Session(ctx context.Context) (browser.HostSession, error) {
	var st struct {
		Port      int    `json:"cdpPort"`
		Partition string `json:"partition"`
		Exts      []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"extensions"`
		Tabs []liveTab `json:"tabs"`
	}
	if err := h.do(ctx, http.MethodGet, "/dock?browser="+url.QueryEscape(h.browser), nil, &st); err != nil {
		return browser.HostSession{}, err
	}
	s := browser.HostSession{CDPURL: fmt.Sprintf("http://127.0.0.1:%d", st.Port), Partition: st.Partition, Tabs: toHostTabs(st.Tabs)}
	for _, e := range st.Exts {
		if strings.Contains(e.Name, "Stagehand") {
			s.ExtensionID, s.ExtensionVersion = e.ID, e.Version
		}
	}
	return s, nil
}

func (h *shellHost) Tabs(ctx context.Context) ([]browser.HostTab, error) {
	s, err := h.Session(ctx)
	return s.Tabs, err
}

func (h *shellHost) OpenTab(ctx context.Context, u, owner, label string) (browser.HostTab, error) {
	body := map[string]any{"url": u, "activate": true, "owner": owner, "label": label}
	if h.browser != "" && h.browser != "main" {
		body["browser"] = h.browser
	}
	var tab liveTab
	if err := h.do(ctx, http.MethodPost, "/dock/tabs", body, &tab); err != nil {
		return browser.HostTab{}, err
	}
	return toHostTab(tab), nil
}

func (h *shellHost) CloseTab(ctx context.Context, id string) error {
	return h.do(ctx, http.MethodPost, "/dock/tabs/close", map[string]any{"id": id}, nil)
}
func (h *shellHost) ActivateTab(ctx context.Context, id string) error {
	return h.do(ctx, http.MethodPost, "/dock/tabs/activate", map[string]any{"id": id}, nil)
}
func (h *shellHost) PinTab(ctx context.Context, id string, pinned bool) error {
	return h.do(ctx, http.MethodPost, "/dock/tabs/pin", map[string]any{"id": id, "pinned": pinned}, nil)
}
func (h *shellHost) LabelTab(ctx context.Context, id, owner, label string) error {
	return h.do(ctx, http.MethodPost, "/dock/tabs/owner", map[string]any{"id": id, "owner": owner, "label": label}, nil)
}
func (h *shellHost) Navigate(ctx context.Context, id, u string) error {
	return h.do(ctx, http.MethodPost, "/dock/navigate", map[string]any{"id": id, "url": u}, nil)
}
func (h *shellHost) SetViewport(ctx context.Context, id string, w, hh int) error {
	return h.do(ctx, http.MethodPost, "/dock/tabs/viewport", map[string]any{"id": id, "width": w, "height": hh}, nil)
}
func (h *shellHost) PublishExtension(context.Context, string) (string, string, error) {
	return "", "", fmt.Errorf("e2e: 扩展应该已经装好")
}
func (h *shellHost) ReloadExtension(ctx context.Context, id string) (string, error) {
	body := map[string]any{"id": id}
	if h.browser != "" && h.browser != "main" {
		body["browser"] = h.browser
	}
	return id, h.do(ctx, http.MethodPost, "/dock/extensions/reload", body, nil)
}

func (h *shellHost) BindSession(ctx context.Context, key string) (string, bool, error) {
	var out struct {
		Browser string `json:"browser"`
		Shared  bool   `json:"shared"`
	}
	if err := h.do(ctx, http.MethodPost, "/dock/binding", map[string]any{"key": key}, &out); err != nil {
		return "", false, err
	}
	return out.Browser, out.Shared, nil
}

func (h *shellHost) ReleaseSession(ctx context.Context, key string) error {
	return h.do(ctx, http.MethodPost, "/dock/binding", map[string]any{"key": key, "release": true}, nil)
}

func TestLiveTwoBrowsers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	gen := browser.GenerateFunc(func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
		return browser.GenerateResponse{Text: "{}", Structured: json.RawMessage(`{}`)}, nil
	})
	names := []string{"main", "slot-2"}
	type side struct {
		name string
		host *shellHost
		rt   browser.Runtime
		page browser.Page
	}
	sides := make([]*side, 0, len(names))
	targets := map[string]string{"main": "https://example.com/?side=main", "slot-2": "https://example.org/?side=slot-2"}

	for _, n := range names {
		h := newShellHost(t, n)
		// 触发壳里这台浏览器的懒创建 + 装扩展
		if _, err := h.Session(ctx); err != nil {
			t.Fatalf("%s session: %v", n, err)
		}
		d := stagehand.NewDriver(stagehand.Options{})
		rt, err := d.Launch(ctx, browser.LaunchConfig{Host: h, Generate: gen})
		if err != nil {
			t.Fatalf("%s Launch: %v", n, err)
		}
		defer rt.Close(context.WithoutCancel(ctx))
		p, err := rt.NewPage(ctx, targets[n])
		if err != nil {
			t.Fatalf("%s NewPage: %v", n, err)
		}
		defer p.Close(context.WithoutCancel(ctx))
		sides = append(sides, &side{name: n, host: h, rt: rt, page: p})
	}

	// 每台只能看到自己的页面,且读回的 URL 是自己开的那个。
	for _, s := range sides {
		got, err := s.page.URL(ctx)
		if err != nil {
			t.Fatalf("%s URL: %v", s.name, err)
		}
		if !strings.Contains(got, "side="+s.name) {
			t.Errorf("%s 驱动到了别的浏览器的页面: url=%q", s.name, got)
		}
		pages, err := s.rt.Pages(ctx)
		if err != nil {
			t.Fatalf("%s Pages: %v", s.name, err)
		}
		for _, pg := range pages {
			u, _ := pg.URL(ctx)
			if strings.Contains(u, "side=") && !strings.Contains(u, "side="+s.name) {
				t.Errorf("%s 的 Pages() 里混进了别的浏览器的页面: %q", s.name, u)
			}
		}
		t.Logf("%s ok: url=%s pages=%d", s.name, got, len(pages))
	}

	// 两台各自在自己的页面里填一个值,读回来必须是自己填的:
	// 证明驱动没有因为扩展 id 相同而把操作发给对方的页面。
	for _, s := range sides {
		if err := s.page.Goto(ctx, `data:text/html,<input id="v" value="">`); err != nil {
			t.Fatalf("%s goto: %v", s.name, err)
		}
		if err := s.page.Fill(ctx, "#v", "from-"+s.name, 5*time.Second); err != nil {
			t.Fatalf("%s fill: %v", s.name, err)
		}
	}
	for _, s := range sides {
		got, err := s.page.LocatorValue(ctx, "#v", 5*time.Second)
		if err != nil {
			t.Fatalf("%s read: %v", s.name, err)
		}
		if got != "from-"+s.name {
			t.Errorf("%s 读到 %q,期望 %q(操作串到了别的浏览器)", s.name, got, "from-"+s.name)
		}
	}
}

// 壳是唯一的分配者:并发会话各拿一台、同一会话答案不变、释放后可被复用。
func TestLiveSessionsBindToDifferentBrowsers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newShellHost(t, "main")

	keys := []string{"e2e-sess-a-" + fmt.Sprint(time.Now().UnixNano()), "e2e-sess-b-" + fmt.Sprint(time.Now().UnixNano())}
	t.Cleanup(func() {
		for _, k := range keys {
			_ = h.ReleaseSession(context.Background(), k)
		}
	})

	got := make([]string, len(keys))
	for i, k := range keys {
		name, shared, err := h.BindSession(ctx, k)
		if err != nil {
			t.Fatalf("bind %s: %v", k, err)
		}
		got[i] = name
		t.Logf("%s -> %s shared=%v", k, name, shared)
	}
	if got[0] == got[1] {
		// 壳里已有别的活跃会话占着 main 是允许的,但两个新会话绝不能拿到同一台(除非占满共用)。
		_, shared, _ := h.BindSession(ctx, keys[1])
		if !shared {
			t.Fatalf("两个并发会话拿到同一台 %q 却没有标 shared", got[0])
		}
	}
	// 同一会话再问:答案不变。
	for i, k := range keys {
		again, _, err := h.BindSession(ctx, k)
		if err != nil || again != got[i] {
			t.Fatalf("%s 再问得到 %q (err=%v),期望 %q", k, again, err, got[i])
		}
	}
	// 释放后同一个名字能被新会话拿到。
	if err := h.ReleaseSession(ctx, keys[0]); err != nil {
		t.Fatalf("release: %v", err)
	}
	third := "e2e-sess-c-" + fmt.Sprint(time.Now().UnixNano())
	t.Cleanup(func() { _ = h.ReleaseSession(context.Background(), third) })
	name, shared, err := h.BindSession(ctx, third)
	if err != nil {
		t.Fatal(err)
	}
	if name != got[0] || shared {
		t.Fatalf("释放后新会话应拿到 %q,得到 %q shared=%v", got[0], name, shared)
	}
}

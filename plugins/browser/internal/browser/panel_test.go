package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPanelHostInfoAndOpen(t *testing.T) {
	var opened map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/dock":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"enabled": true, "extensionId": "ext-1", "extensionVersion": "1.2.0", "partition": "persist:goagent-browser", "cdpPort": 9222,
					"tabs": []map[string]any{{"id": "br-1", "targetId": "T1", "url": "https://example.com"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/dock/tabs":
			_ = json.NewDecoder(r.Body).Decode(&opened)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"data": map[string]any{"id": "br-2", "targetId": "T2", "url": "https://example.com"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error":"not found"}`))
		}
	}))
	defer server.Close()

	host := &PanelHost{BaseURL: server.URL, Token: "token"}
	info, err := host.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !info.Enabled || info.ExtensionID != "ext-1" || info.ExtensionVersion != "1.2.0" || info.CDPPort != 9222 || len(info.Tabs) != 1 || info.Tabs[0].TargetID != "T1" {
		t.Fatalf("info = %#v", info)
	}
	tab, err := host.OpenTab(context.Background(), "https://example.com")
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}
	if tab.ID != "br-2" || tab.TargetID != "T2" {
		t.Fatalf("tab = %#v", tab)
	}
	if opened["url"] != "https://example.com" {
		t.Fatalf("open body = %#v", opened)
	}
}

func TestPanelHostReportsRuntimeGone(t *testing.T) {
	host := &PanelHost{BaseURL: "http://127.0.0.1:1", Token: "token"}
	_, err := host.Info(context.Background())
	if err == nil {
		t.Fatal("Info() error = nil")
	}
	if !errors.Is(err, ErrRuntimeGone) {
		t.Fatalf("error = %v, want ErrRuntimeGone", err)
	}
}

func TestPanelHostOpenLocal(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dock/open" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error":"not found"}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "local-1"}})
	}))
	defer server.Close()

	host := &PanelHost{BaseURL: server.URL, Token: "token"}
	err := host.OpenLocal(context.Background(), map[string]any{
		"kind":    "image",
		"title":   "页面截图",
		"key":     "screenshot:T1",
		"dataUrl": "data:image/png;base64,AAAA",
	})
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	if got["kind"] != "image" || got["key"] != "screenshot:T1" {
		t.Fatalf("open local body = %#v", got)
	}

	var missing *PanelHost
	if err := missing.OpenLocal(context.Background(), map[string]any{"kind": "note"}); !errors.Is(err, errPanelUnavailable) {
		t.Fatalf("nil host error = %v, want errPanelUnavailable", err)
	}
}

func TestPanelHostReloadExtension(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dock/extension/reload" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error":"not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"extensionId": "ext-2"}})
	}))
	defer server.Close()

	host := &PanelHost{BaseURL: server.URL, Token: "token"}
	id, err := host.ReloadExtension(context.Background())
	if err != nil || id != "ext-2" {
		t.Fatalf("ReloadExtension = %q, %v", id, err)
	}
	var missing *PanelHost
	if _, err := missing.ReloadExtension(context.Background()); !errors.Is(err, errPanelUnavailable) {
		t.Fatalf("nil host error = %v, want errPanelUnavailable", err)
	}
}
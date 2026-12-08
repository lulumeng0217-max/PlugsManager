package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitee.com/meng-cl/goagent/plugins/jsonrpc"
	"gitee.com/meng-cl/goagent/plugins/proto/pluginv1"
	"gitee.com/meng-cl/goagent/plugins/sdk"
)

// noShellEnv 清掉壳注入的环境变量，模拟 CLI / -demo / 单测。
func noShellEnv(t *testing.T) {
	t.Helper()
	t.Setenv(shellControlEnv, "")
	t.Setenv(shellTokenEnv, "")
}

// withFakeShell 起一个假壳，返回它收到的最后一次请求。
func withFakeShell(t *testing.T, reply func(w http.ResponseWriter, r *http.Request, body map[string]any)) (*httptest.Server, *fakeCall) {
	t.Helper()
	calls := &fakeCall{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		calls.record(r.URL.Path, r.Header.Get("Authorization"), body)
		reply(w, r, body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(shellControlEnv, srv.URL+"/")
	t.Setenv(shellTokenEnv, "test-token")
	return srv, calls
}

type fakeCall struct {
	path string
	auth string
	body map[string]any
}

func (c *fakeCall) record(path, auth string, body map[string]any) {
	c.path, c.auth, c.body = path, auth, body
}

// 没在桌面壳里跑时（CLI / -demo / 单测），插件必须不提供任何工具。
func TestSetupWithoutShellEnvProvidesNoTools(t *testing.T) {
	noShellEnv(t)

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tools) != 0 {
		t.Fatalf("want no tools without env, got %d", len(tools))
	}
	if p.control != nil {
		t.Fatal("control must stay nil without env")
	}
}

func TestSetupProvidesWindowTools(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(tools))
	}
	if tools[0].Name != "open_window" || tools[1].Name != "close_window" {
		t.Fatalf("unexpected names: %s / %s", tools[0].Name, tools[1].Name)
	}
	for _, item := range tools {
		if item.Effect != sdk.EffectRead {
			t.Fatalf("%s: window tools must not require confirmation, got %v", item.Name, item.Effect)
		}
		var schema map[string]any
		if err := json.Unmarshal(item.Schema, &schema); err != nil || schema["type"] != "object" {
			t.Fatalf("%s: schema must be a JSON object, got %s", item.Name, item.Schema)
		}
	}
}

// open/close 的请求体、鉴权头、返回内容都要和壳的端点约定对齐。
func TestWindowToolsRoundTrip(t *testing.T) {
	_, calls := withFakeShell(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/windows/open":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"w-1","title":"示例","url":"https://example.com","webContentsId":42}}`))
		case "/windows/close":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"closed":1,"ids":["w-1"]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unknown"}`))
		}
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	openResult, err := tools[0].Run(context.Background(), &sdk.Call{Args: json.RawMessage(`{"url":"https://example.com","title":"示例"}`)})
	if err != nil {
		t.Fatalf("open run: %v", err)
	}
	if openResult.GetIsError() {
		t.Fatalf("open failed: %s", openResult.GetContent())
	}
	if calls.path != "/windows/open" {
		t.Fatalf("want /windows/open, got %s", calls.path)
	}
	if calls.auth != "Bearer test-token" {
		t.Fatalf("want bearer token, got %q", calls.auth)
	}
	if calls.body["url"] != "https://example.com" {
		t.Fatalf("body url not forwarded: %+v", calls.body)
	}
	if _, ok := calls.body["width"]; ok {
		t.Fatalf("width must be omitted when not specified: %+v", calls.body)
	}
	if !strings.Contains(openResult.GetContent(), "w-1") {
		t.Fatalf("open content missing window id: %s", openResult.GetContent())
	}
	if !strings.Contains(openResult.GetDataJson(), `"webContentsId":42`) {
		t.Fatalf("open data not forwarded: %s", openResult.GetDataJson())
	}

	closeResult, err := tools[1].Run(context.Background(), &sdk.Call{Args: json.RawMessage(`{"id":"w-1"}`)})
	if err != nil {
		t.Fatalf("close run: %v", err)
	}
	if closeResult.GetIsError() {
		t.Fatalf("close failed: %s", closeResult.GetContent())
	}
	if calls.path != "/windows/close" {
		t.Fatalf("want /windows/close, got %s", calls.path)
	}
	if calls.body["id"] != "w-1" {
		t.Fatalf("body id not forwarded: %+v", calls.body)
	}
	if !strings.Contains(closeResult.GetContent(), "w-1") {
		t.Fatalf("close content missing id: %s", closeResult.GetContent())
	}
}

func TestOpenWindowValidatesArgs(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	cases := []string{
		`{}`,
		`{"url":"ftp://example.com"}`,
		`{"html":"x","url":"file:///etc/passwd"}`,
	}
	for _, raw := range cases {
		result, err := tools[0].Run(context.Background(), &sdk.Call{Args: json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", raw, err)
		}
		if !result.GetIsError() || result.GetCode() != "invalid_args" {
			t.Fatalf("%s: want invalid_args, got code=%s content=%s", raw, result.GetCode(), result.GetContent())
		}
	}
}

func TestCloseWindowValidatesArgs(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	result, err := tools[1].Run(context.Background(), &sdk.Call{Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.GetIsError() || result.GetCode() != "invalid_args" {
		t.Fatalf("want invalid_args, got code=%s content=%s", result.GetCode(), result.GetContent())
	}
}

// 壳返回业务错误时，错误文本要透给模型，并归类为 tool_error。
func TestShellErrorBecomesToolError(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error":"url 必须是 http(s) 地址"}`))
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	result, err := tools[0].Run(context.Background(), &sdk.Call{Args: json.RawMessage(`{"url":"https://example.com"}`)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.GetIsError() || result.GetCode() != "tool_error" {
		t.Fatalf("want tool_error, got code=%s content=%s", result.GetCode(), result.GetContent())
	}
	if !strings.Contains(result.GetContent(), "url 必须是 http(s) 地址") {
		t.Fatalf("server error message not surfaced: %s", result.GetContent())
	}
}

// 关闭 0 个窗口是正常情况（用户可能已经自己关掉了），不算错误。
func TestCloseWindowWithNoMatchIsNotAnError(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"closed":0,"ids":[]}}`))
	})

	p := &plugin{}
	tools, err := p.setup(context.Background(), &sdk.Handshake{})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	result, err := tools[1].Run(context.Background(), &sdk.Call{Args: json.RawMessage(`{"id":"gone"}`)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.GetIsError() {
		t.Fatalf("want success, got %s", result.GetContent())
	}
	if !strings.Contains(result.GetContent(), "没有匹配") {
		t.Fatalf("unexpected content: %s", result.GetContent())
	}
}

// 插件停止（后端退出 / 重启）时必须关掉全部子窗口，否则它们会变成没人管的窗口。
func TestShutdownClosesAllWindows(t *testing.T) {
	_, calls := withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"closed":2,"ids":["a","b"]}}`))
	})

	p := &plugin{}
	if _, err := p.setup(context.Background(), &sdk.Handshake{}); err != nil {
		t.Fatalf("setup: %v", err)
	}
	p.shutdown(context.Background())

	if calls.path != "/windows/close" {
		t.Fatalf("want /windows/close, got %s", calls.path)
	}
	if calls.body["all"] != true {
		t.Fatalf("want all=true, got %+v", calls.body)
	}
}

// 没有壳时 shutdown 什么也不做，也不能 panic。
func TestShutdownWithoutShellIsNoop(t *testing.T) {
	noShellEnv(t)
	p := &plugin{}
	p.shutdown(context.Background())
}

// describeTools 走一遍真实的握手 + Describe，返回宿主最终看到的工具。
func describeTools(t *testing.T) []*pluginv1.ToolSpec {
	t.Helper()
	pr, hw := io.Pipe() // 宿主写，插件读
	hr, pw := io.Pipe() // 插件写，宿主读
	done := make(chan error, 1)
	go func() { done <- sdk.ServeConn(pr, pw, newPlugin()) }()

	host := jsonrpc.New(hr, hw, jsonrpc.Options{})
	t.Cleanup(func() {
		host.Close()
		_ = pw.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	if err := jsonrpc.CallProto(ctx, host, pluginv1.MethodHandshake, &pluginv1.HandshakeRequest{
		ProtocolVersion: pluginv1.ProtocolVersion, PluginId: "desktop", Services: []string{"tools"},
	}, &pluginv1.HandshakeResponse{}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	desc := &pluginv1.DescribeResponse{}
	if err := jsonrpc.CallProto(ctx, host, pluginv1.MethodDescribe, &pluginv1.DescribeRequest{}, desc); err != nil {
		t.Fatalf("describe: %v", err)
	}
	return desc.GetTools()
}

func TestDescribeAdvertisesWindowTools(t *testing.T) {
	withFakeShell(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	})

	tools := describeTools(t)
	if len(tools) != 2 || tools[0].GetName() != "open_window" || tools[1].GetName() != "close_window" {
		t.Fatalf("unexpected tools: %v", tools)
	}
	for _, spec := range tools {
		if spec.GetEffect() != pluginv1.Effect_EFFECT_READ {
			t.Fatalf("%s: effect must be READ, got %v", spec.GetName(), spec.GetEffect())
		}
		var schema map[string]any
		if err := json.Unmarshal([]byte(spec.GetSchemaJson()), &schema); err != nil || schema["type"] != "object" {
			t.Fatalf("%s: schema must be a JSON object: %s", spec.GetName(), spec.GetSchemaJson())
		}
	}
}

// CLI / -demo 下插件仍然 active，但描述里一个工具都没有。
func TestDescribeWithoutShellAdvertisesNothing(t *testing.T) {
	noShellEnv(t)
	if tools := describeTools(t); len(tools) != 0 {
		t.Fatalf("want no tools without shell env, got %v", tools)
	}
}

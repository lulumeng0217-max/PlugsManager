package browser_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/fake"
)

// load 默认应该是 domcontentloaded：后台类 SPA 的 networkidle 基本到不了。
func TestWaitLoadDefaultsToDOMContentLoaded(t *testing.T) {
	driver := fake.New()
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	wait, ok := registry.Get("browser_wait")
	if !ok {
		t.Fatal("browser_wait 未注册")
	}

	res, err := wait.Run(ctx, json.RawMessage(`{"mode":"load"}`))
	if err != nil || res.IsError {
		t.Fatalf("browser_wait load: %v %+v", err, res)
	}
	waits := driver.Waits()
	if len(waits) != 1 || waits[0] != "load:domcontentloaded" {
		t.Fatalf("waits = %v, want [load:domcontentloaded]", waits)
	}
}

// networkidle 超时不能再当 tool_error：它会让模型以为刚才的点击/保存失败，
// 转而去截图、重试、再验证一遍。降级成「未到达但可继续读取」。
func TestWaitNetworkIdleTimeoutIsSoft(t *testing.T) {
	driver := fake.New(fake.Options{
		WaitLoadErr: errors.New("waitForMainLoadState(networkidle) timed out after 1000ms"),
	})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	wait, _ := registry.Get("browser_wait")

	res, err := wait.Run(ctx, json.RawMessage(`{"mode":"load","load_state":"networkidle","timeout_ms":1000}`))
	if err != nil {
		t.Fatalf("browser_wait: %v", err)
	}
	if res.IsError {
		t.Fatalf("networkidle 超时不应是错误: %+v", res)
	}
	if !strings.Contains(res.Content, "networkidle") || !strings.Contains(res.Content, "未达到") {
		t.Fatalf("结果应说明未达到但可继续读取: %q", res.Content)
	}
	var data struct {
		Settled bool `json:"settled"`
	}
	if err := json.Unmarshal(res.Data, &data); err != nil {
		t.Fatalf("解析 data: %v", err)
	}
	if data.Settled {
		t.Fatalf("settled 应为 false: %s", res.Data)
	}
}

// 其它加载状态的超时仍然是真失败，不能被这次降级连累。
func TestWaitLoadTimeoutStillFails(t *testing.T) {
	driver := fake.New(fake.Options{WaitLoadErr: errors.New("waitForMainLoadState(load) timed out")})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	wait, _ := registry.Get("browser_wait")

	res, err := wait.Run(ctx, json.RawMessage(`{"mode":"load","load_state":"load","timeout_ms":1000}`))
	if err != nil {
		t.Fatalf("browser_wait: %v", err)
	}
	if !res.IsError {
		t.Fatalf("load 超时应保持错误: %+v", res)
	}
}

// networkidle 降级只针对「超时」；页面已关 / CDP 断开仍要如实报错。
func TestWaitNetworkIdleRealErrorStillFails(t *testing.T) {
	driver := fake.New(fake.Options{WaitLoadErr: errors.New("page closed")})
	registry, ctx, _ := newActCacheRegistry(t, driver, browser.Config{})
	openExample(t, registry, ctx, "https://example.com/")
	wait, _ := registry.Get("browser_wait")

	res, err := wait.Run(ctx, json.RawMessage(`{"mode":"load","load_state":"networkidle","timeout_ms":1000}`))
	if err != nil {
		t.Fatalf("browser_wait: %v", err)
	}
	if !res.IsError {
		t.Fatalf("真错误不应被降级: %+v", res)
	}
}

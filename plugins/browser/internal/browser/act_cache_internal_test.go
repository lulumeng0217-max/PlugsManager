package browser

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// 变量值不进 key：同一条 instruction 应该服务不同的 email。
func TestActCacheKeyUsesVariableNamesNotValues(t *testing.T) {
	url := "https://Example.com/login?b=2&a=1#/step?z=2&y=1"
	a, err := buildActCacheKey("输入 %email%", url, map[string]string{"email": "a@b.com"}, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := buildActCacheKey("输入 %email%", url, map[string]string{"email": "b@c.com"}, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("变量值不同不应换 key")
	}

	c, _ := buildActCacheKey("输入 %email%", url, map[string]string{"user": "a@b.com"}, Scope{})
	if a == c {
		t.Fatal("变量名不同应换 key")
	}
	d, _ := buildActCacheKey("输入 %email%", "https://example.com/other#/step", map[string]string{"email": "a@b.com"}, Scope{})
	if a == d {
		t.Fatal("页面路由不同应换 key")
	}
	e, _ := buildActCacheKey("输入 %email%", url, map[string]string{"email": "a@b.com"}, Scope{Within: "#form"})
	if a == e {
		t.Fatal("作用域不同应换 key")
	}
}

// URL 归一化：host 小写、query 排序、去追踪参数、hash 路由保留。
func TestActCacheNormalizeURL(t *testing.T) {
	got := normalizeActCacheURL("HTTPS://Example.com/a/?utm_source=x&b=2&a=1#/content/page?z=2&y=1")
	want := "https://example.com/a?a=1&b=2#/content/page?y=1&z=2"
	if got != want {
		t.Fatalf("normalizeActCacheURL = %q, want %q", got, want)
	}
	if got := normalizeActCacheURL("https://example.com/a#section"); got != "https://example.com/a" {
		t.Fatalf("纯锚点不应保留: %q", got)
	}
}

func TestCacheableActions(t *testing.T) {
	cases := []struct {
		name    string
		actions []ObserveAction
		vars    map[string]string
		ok      bool
		reason  string
	}{
		{"click", []ObserveAction{{Selector: "#a", Method: "click"}}, nil, true, ""},
		{"fill-template", []ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"%email%"}}}, map[string]string{"email": "a@b.com"}, true, ""},
		{"fill-literal", []ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"secret"}}}, nil, false, "literal_input"},
		{"fill-no-args", []ObserveAction{{Selector: "#q", Method: "fill"}}, nil, false, "no_arguments"},
		{"fill-missing-var", []ObserveAction{{Selector: "#q", Method: "type", Arguments: []string{"%email%"}}}, nil, false, "literal_input"},
		{"empty", nil, nil, false, "no_actions"},
	}
	for _, tc := range cases {
		ok, reason := cacheableActions(tc.actions, tc.vars)
		if ok != tc.ok || reason != tc.reason {
			t.Errorf("%s: cacheableActions = %v, %q; want %v, %q", tc.name, ok, reason, tc.ok, tc.reason)
		}
	}
}

func TestActCacheThresholdAndExpiry(t *testing.T) {
	c := newActCache(t.TempDir(), time.Hour, 10, 2, nil)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	e := &actCacheEntry{
		Instruction: "点击登录",
		Actions:     []ObserveAction{{Selector: "#login", Method: "click"}},
		Learns:      1,
	}
	if err := c.Put("k", e); err != nil {
		t.Fatal(err)
	}
	if _, reason := c.Get("k"); reason != "threshold" {
		t.Fatalf("第一次学会后还没达到 minHits，reason = %q", reason)
	}

	e.Learns = 2
	if err := c.Put("k", e); err != nil {
		t.Fatal(err)
	}
	if _, reason := c.Get("k"); reason != "" {
		t.Fatalf("达到 minHits 后应命中，reason = %q", reason)
	}

	now = now.Add(2 * time.Hour)
	if _, reason := c.Get("k"); reason != "expired" {
		t.Fatalf("超过 TTL 应过期，reason = %q", reason)
	}
}

func TestActCacheLRU(t *testing.T) {
	c := newActCache(t.TempDir(), 100*time.Hour, 2, 1, nil)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		key := fmt.Sprintf("k%d", i)
		if err := c.Put(key, &actCacheEntry{
			Instruction: key,
			Actions:     []ObserveAction{{Selector: "#a", Method: "click"}},
			Learns:      1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("maxEntries=2，实际 %d 个文件", len(entries))
	}
	if _, reason := c.Get("k0"); reason != "not_found" {
		t.Fatalf("最久未用的 k0 应被淘汰，reason = %q", reason)
	}
}

func TestActCacheRemovesEntryAfterTwoFailures(t *testing.T) {
	c := newActCache(t.TempDir(), time.Hour, 10, 1, nil)
	e := &actCacheEntry{
		Instruction: "点击登录",
		Actions:     []ObserveAction{{Selector: "#login", Method: "click"}},
		Learns:      1,
	}
	if err := c.Put("k", e); err != nil {
		t.Fatal(err)
	}
	c.NoteFailure("k", e)
	if _, reason := c.Get("k"); reason != "" {
		t.Fatalf("第一次失败不应删条目，reason = %q", reason)
	}
	c.NoteFailure("k", e)
	if _, reason := c.Get("k"); reason != "not_found" {
		t.Fatalf("连续两次失败应删条目，reason = %q", reason)
	}
}

// 缓存文件必须只存模板，不能出现实参。
func TestActCacheEntryKeepsTemplateArgs(t *testing.T) {
	dir := t.TempDir()
	c := newActCache(dir, time.Hour, 10, 1, nil)
	if err := c.Put("k", &actCacheEntry{
		Instruction: "输入 %email%",
		Actions: []ObserveAction{{
			Selector: "#q", Method: "fill", Arguments: []string{"%email%"},
		}},
		Learns: 1,
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("缓存文件 = %v, %v", entries, err)
	}
	raw, err := os.ReadFile(dir + string(os.PathSeparator) + entries[0].Name())
	if err != nil {
		t.Fatal(err)
	}
	var e actCacheEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if e.Actions[0].Arguments[0] != "%email%" {
		t.Fatalf("缓存应保存模板: %s", raw)
	}
}

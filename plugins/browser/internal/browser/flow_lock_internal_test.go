package browser

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 抽取缓存必须有时效：去掉时间维度会让日报类流程一直返回第一次的数据。
func TestExtractCacheExpires(t *testing.T) {
	c := &flowExtractCache{Version: 1, Entries: map[string]flowExtractEntry{}}
	now := time.Now()
	c.Set("k", json.RawMessage(`{"a":1}`), now)

	if _, ok := c.Get("k", now.Add(time.Hour), 24*time.Hour); !ok {
		t.Fatal("1 小时内应命中缓存")
	}
	if _, ok := c.Get("k", now.Add(25*time.Hour), 24*time.Hour); ok {
		t.Fatal("超过 TTL 不应命中")
	}

	c.prune(now.Add(25*time.Hour), 24*time.Hour)
	if len(c.Entries) != 0 {
		t.Fatalf("过期条目应被清理: %+v", c.Entries)
	}
}

// 旧版缓存条目没有时间戳，必须当作失效，而不是当成"刚存的"。
func TestExtractCacheIgnoresLegacyEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".extract-cache.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"entries":{"k":{"title":"old"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := LoadExtractCache(path)
	if _, ok := c.Get("k", time.Now(), 24*time.Hour); ok {
		t.Fatal("没有时间戳的旧条目不应命中")
	}
}

// lock 指纹看 query 参数名、不看值：分页复用记录，换了 tab 就不复用。
func TestFingerprintQueryKeys(t *testing.T) {
	page1 := fingerprintFrom("https://cms.example/staff?page=1&sort=name", "Staff")
	page2 := fingerprintFrom("https://cms.example/staff?page=2&sort=name", "Staff")
	tab := fingerprintFrom("https://cms.example/staff?tab=orders", "Staff")

	if page1.QueryKeys != page2.QueryKeys {
		t.Fatalf("同参数名不同值应视为同一模板: %q / %q", page1.QueryKeys, page2.QueryKeys)
	}
	if tab.QueryKeys == page1.QueryKeys {
		t.Fatalf("参数名不同应视为不同视图: %q", tab.QueryKeys)
	}

	lock := &flowLock{Version: 1, Entries: map[string]flowLockEntry{}}
	st := FlowStep{ID: "s1", Do: "click", Selector: "#save"}
	lock.Learn(st, page1, []ObserveAction{{Selector: "#save", Method: "click"}}, "authored")
	if _, ok := lock.Apply(st, page2); !ok {
		t.Fatal("分页参数值不同应复用记录")
	}
	if _, ok := lock.Apply(st, tab); ok {
		t.Fatal("参数名不同不应复用记录")
	}
}

// 老 lock 没有 queryKeys：不能因为升级就把整份记录作废。
func TestFingerprintLegacyEntryStillApplies(t *testing.T) {
	st := FlowStep{ID: "s1", Do: "click", Selector: "#save"}
	lock := &flowLock{Version: 1, Entries: map[string]flowLockEntry{
		"s1": {
			IntentHash:  intentHash(st),
			Actions:     []ObserveAction{{Selector: "#save", Method: "click"}},
			Fingerprint: flowFingerprint{Host: "cms.example", Path: "/staff"},
		},
	}}
	if _, ok := lock.Apply(st, fingerprintFrom("https://cms.example/staff?page=2", "Staff")); !ok {
		t.Fatal("老条目（无 queryKeys）应继续命中")
	}
}

// SPA 的 hash 路由是视图身份的一部分：同 host/path 的不同 #/route 不能复用。
func TestFingerprintIncludesSPARoute(t *testing.T) {
	page := fingerprintFrom("https://cms.example/#/content/page", "Content")
	tour := fingerprintFrom("https://cms.example/#/content/tour", "Tour")
	paged := fingerprintFrom("https://cms.example/#/content/page?id=2", "Content")

	if page.Route != "/content/page" || tour.Route != "/content/tour" || paged.Route != "/content/page" {
		t.Fatalf("route 解析错误: page=%q tour=%q paged=%q", page.Route, tour.Route, paged.Route)
	}

	st := FlowStep{ID: "s1", Do: "click", Selector: "#save"}
	lock := &flowLock{Version: 1, Entries: map[string]flowLockEntry{}}
	lock.Learn(st, page, []ObserveAction{{Selector: "#save", Method: "click"}}, "authored")
	if _, ok := lock.Apply(st, tour); ok {
		t.Fatal("不同 hash 路由不应复用 lock")
	}
	if _, ok := lock.Apply(st, paged); !ok {
		t.Fatal("同一路由、不同 query 值应复用（分页/详情靠它）")
	}
	// 纯锚点不算视图：route 为空，老的非 SPA 页面继续命中。
	anchor := fingerprintFrom("https://cms.example/staff#section", "Staff")
	if anchor.Route != "" {
		t.Fatalf("锚点不应被当成 hash 路由: %q", anchor.Route)
	}
}

// 老版本把渲染后的实参写进了 lock（"China"），升级后不能直接回放：
// 否则换 --var 仍输入旧值，密码也会被复用。
func TestLockRejectsRenderedArgs(t *testing.T) {
	st := FlowStep{ID: "fill", Do: "fill", Selector: "#q", Value: "%keyword%"}
	fp := flowFingerprint{Host: "cms.example", Path: "/"}
	lock := &flowLock{Version: 1, Entries: map[string]flowLockEntry{
		"fill": {
			IntentHash:  intentHash(st),
			Actions:     []ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"China"}}},
			Fingerprint: fp,
		},
	}}
	if _, ok := lock.Apply(st, fp); ok {
		t.Fatal("没有 templateArgs 标记的带参条目不应命中")
	}

	lock.Learn(st, fp, []ObserveAction{{Selector: "#q", Method: "fill", Arguments: []string{"%keyword%"}}}, "authored")
	got, ok := lock.Apply(st, fp)
	if !ok || len(got) != 1 || got[0].Arguments[0] != "%keyword%" {
		t.Fatalf("模板条目应命中: %+v, %v", got, ok)
	}
}

// LoadLock 时直接清掉老版本的带参条目：它们可能含密码，且回放会输错值。
func TestLoadLockDropsRenderedArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.lock.json")
	raw := `{
  "version": 1,
  "entries": {
    "fill": {
      "intentHash": "x",
      "actions": [{"selector": "#q", "method": "fill", "arguments": ["secret"]}],
      "fingerprint": {"host": "cms.example", "path": "/"}
    },
    "click": {
      "intentHash": "y",
      "actions": [{"selector": "#save", "method": "click"}],
      "fingerprint": {"host": "cms.example", "path": "/"}
    }
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	lock, err := LoadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := lock.Entries["fill"]; ok {
		t.Fatal("带参且没有 templateArgs 的老条目应被清掉")
	}
	if _, ok := lock.Entries["click"]; !ok {
		t.Fatal("无参老条目应保留")
	}
}

// runs/ 只保留最近 N 天的记录文件，别的文件不碰。
func TestPruneFlowRuns(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 70; i++ {
		name := base.AddDate(0, 0, i).Format("2006-01-02") + ".jsonl"
		if err := os.WriteFile(filepath.Join(runs, name), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(runs, "notes.txt")
	if err := os.WriteFile(keep, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	pruneFlowRuns(dir, 60)

	entries, err := os.ReadDir(runs)
	if err != nil {
		t.Fatal(err)
	}
	jsonl := 0
	kept := false
	for _, e := range entries {
		if flowRunFilePattern.MatchString(e.Name()) {
			jsonl++
		}
		if e.Name() == "notes.txt" {
			kept = true
		}
	}
	if !kept {
		t.Fatal("非日期命名的文件不该被删")
	}
	if jsonl != 60 {
		t.Fatalf("保留 %d 个记录文件，期望 60", jsonl)
	}
	if _, err := os.Stat(filepath.Join(runs, "2026-01-01.jsonl")); !os.IsNotExist(err) {
		t.Fatal("最旧的记录应被删除")
	}
}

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

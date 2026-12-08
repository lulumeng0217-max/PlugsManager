package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 落盘后新建一个 recorder(模拟插件重启)仍能读到之前的调用和 act 结果。
func TestRecorderPersistsAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".records")
	r1 := newRecorder(0)
	r1.persistTo(dir, nil)
	r1.add("session-a", "browser_open", json.RawMessage(`{"url":"https://x"}`), true, nil)
	r1.add("session-a", "browser_act", json.RawMessage(`{"instruction":"fill title"}`), true,
		json.RawMessage(`{"actions":[{"selector":"#t","method":"fill","arguments":["v"]}]}`))

	r2 := newRecorder(0)
	r2.persistTo(dir, nil)
	r2.add("session-a", "browser_extract", json.RawMessage(`{"instruction":"x"}`), true, nil)
	got := r2.list("session-a")
	if len(got) != 6 || got[0].ToolName != "browser_open" || got[2].ToolName != "browser_act" || got[4].ToolName != "browser_extract" {
		t.Fatalf("after restart = %+v", got)
	}
	if got[3].Meta == "" || !json.Valid([]byte(got[3].Meta)) {
		t.Fatalf("act result not restored: %q", got[3].Meta)
	}
}

// 不安全的会话 ID 不落盘(防路径穿越),过期文件启动时清理。
func TestRecorderRejectsUnsafeSessionAndSweeps(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	r := newRecorder(0)
	r.persistTo(dir, nil)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired record not swept: %v", err)
	}
	r.add("../escape", "browser_open", json.RawMessage(`{}`), true, nil)
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.jsonl")); !os.IsNotExist(err) {
		t.Fatal("unsafe session id escaped the record dir")
	}
	if len(r.list("../escape")) != 2 {
		t.Fatal("unsafe session id should still be recorded in memory")
	}
}

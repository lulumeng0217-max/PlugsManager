package browser

import (
	"os"
	"path/filepath"
	"testing"
)

// browser.example.json 带注释:必须能解析,并且默认不写 model(跟随调用方 Agent)。
func TestLoadConfigAcceptsCommentsInExample(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "..", "browser.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Model != "" {
		t.Fatalf("example config: enabled=%v model=%q, want enabled and no model", cfg.Enabled, cfg.Model)
	}
}

// 注释里的 model 不生效;取消注释后生效;字符串里的 // 原样保留。
func TestLoadConfigComments(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "browser.json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := LoadConfig(write(`{
  "enabled": true, // 行尾注释
  /* 块注释 */
  "executablePath": "C://x//chrome.exe"
  // "model": "magpie/kiro/grok-4.7"
}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "" || cfg.ExecutablePath != "C://x//chrome.exe" {
		t.Fatalf("commented: model=%q exe=%q", cfg.Model, cfg.ExecutablePath)
	}
	cfg, err = LoadConfig(write(`{
  "enabled": true,
  "model": "magpie/kiro/grok-4.7" // 切换到 Kiro
}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "magpie/kiro/grok-4.7" {
		t.Fatalf("uncommented: model=%q", cfg.Model)
	}
}

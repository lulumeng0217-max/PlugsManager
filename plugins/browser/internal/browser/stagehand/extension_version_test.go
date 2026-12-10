package stagehand

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sh "github.com/browserbase/stagehand/packages/sdk-go/v4"
)

func zipWith(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtensionVersionFromArchive(t *testing.T) {
	got, err := extensionVersionFromArchive(zipWith(t, map[string]string{
		"manifest.json":     `{"manifest_version":3,"version":" 1.2.0 "}`,
		"service-worker.js": "",
	}))
	if err != nil || got != "1.2.0" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := extensionVersionFromArchive(zipWith(t, map[string]string{"a.js": ""})); err == nil {
		t.Fatal("缺 manifest.json 应报错")
	}
	if _, err := extensionVersionFromArchive([]byte("not a zip")); err == nil {
		t.Fatal("非 zip 应报错")
	}
}

// 内嵌的扩展必须能读出版本，否则比对永远被跳过。
func TestBundledExtensionVersion(t *testing.T) {
	if v := bundledExtensionVersion(); v == "" {
		t.Fatal("SDK 内嵌扩展读不出 version")
	}
}

func TestExtensionMismatch(t *testing.T) {
	cases := []struct {
		shell, plugin string
		want          bool
	}{
		{"1.2.0", "1.2.0", false},
		{"", "1.2.0", false}, // 旧壳不上报
		{"1.2.0", "", false},
		{"1.1.0", "1.2.0", true},
	}
	for _, c := range cases {
		got := extensionMismatch(c.shell, c.plugin)
		if (got != "") != c.want {
			t.Errorf("extensionMismatch(%q, %q) = %q", c.shell, c.plugin, got)
		}
		if c.want && (!strings.Contains(got, c.shell) || !strings.Contains(got, c.plugin)) {
			t.Errorf("提示里应带两个版本：%q", got)
		}
	}
}

func TestWithExtensionHint(t *testing.T) {
	base := errors.New("init failed")
	if got := withExtensionHint(base, "1.2.0", "1.2.0"); got != base {
		t.Fatalf("版本一致时不应改写错误：%v", got)
	}
	got := withExtensionHint(base, "1.1.0", "1.2.0")
	if !errors.Is(got, base) || !strings.Contains(got.Error(), "v1.1.0") {
		t.Fatalf("版本不同应补提示并保留原错误：%v", got)
	}
	incompatible := &sh.RuntimeIncompatibleError{Reason: "protocol-major-mismatch"}
	got = withExtensionHint(incompatible, "", "1.2.0")
	var target *sh.RuntimeIncompatibleError
	if !errors.As(got, &target) || !strings.Contains(got.Error(), "协议不兼容") {
		t.Fatalf("协议不兼容时即使旧壳不报版本也要提示：%v", got)
	}
	if withExtensionHint(nil, "1.1.0", "1.2.0") != nil {
		t.Fatal("nil 应原样返回")
	}
}

func TestExtractArchiveTo(t *testing.T) {
	// 正常：manifest.json 在根
	dir := t.TempDir()
	got, err := extractArchiveTo(zipWith(t, map[string]string{
		"manifest.json":     `{"manifest_version":3,"name":"stagehand","version":"1.2.0"}`,
		"service-worker.js": "// sw",
		"sub/content.js":    "// cs",
	}), dir)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if got != dir {
		t.Fatalf("root = %q, want %q", got, dir)
	}
	if _, err := os.Stat(filepath.Join(got, "manifest.json")); err != nil {
		t.Fatalf("manifest.json 没解出来: %v", err)
	}
	if _, err := os.Stat(filepath.Join(got, "sub", "content.js")); err != nil {
		t.Fatalf("子目录文件没解出来: %v", err)
	}

	// 单一包裹目录：返回那一层
	wrapped := t.TempDir()
	got, err = extractArchiveTo(zipWith(t, map[string]string{
		"extension/manifest.json": `{"manifest_version":3,"name":"stagehand","version":"1.2.0"}`,
	}), wrapped)
	if err != nil {
		t.Fatalf("wrapped extract: %v", err)
	}
	if filepath.Base(got) != "extension" {
		t.Fatalf("wrapped root = %q", got)
	}

	// 没有 manifest.json / 空包 / 越界路径都要报错
	if _, err := extractArchiveTo(zipWith(t, map[string]string{"a.js": ""}), t.TempDir()); err == nil {
		t.Fatal("缺 manifest.json 应报错")
	}
	if _, err := extractArchiveTo(nil, t.TempDir()); err == nil {
		t.Fatal("空包应报错")
	}
	if _, err := extractArchiveTo(zipWith(t, map[string]string{"../evil.js": "x"}), t.TempDir()); err == nil {
		t.Fatal("越界路径应报错")
	}
}

// SDK 内嵌的扩展必须真的能解出来（壳要拿这个目录去装），且版本和 bundledExtensionVersion 一致。
func TestExtractBundledExtension(t *testing.T) {
	dir, err := extractExtensionArchive(t.TempDir())
	if err != nil {
		t.Fatalf("extract bundled: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("读 manifest.json: %v", err)
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("解析 manifest.json: %v", err)
	}
	if v := bundledExtensionVersion(); manifest.Version != v {
		t.Fatalf("解出来的版本 %q != bundledExtensionVersion() %q", manifest.Version, v)
	}
}

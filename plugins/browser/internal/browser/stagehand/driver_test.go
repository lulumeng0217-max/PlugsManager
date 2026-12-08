package stagehand_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// TestLaunchRejectsRelativeUserDataDir 保证相对 profile 路径在启动 Chrome 前就报错。
// Chrome 对这类路径既不建 profile 也不开调试端口，否则只能等到一轮超时。
func TestLaunchRejectsRelativeUserDataDir(t *testing.T) {
	gen := browser.GenerateFunc(func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
		return browser.GenerateResponse{Text: "{}"}, nil
	})
	driver := stagehand.NewDriver(stagehand.Options{})
	_, err := driver.Launch(context.Background(), browser.LaunchConfig{
		UserDataDir: filepath.Join("relative", "profile"),
		Generate:    gen,
	})
	if err == nil || !strings.Contains(err.Error(), "绝对路径") {
		t.Fatalf("Launch err = %v, want absolute-path error", err)
	}
}

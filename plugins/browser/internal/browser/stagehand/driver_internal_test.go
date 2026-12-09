package stagehand

import (
	"errors"
	"fmt"
	"testing"

	sh "github.com/browserbase/stagehand/packages/sdk-go/v4"
)

// TestParseScrollPercent 保证 observe 给出的 "50" / "50%" 都能被确定性回放。
func TestParseScrollPercent(t *testing.T) {
	cases := []struct {
		args []string
		want sh.ScrollPercent
		ok   bool
	}{
		{args: []string{"50"}, want: sh.NumericScrollPercent(50), ok: true},
		{args: []string{" 0 "}, want: sh.NumericScrollPercent(0), ok: true},
		{args: []string{"50%"}, want: sh.NamedScrollPercent("50%"), ok: true},
		{args: []string{""}, ok: false},
		{args: []string{"half"}, ok: false},
		{args: []string{"%50"}, ok: false},
		{args: nil, ok: false},
	}
	for _, c := range cases {
		got, ok := parseScrollPercent(c.args)
		if ok != c.ok {
			t.Fatalf("parseScrollPercent(%q) ok = %v, want %v", c.args, ok, c.ok)
		}
		if ok && got != c.want {
			t.Fatalf("parseScrollPercent(%q) = %#v, want %#v", c.args, got, c.want)
		}
	}
}

// TestExtensionStuck 只有「扩展单例卡住」这几类错误才值得重启扩展再试。
func TestExtensionStuck(t *testing.T) {
	cases := map[string]bool{
		"stagehand: 初始化失败: Stagehand initialization is already in progress": true,
		"stagehand: 初始化失败: A Stagehand instance is already initialized":     true,
		"stagehand: 连接桌面壳 CDP 失败: connection refused":                        false,
	}
	for msg, want := range cases {
		if got := extensionStuck(errors.New(msg)); got != want {
			t.Errorf("extensionStuck(%q) = %v, want %v", msg, got, want)
		}
	}
	if !extensionStuck(fmt.Errorf("stagehand: 初始化超过 20s 没有完成: %w", errInitTimeout)) {
		t.Error("init timeout must count as stuck")
	}
}
package stagehand

import (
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

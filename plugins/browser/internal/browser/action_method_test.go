package browser

import "testing"

// TestCanonicalActMethod 保证 observe 的 camelCase、flow 的下划线写法都落到同一套内部 method。
func TestCanonicalActMethod(t *testing.T) {
	cases := map[string]string{
		"":                         "click",
		"click":                    "click",
		"doubleClick":              "double_click",
		"double_click":             "double_click",
		"selectOptionFromDropdown": "select",
		"select":                   "select",
		"scrollTo":                 "scroll_to",
		"scroll_to":                "scroll_to",
		"nextChunk":                "next_chunk",
		"prev_chunk":               "prev_chunk",
		"press":                    "press",
	}
	for in, want := range cases {
		got, ok := canonicalActMethod(in)
		if !ok || got != want {
			t.Fatalf("canonicalActMethod(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	if _, ok := canonicalActMethod("teleport"); ok {
		t.Fatal("canonicalActMethod 接受了未知 method")
	}
}

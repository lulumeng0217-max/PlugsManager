package browser

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// init 把 dry-run 等 SPA 渲染的窗口调小：单测里的假驱动没有异步渲染，
// 8s 的空等只会拖慢测试。
func init() { dryRunSelectorWait = 50 * time.Millisecond }

func TestValidateFlowRejectsUnknownVars(t *testing.T) {
	f := &Flow{
		Version: 1,
		Name:    "demo",
		Steps: []FlowStep{
			{ID: "fill", Do: "fill", Selector: "#q", Value: "%keyword%"},
		},
	}
	if err := ValidateFlow(f, nil); err == nil || !strings.Contains(err.Error(), "keyword") {
		t.Fatalf("ValidateFlow = %v, want unknown var error", err)
	}
	if err := ValidateFlow(f, map[string]string{"keyword": "Home"}); err != nil {
		t.Fatalf("ValidateFlow with var: %v", err)
	}
}

func TestValidateFlowRejectsNestedForeach(t *testing.T) {
	f := &Flow{
		Version: 1,
		Name:    "demo",
		Steps: []FlowStep{{
			ID: "loop", Do: "foreach", From: "list",
			Foreach: &FlowLoop{
				From: "list", As: "item",
				Steps: []FlowStep{{
					ID: "inner", Do: "foreach", From: "item",
					Foreach: &FlowLoop{From: "item", As: "sub", Steps: []FlowStep{{ID: "x", Do: "goto", URL: "https://a/"}}},
				}},
			},
		}},
	}
	if err := ValidateFlow(f, nil); err == nil || !strings.Contains(err.Error(), "嵌套") {
		t.Fatalf("ValidateFlow = %v, want nested foreach error", err)
	}
}

func TestRenderVars(t *testing.T) {
	got, err := RenderVars("在 %box% 输入 %keyword%", map[string]string{"box": "搜索框", "keyword": "Home"})
	if err != nil || got != "在 搜索框 输入 Home" {
		t.Fatalf("RenderVars = %q, %v", got, err)
	}
	if _, err := RenderVars("%missing%", nil); err == nil {
		t.Fatal("缺变量应当报错")
	}
}

func TestValidateFlowAllowsFallbackOnlyStep(t *testing.T) {
	f := &Flow{
		Version: 1,
		Name:    "demo",
		Steps: []FlowStep{{
			ID: "open", Do: "click",
			Fallback: &FlowFallback{Act: "点击侧边栏的 Content Manage"},
		}},
	}
	if err := ValidateFlow(f, nil); err != nil {
		t.Fatalf("只有 fallback.act 的步骤应当合法: %v", err)
	}
	// 既没有 selector 也没有 fallback.act → 无法执行，必须拦下。
	f.Steps[0].Fallback = nil
	if err := ValidateFlow(f, nil); err == nil {
		t.Fatal("没有 selector 也没有 fallback.act 应当报错")
	}
}

func TestIntentHashCoversFallbackAct(t *testing.T) {
	a := FlowStep{ID: "open", Do: "click", Fallback: &FlowFallback{Act: "点击 Content Manage"}}
	b := FlowStep{ID: "open", Do: "click", Fallback: &FlowFallback{Act: "点击 Tour Manage"}}
	if intentHash(a) == intentHash(b) {
		t.Fatal("fallback.act 变了，intentHash 必须跟着变，否则旧 lock 会被错误复用")
	}
	// 同一意图 → 同一个 hash（lock 命中）。
	if intentHash(a) != intentHash(FlowStep{ID: "other", Do: "click", Fallback: &FlowFallback{Act: "点击 Content Manage"}}) {
		t.Fatal("相同意图应当得到同一个 intentHash")
	}
}

func TestFlowLockApplyAndLearn(t *testing.T) {
	l := &flowLock{Version: 1, Entries: map[string]flowLockEntry{}}
	st := FlowStep{ID: "click", Do: "click", Selector: "#btn"}
	fp := flowFingerprint{Host: "example.com", Path: "/"}

	if _, ok := l.Apply(st, fp); ok {
		t.Fatal("空 lock 不应命中")
	}

	actions := []ObserveAction{{Selector: "#btn", Method: "click"}}
	l.Learn(st, fp, actions, "authored")
	got, ok := l.Apply(st, fp)
	if !ok || len(got) != 1 || got[0].Selector != "#btn" {
		t.Fatalf("Apply = %+v, %v", got, ok)
	}

	// 作者改了这一步（selector 变了）→ intent 变化，旧记录失效。
	changed := st
	changed.Selector = "#other"
	if _, ok := l.Apply(changed, fp); ok {
		t.Fatal("intent 变化后不应命中")
	}

	// 页面换了 host → 指纹不一致，不应命中。
	if _, ok := l.Apply(st, flowFingerprint{Host: "other.com", Path: "/"}); ok {
		t.Fatal("指纹变化后不应命中")
	}

	// 连续两次回放失败 → 条目被丢掉，回到 fallback。
	l.NoteFailure(st)
	if _, ok := l.Apply(st, fp); !ok {
		t.Fatal("第一次失败不应丢条目")
	}
	l.NoteFailure(st)
	if _, ok := l.Apply(st, fp); ok {
		t.Fatal("连续两次失败应当丢掉条目")
	}
}

func TestLockPath(t *testing.T) {
	cases := map[string]string{
		"a/cms.flow.json": "a/cms.lock.json",
		"cms.json":        "cms.lock.json",
	}
	for in, want := range cases {
		if got := LockPath(in); got != want {
			t.Errorf("LockPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractCacheKeyChangesWithInstruction(t *testing.T) {
	schema := json.RawMessage(`{"type":"object"}`)
	a := extractCacheKey("https://a/", "t", "抽取标题", "", schema)
	b := extractCacheKey("https://a/", "t", "抽取正文", "", schema)
	if a == b {
		t.Fatal("instruction 变化应当换 key")
	}
	if a != extractCacheKey("https://a/", "t", "抽取标题", "", schema) {
		t.Fatal("同输入应当得到同一个 key")
	}
}

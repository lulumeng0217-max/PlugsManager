package browser_test

import (
	"strings"
	"testing"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

func click(sel, act string) browser.FlowStep {
	st := browser.FlowStep{Do: "click", Selector: sel}
	if act != "" {
		st.Fallback = &browser.FlowFallback{Act: act}
	}
	return st
}

func dos(steps []browser.FlowStep) string {
	parts := make([]string, 0, len(steps))
	for _, st := range steps {
		s := st.Do
		switch {
		case st.Selector != "":
			s += ":" + st.Selector
		case st.URL != "":
			s += ":" + st.URL
		case st.Navigation != "":
			s += ":" + st.Navigation
		case st.Do == "viewport":
			s += ":" + map[int]string{1440: "1440", 1800: "1800", 1920: "1920"}[st.Width]
		case st.Expression != "":
			s += ":" + st.Expression
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func TestCleanFlowStepsDropsNoise(t *testing.T) {
	steps := []browser.FlowStep{
		{Do: "goto", URL: "https://cms.example/#/page/"}, // 和 start 相同
		{Do: "screenshot", Format: "png"},
		{Do: "viewport", Width: 1440, Height: 900}, // 被下一次视口覆盖
		{Do: "wait", Expression: "a"},             // 被下一次等待覆盖
		{Do: "viewport", Width: 1800, Height: 1000},
		{Do: "wait", Expression: "b"},
		click("#menu", "点菜单"),
		{Do: "screenshot"},
		click("#grid", "点九宫格"), // 重试：下一步是同一个 selector
		click("#grid", "再点一次九宫格"),
		{Do: "goto", URL: "https://cms.example/#/other"}, // 没操作就又导航
		{Do: "wait", State: "networkidle"},
		{Do: "goto", Navigation: "reload"},
		click("", "点 Edit"), // 只有指令：指令相同算重试
		click("", "点 Edit"),
		{Do: "fill", Selector: "#title", Value: "%title%"},
		click("#save", ""),
		{Do: "screenshot", Format: "pdf"},          // PDF 是交付物
		{Do: "viewport", Width: 1440, Height: 900}, // 收尾改回去
	}
	out, removed := browser.CleanFlowSteps(steps, "https://cms.example/#/page")

	want := "viewport:1800 wait:b click:#menu click:#grid goto:reload click fill:#title click:#save screenshot"
	if got := dos(out); got != want {
		t.Fatalf("steps =\n  %s\nwant\n  %s\nremoved: %v", got, want, removed)
	}
	if len(removed) != len(steps)-len(out) {
		t.Fatalf("removed %d reasons for %d dropped steps", len(removed), len(steps)-len(out))
	}
	for i, st := range out {
		if st.ID != "s"+itoa(i+1) {
			t.Fatalf("ids not renumbered: %v", st.ID)
		}
	}
	// 留下的是最后一次重试（它的指令）。
	if out[3].Fallback == nil || out[3].Fallback.Act != "再点一次九宫格" {
		t.Fatalf("kept the wrong retry: %+v", out[3])
	}
}

func TestCleanFlowStepsKeepsDistinctActions(t *testing.T) {
	steps := []browser.FlowStep{
		click("#a", "点 A"),
		click("#b", "点 B"),
		click("", "点 C"),
		click("", "点 D"),
		{Do: "extract", Instruction: "读标题"},
		{Do: "extract", Instruction: "读价格"},
		{Do: "wait", Expression: "done"}, // 末尾的等待：可能是在等保存完成，保留
	}
	out, removed := browser.CleanFlowSteps(steps, "")
	if len(out) != len(steps) || len(removed) != 0 {
		t.Fatalf("distinct steps must survive: out=%s removed=%v", dos(out), removed)
	}
}

func itoa(n int) string {
	const digits = "0123456789"
	if n < 10 {
		return string(digits[n])
	}
	return itoa(n/10) + string(digits[n%10])
}

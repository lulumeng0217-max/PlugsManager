package browser

import (
	"strings"
	"testing"

	"gitee.com/meng-cl/goagent/agent"
)

func recCall(tool, args string) agent.Message {
	return agent.Message{Role: agent.MessageAssistant, ToolName: tool, Arguments: args}
}

func recResult(ok bool, meta string) agent.Message {
	return agent.Message{Role: agent.MessageTool, ToolSuccess: &ok, Meta: meta}
}

// 拖拽与视口也要能被录回 flow：drag 带 to，viewport 带 width/height。
func TestBuildFlowRecordsDragAndViewport(t *testing.T) {
	msgs := []agent.Message{
		recCall("browser_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("browser_viewport", `{"width":390,"height":844}`), recResult(true, ""),
		recCall("browser_act", `{"instruction":"把封面拖到第一位","selector":"#cover","method":"drag","arguments":["#slot-1"]}`),
		recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "dragdemo", 0)
	f, skipped := rec.Flow, len(rec.Skipped)
	if skipped != 0 || len(f.Steps) != 2 {
		t.Fatalf("steps = %+v skipped=%d", f.Steps, skipped)
	}
	if st := f.Steps[0]; st.Do != "viewport" || st.Width != 390 || st.Height != 844 {
		t.Fatalf("viewport step = %+v", st)
	}
	if st := f.Steps[1]; st.Do != "drag" || st.Selector != "#cover" || st.To != "#slot-1" {
		t.Fatalf("drag step = %+v", st)
	}
	if err := ValidateFlow(f, nil); err != nil {
		t.Fatalf("录出来的 flow 应该能通过校验: %v", err)
	}
}

// wait / upload / screenshot / navigation 都要能录回 flow。
func TestBuildFlowRecordsWaitUploadScreenshotAndNavigation(t *testing.T) {
	msgs := []agent.Message{
		recCall("browser_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("browser_open", `{"navigation":"reload"}`), recResult(true, ""),
		recCall("browser_wait", `{"mode":"load","load_state":"networkidle","timeout_ms":45000}`), recResult(true, ""),
		recCall("browser_wait", `{"mode":"selector","selector":"#saved","state":"visible"}`), recResult(true, ""),
		recCall("browser_upload", `{"selector":"input[type=file]","paths":["C:/ws/cover.png"]}`), recResult(true, ""),
		recCall("browser_act", `{"instruction":"保存","selector":"#save","method":"click"}`), recResult(true, ""),
		recCall("browser_screenshot", `{"full_page":false,"format":"png"}`), recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "media", 0)
	f := rec.Flow
	if len(rec.Skipped) != 0 {
		t.Fatalf("skipped = %v", rec.Skipped)
	}
	wantDo := []string{"goto", "wait", "waitfor", "upload", "click", "screenshot"}
	if len(f.Steps) != len(wantDo) {
		t.Fatalf("steps = %+v", f.Steps)
	}
	for i, do := range wantDo {
		if f.Steps[i].Do != do {
			t.Fatalf("steps[%d].Do = %q, want %q", i, f.Steps[i].Do, do)
		}
	}
	if st := f.Steps[0]; st.Navigation != "reload" || st.URL != "" {
		t.Fatalf("navigation step = %+v", st)
	}
	if st := f.Steps[1]; st.State != "networkidle" || st.TimeoutMS != 45000 {
		t.Fatalf("load wait = %+v", st)
	}
	if st := f.Steps[2]; st.Selector != "#saved" || st.State != "visible" {
		t.Fatalf("selector wait = %+v", st)
	}
	if st := f.Steps[3]; len(st.Values) != 1 || st.Values[0] != "C:/ws/cover.png" {
		t.Fatalf("upload = %+v", st)
	}
	if st := f.Steps[5]; st.FullPage == nil || *st.FullPage || st.Format != "png" {
		t.Fatalf("screenshot = %+v", st)
	}
	if err := ValidateFlow(f, nil); err != nil {
		t.Fatalf("录出来的 flow 应该能通过校验: %v", err)
	}
}

// extract 的 schema / 作用域 / 视觉开关要一起录；变量收进 flow.vars（值留空）。
func TestBuildFlowKeepsExtractScopeAndVariables(t *testing.T) {
	msgs := []agent.Message{
		recCall("browser_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("browser_extract", `{"instruction":"抽订单","fields":{"id":"string","total":"number"},"within":"#table","ignore":["nav"],"visual":true}`),
		recResult(true, ""),
		recCall("browser_act", `{"instruction":"用 %password% 登录","selector":"#pw","method":"fill","arguments":["%password%"]}`),
		recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "orders", 0)
	if len(rec.Flow.Steps) != 2 {
		t.Fatalf("steps = %+v", rec.Flow.Steps)
	}
	ex := rec.Flow.Steps[0]
	if len(ex.Schema) == 0 || !strings.Contains(string(ex.Schema), `"total"`) {
		t.Fatalf("extract schema = %s", ex.Schema)
	}
	if ex.Within != "#table" || len(ex.Ignore) != 1 || !ex.Visual {
		t.Fatalf("extract scope = %+v", ex)
	}
	if len(rec.Variables) != 1 || rec.Variables[0] != "password" {
		t.Fatalf("variables = %v", rec.Variables)
	}
	if got := rec.Flow.Vars["password"]; got != "" {
		t.Fatalf("变量占位应为空值，实际 %q", got)
	}
	if err := ValidateFlow(rec.Flow, nil); err != nil {
		t.Fatalf("带变量的 flow 应该能通过校验: %v", err)
	}
}

// 录不了的要说明原因：多标签、坐标拖拽。
func TestBuildFlowReportsSkippedReasons(t *testing.T) {
	msgs := []agent.Message{
		recCall("browser_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("browser_tabs", `{"operation":"new"}`), recResult(true, ""),
		recCall("browser_act", `{"instruction":"拖到画布","selector":"#knob","method":"drag","arguments":["120","340"]}`),
		recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "skip", 0)
	if len(rec.Flow.Steps) != 0 {
		t.Fatalf("steps = %+v", rec.Flow.Steps)
	}
	if len(rec.Skipped) != 2 {
		t.Fatalf("skipped = %v", rec.Skipped)
	}
	joined := strings.Join(rec.Skipped, "\n")
	if !strings.Contains(joined, "browser_tabs") || !strings.Contains(joined, "坐标") {
		t.Fatalf("跳过原因不完整: %v", rec.Skipped)
	}
}

// 只写了自然语言指令的 act：用结果里实际执行的 fill + 值，而不是录成 click。
func TestBuildFlowUsesActualActActions(t *testing.T) {
	msgs := []agent.Message{
		recCall("browser_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("browser_act", `{"instruction":"把 Title 改成 333test"}`),
		recResult(true, `{"success":true,"actions":[{"selector":"xpath=/html/body/input[1]","method":"fill","arguments":["333test"]}]}`),
		recCall("browser_act", `{"instruction":"点击保存"}`),
		recResult(true, `{"actions":[{"selector":"#save","method":"click"}]}`),
		// 没有 actions（旧记录）：退回按参数录成 click + 兜底指令。
		recCall("browser_act", `{"instruction":"关闭提示"}`), recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "demo", 0)
	f, skipped := rec.Flow, len(rec.Skipped)
	if skipped != 0 || len(f.Steps) != 3 {
		t.Fatalf("steps = %+v skipped=%d", f.Steps, skipped)
	}
	fill := f.Steps[0]
	if fill.Do != "fill" || fill.Value != "333test" || fill.Selector == "" || fill.Fallback == nil {
		t.Fatalf("fill step = %+v", fill)
	}
	if f.Steps[1].Do != "click" || f.Steps[1].Selector != "#save" {
		t.Fatalf("click step = %+v", f.Steps[1])
	}
	if f.Steps[2].Do != "click" || f.Steps[2].Selector != "" || f.Steps[2].Fallback == nil {
		t.Fatalf("fallback step = %+v", f.Steps[2])
	}
	if f.Steps[0].ID != "s1" || f.Steps[2].ID != "s3" {
		t.Fatalf("ids = %s %s", f.Steps[0].ID, f.Steps[2].ID)
	}
}

// Dock 模式下页面由宿主的 dock_open / dock_navigate 打开:录制要把它们当成 browser_open 一样录。
func TestBuildFlowRecordsDockOpenAndNavigate(t *testing.T) {
	msgs := []agent.Message{
		recCall("dock_open", `{"url":"https://cms.example/"}`), recResult(true, ""),
		recCall("dock_navigate", `{"id":"T1","url":"https://cms.example/list"}`), recResult(true, ""),
		recCall("dock_navigate", `{"id":"T1","action":"reload"}`), recResult(true, ""),
		recCall("dock_tabs", `{}`), recResult(true, ""),
		recCall("dock_close", `{"id":"T1"}`), recResult(true, ""),
	}
	rec := BuildFlowFromMessages(msgs, "dockdemo", 0)
	f := rec.Flow
	if f.Start != "https://cms.example/" {
		t.Fatalf("start = %q", f.Start)
	}
	if len(f.Steps) != 2 || f.Steps[0].Do != "goto" || f.Steps[0].URL != "https://cms.example/list" ||
		f.Steps[1].Do != "goto" || f.Steps[1].Navigation != "reload" {
		t.Fatalf("steps = %+v", f.Steps)
	}
	if len(rec.Skipped) != 1 || !strings.Contains(rec.Skipped[0], "dock_close") {
		t.Fatalf("skipped = %v", rec.Skipped)
	}
}
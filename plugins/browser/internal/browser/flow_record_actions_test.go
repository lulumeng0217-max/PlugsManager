package browser

import (
	"testing"

	"goagent/agent"
)

func recCall(tool, args string) agent.Message {
	return agent.Message{Role: agent.MessageAssistant, ToolName: tool, Arguments: args}
}

func recResult(ok bool, meta string) agent.Message {
	return agent.Message{Role: agent.MessageTool, ToolSuccess: &ok, Meta: meta}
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
	f, skipped := BuildFlowFromMessages(msgs, "demo", 0)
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

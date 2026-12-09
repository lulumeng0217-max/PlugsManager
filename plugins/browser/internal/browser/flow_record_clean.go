package browser

import (
	"fmt"
	"strings"
)

// 录制清洗：BuildFlowFromMessages 是逐条照抄（截图、调视口、重复点击、来回导航都会进 flow），
// 这里在它之后做一遍确定性的精简，只删「对回放结果没有影响」的步骤，不改、不新增步骤。
//
// 判断不了语义的不动：不同指令的连续点击、开了又关的抽屉、探索用的 extract 都保留，
// 这类需要理解任务目标才能删，留给后续的模型提炼。

// CleanFlowSteps 返回精简后的步骤和每条被删步骤的原因（按原顺序）。
// start 是 flow 的起始 URL：开头紧跟着又打开同一个地址的 goto 会被删掉。
func CleanFlowSteps(steps []FlowStep, start string) ([]FlowStep, []string) {
	var removed []string
	drop := func(st FlowStep, why string) {
		removed = append(removed, fmt.Sprintf("%s：%s", describeStep(st), why))
	}

	// 截图只是给人 / 模型看的，回放不需要；PDF 是交付物，保留。
	out := make([]FlowStep, 0, len(steps))
	for _, st := range steps {
		if st.Do == "screenshot" && st.Format != "pdf" {
			drop(st, "截图只用于查看，回放不需要")
			continue
		}
		out = append(out, st)
	}

	// 其余规则互相影响（删掉一步后，前后两步可能变成相邻的重复），反复跑到不再变化。
	for {
		next, changed := cleanPass(out, start, drop)
		out = next
		if !changed {
			break
		}
	}

	// 删过步骤后重新编号，flow 里的 id 保持 s1..sN 连续。
	for i := range out {
		out[i].ID = fmt.Sprintf("s%d", i+1)
	}
	return out, removed
}

func cleanPass(steps []FlowStep, start string, drop func(FlowStep, string)) ([]FlowStep, bool) {
	keep := make([]bool, len(steps))
	for i := range keep {
		keep[i] = true
	}
	changed := false
	remove := func(i int, why string) {
		if keep[i] {
			keep[i] = false
			changed = true
			drop(steps[i], why)
		}
	}

	// nextInteraction 返回 i 之后第一个「会改变页面」的步骤下标；没有返回 -1。
	nextInteraction := func(i int) int {
		for j := i + 1; j < len(steps); j++ {
			if isInteraction(steps[j]) {
				return j
			}
		}
		return -1
	}
	// nextOfKind 返回 i 之后、下一个交互之前，第一个满足 match 的步骤下标。
	nextBeforeInteraction := func(i int, match func(FlowStep) bool) int {
		for j := i + 1; j < len(steps); j++ {
			if match(steps[j]) {
				return j
			}
			if isInteraction(steps[j]) {
				return -1
			}
		}
		return -1
	}

	currentURL := start
	interacted := false
	for i, st := range steps {
		switch {
		case isNavigation(st):
			// 开头又打开一次起始页：Start 已经打开它了。
			if !interacted && st.Navigation == "" && sameURL(st.URL, currentURL) {
				remove(i, "和起始页相同，重复打开")
				continue
			}
			// 导航后没做任何操作又导航了：前一次没有作用。
			if j := nextBeforeInteraction(i, isNavigation); j >= 0 {
				remove(i, "之后没有操作就又导航了，这次导航没有作用")
				continue
			}
			if st.URL != "" {
				currentURL = st.URL
			}

		case isWait(st):
			// 等待之后紧跟导航或另一个等待：页面马上要变 / 只需要最后那次等待。
			if j := nextBeforeInteraction(i, func(s FlowStep) bool { return isNavigation(s) || isWait(s) }); j >= 0 {
				if isNavigation(steps[j]) {
					remove(i, "之后紧跟导航，这次等待没有作用")
				} else {
					remove(i, "连续等待只保留最后一次")
				}
				continue
			}

		case st.Do == "viewport":
			// 视口只在下一次操作前生效：中间又改了一次就只留最后的；后面没有操作了就是收尾的「改回去」。
			if j := nextBeforeInteraction(i, func(s FlowStep) bool { return s.Do == "viewport" }); j >= 0 {
				remove(i, "之后没有操作就又改了视口，只保留最后一次")
				continue
			}
			if nextInteraction(i) < 0 {
				remove(i, "后面没有操作了，收尾改视口对回放结果没有影响")
				continue
			}

		case isClick(st):
			interacted = true
			// 紧挨着的下一步是同一个目标的点击：前面那次是重试。
			if i+1 < len(steps) && isClick(steps[i+1]) && sameTarget(st, steps[i+1]) {
				remove(i, "紧接着又点了同一个目标，视为重试，只保留最后一次")
				continue
			}

		case st.Do == "extract":
			if i+1 < len(steps) && steps[i+1].Do == "extract" && sameExtract(st, steps[i+1]) {
				remove(i, "紧接着又做了一次相同的抽取，只保留最后一次")
				continue
			}

		default:
			if isInteraction(st) {
				interacted = true
			}
		}
	}

	if !changed {
		return steps, false
	}
	out := make([]FlowStep, 0, len(steps))
	for i, st := range steps {
		if keep[i] {
			out = append(out, st)
		}
	}
	return out, true
}

func isNavigation(st FlowStep) bool { return st.Do == "goto" }

func isWait(st FlowStep) bool { return st.Do == "wait" || st.Do == "waitfor" }

func isClick(st FlowStep) bool { return st.Do == "click" || st.Do == "double_click" }

// isInteraction 报告步骤会不会改变页面或产出结果：导航、等待、视口、截图都不算。
func isInteraction(st FlowStep) bool {
	switch st.Do {
	case "goto", "wait", "waitfor", "viewport", "screenshot":
		return false
	}
	return true
}

// sameTarget：有 selector 比 selector；都只有自然语言指令时比指令原文。
func sameTarget(a, b FlowStep) bool {
	if a.Selector != "" || b.Selector != "" {
		return a.Selector != "" && a.Selector == b.Selector
	}
	return fallbackAct(a) != "" && fallbackAct(a) == fallbackAct(b)
}

func sameExtract(a, b FlowStep) bool {
	return a.Instruction == b.Instruction && a.Within == b.Within && string(a.Schema) == string(b.Schema)
}

// sameURL 忽略末尾斜杠的差别（https://a/ 和 https://a 是同一个页面）。
func sameURL(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// describeStep 给清洗报告用的一行摘要。
func describeStep(st FlowStep) string {
	switch {
	case st.Do == "goto" && st.Navigation != "":
		return "goto(" + st.Navigation + ")"
	case st.Do == "goto":
		return "goto " + truncateRunes(st.URL, 60)
	case st.Do == "viewport":
		return fmt.Sprintf("viewport %dx%d", st.Width, st.Height)
	case st.Do == "screenshot":
		return "screenshot"
	case st.Do == "extract":
		return "extract " + truncateRunes(st.Instruction, 40)
	case st.Do == "wait" && st.Expression != "":
		return "wait " + truncateRunes(st.Expression, 40)
	case st.Do == "wait":
		return "wait " + st.State
	case st.Do == "waitfor":
		return "waitfor " + truncateRunes(st.Selector, 40)
	}
	target := st.Selector
	if act := fallbackAct(st); act != "" {
		target = act
	}
	return st.Do + " " + truncateRunes(target, 40)
}

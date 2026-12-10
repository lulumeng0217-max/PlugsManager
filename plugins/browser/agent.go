package main

// 本文件声明 browser 插件贡献的子 Agent:用户在输入框 @browser,或在对话里让模型
// dispatch_agent 派发,都会得到一个只拿得到 browser_* 工具的独立上下文。
//
// 为什么是子 Agent 而不是让主 Agent 直接调工具:多步网页操作会产生大量 observe /
// act / screenshot 快照,放在主上下文里会迅速挤掉真正要做的任务;子 Agent 只回最终报告。
// 提示词放在 agent.md,因为它必须自包含:子 Agent 的系统提示词由 Definition.Prompt 替换,
// 不会带上宿主给主 Agent 的插件说明段。

import (
	_ "embed"

	"gitee.com/meng-cl/goagent/plugins/sdk"
)

//go:embed agent.md
var browserAgentPrompt string

//go:embed agent.standalone.md
var browserAgentPromptStandalone string

// browserAgentTools 是子 Agent 的白名单,与 Manager.Register 登记的 browser_* 工具一致。
// 白名单在登记时只校验「已存在的工具」;browser 被 browser.json 关掉时工具不存在,
// 但那时 setup 也不会提供这个 Agent(见 plugin.setup)。
//
// 这里故意不写 recall_history:读被压缩/外置历史的取回入口由宿主统一注入
// (goagent 的 agent/subagent.go childTools),它不属于插件的业务能力。
// 写进白名单虽然不会报错(缺失的工具名在 Subset 时被忽略),但会让「browser_* =
// 本插件登记的工具」这条约定失真,也会让没实现该工具的宿主看起来像配置错误。
var browserAgentTools = []string{
	"browser_act",
	"browser_observe",
	"browser_extract",
	"browser_screenshot",
	"browser_wait",
	"browser_upload",
	"browser_viewport",
	"browser_flow",
	"browser_flow_batch",
	"browser_flow_record",
}

// dockTools 是宿主内置的 Dock 页面管理工具(goagent cmd/react/browser_tools.go);
// 有 Dock 时子 Agent 用它们开页面、换页面、关标签,不再有插件自己的 browser_open 等。
var dockTools = []string{"dock_open", "dock_tabs", "dock_navigate", "dock_close"}

// standaloneTabTools 是没有 Dock 时插件自己提供的标签工具(独立 Chrome)。
var standaloneTabTools = []string{"browser_open", "browser_tabs", "browser_close"}

// browserAgent 是插件向宿主声明的子 Agent 定义。MaxTurns 留出多步操作与重试的余量,
// 但低于宿主默认的 200,避免一个跑偏的任务无限点击。
func browserAgent(dock bool) sdk.Agent {
	tools, prompt := browserAgentTools, browserAgentPromptStandalone
	if dock {
		tools = append(append([]string(nil), dockTools...), browserAgentTools...)
		prompt = browserAgentPrompt
	} else {
		tools = append(append([]string(nil), standaloneTabTools...), browserAgentTools...)
	}
	return sdk.Agent{
		Name: "browser",
		Description: "Drives a real Chrome window to complete multi-step web tasks: open pages, click and fill forms, " +
			"extract data, and run or record saved browser flows. Use it for CMS or back-office automation so page " +
			"snapshots and retries stay out of the main context.",
		Tools:    tools,
		Prompt:   prompt,
		MaxTurns: 60,
	}
}

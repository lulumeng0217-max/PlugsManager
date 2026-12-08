// plugin-desktop 是桌面壳窗口能力的进程外插件：把 open_window / close_window 从宿主内建工具
// 挪到独立进程，用 plugins.yaml 启停，宿主核心不再包含任何 Electron 相关代码。
//
// 构建：
//
//	go build -o bin/plugin-desktop.exe ./plugins/desktop
//
// 挂载（goagent.json 的 plugins section）：
//
//	{
//	  "id": "desktop",
//	  "plugin": "desktop",
//	  "transport": "stdio-jsonrpc",
//	  "exec": { "command": ["plugin-desktop"] },
//	  "inject": ["tools"]
//	}
//
// 只有桌面壳里才有 GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN；缺失时插件不提供任何工具。
package main

import (
	"fmt"
	"os"

	"gitee.com/meng-cl/goagent/plugins/sdk"
)

func main() {
	if err := sdk.Serve(newPlugin()); err != nil {
		fmt.Fprintln(os.Stderr, "plugin-desktop:", err)
		os.Exit(1)
	}
}

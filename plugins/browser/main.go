// plugin-browser 是 browser 的进程外插件:agent/browser(Stagehand + Chrome)运行在独立进程里,
// 浏览器崩溃或卡死不会拖垮宿主。
//
// 它自己不碰 Electron:桌面壳的标签、扩展、CDP 端口由宿主通过 browser 服务提供
// (见 internal/browser/host.go)。没有这个服务(CLI 单跑)时回退独立 Chrome,
// 所以同一个插件既能接桌面 Dock,也能脱离应用运行 flow。
//
// 构建:
//
//	go build -o bin/plugin-browser.exe ./plugins/browser
//
// 挂载(goagent.json 的 plugins section):
//
//	{
//	  "id": "browser",
//	  "plugin": "browser",
//	  "transport": "stdio-jsonrpc",
//	  "exec": { "command": ["bin/plugin-browser.exe"] },
//	  "inject": ["tools", "llm"],
//	  "injectOptional": ["browser", "fsscope", "prompt", "subagents"],
//	  "config": { "configFile": "plugins/browser/browser.example.json" }
//	}
//
// browser.json 与环境变量 AIAGENT_BROWSER_CONFIG / AIAGENT_BROWSER_ENABLED / AIAGENT_BROWSER_MODEL
// 的含义与原来的进程内 browser 相同;相对路径按插件进程的工作目录(exec.dir,默认是宿主的工作目录)解析。
//
// 也可以不经宿主直接运行 flow:plugin-browser flow list|validate|run(见 flowcli.go)。
package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
	"gitee.com/meng-cl/goagent/plugins/sdk"
)

func main() {
	// plugin-browser flow ...:不经过宿主的 flow 命令行工具,见 flowcli.go。
	if len(os.Args) > 1 && os.Args[1] == "flow" {
		os.Exit(flowCLI{out: os.Stdout, errOut: os.Stderr}.run(os.Args[2:]))
	}
	err := sdk.Serve(newPlugin(Options{
		NewDriver: func() browser.Driver {
			return stagehand.NewDriver(stagehand.Options{Logger: slog.Default()})
		},
	}))
	if err != nil {
		fmt.Fprintln(os.Stderr, "plugin-browser:", err)
		os.Exit(1)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gitee.com/meng-cl/goagent/agent"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser/stagehand"
)

// flow 子命令:不经过宿主,直接在本进程里列出、校验、运行 flow 文件(CI / 本地调试用)。
//
//	plugin-browser flow list
//	plugin-browser flow validate <flow> [--var k=v ...]
//	plugin-browser flow run <flow> [--slot N] [--var k=v ...] [--dry-run] [--json] [--keep-tab] [--workspace DIR]
//
// 配置查找与插件模式相同(AIAGENT_BROWSER_CONFIG > 可执行文件旁/插件目录 > configs/ 兼容路径)。
// 独立运行时没有宿主的模型:只靠 selector 的步骤照常执行,需要模型兜底(fallback.act)的步骤会失败。
// 原来的 `react flow record`(从数据库里的会话消息录制)没有搬过来:插件不读宿主数据库,
// 录制请在对话里用 browser_flow_record 工具。

const flowUsage = `用法:
  plugin-browser flow list [--workspace DIR]
  plugin-browser flow validate <flow> [--var k=v ...] [--workspace DIR]
  plugin-browser flow run <flow> [--slot N] [--var k=v ...] [--dry-run] [--json] [--keep-tab] [--workspace DIR]

flow 名先找 <workspace>/flows/<name>.flow.json,再找 <flowsDir>/<name>.flow.json;也可以传绝对路径。
--workspace 默认是当前目录。
独立运行时没有模型:需要模型兜底(fallback.act)的步骤会失败;录制请在对话里用 browser_flow_record。
`

// flowCLI 是 flow 子命令的入口,返回进程退出码。
type flowCLI struct {
	out, errOut io.Writer
	// newDriver 创建浏览器驱动,默认 Stagehand;测试注入假驱动。
	newDriver func() browser.Driver
}

func (c flowCLI) run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(c.errOut, flowUsage)
		return 2
	}
	switch args[0] {
	case "list":
		return c.list(args[1:])
	case "validate":
		return c.validate(args[1:])
	case "run":
		return c.runFlow(args[1:])
	}
	fmt.Fprint(c.errOut, flowUsage)
	return 2
}

func (c flowCLI) fail(what string, err error) int {
	fmt.Fprintf(c.errOut, "%s: %v\n", what, err)
	return 1
}

func flowsDirOf(cfg browser.Config) string {
	if strings.TrimSpace(cfg.FlowsDir) == "" {
		return "flows"
	}
	return cfg.FlowsDir
}

// workspaceOrCwd 返回 --workspace 的值，省略时用当前目录。
func workspaceOrCwd(v string) string {
	if wd := strings.TrimSpace(v); wd != "" {
		return wd
	}
	wd, _ := os.Getwd()
	return wd
}

// listFlowFiles 按查找优先级列出 flow：工作区 flows/ 在前，全局目录里被同名遮住的不再列出。
func listFlowFiles(workspaceDir, flowsDir string) (paths []string, origin map[string]string) {
	origin = map[string]string{}
	seen := map[string]bool{}
	add := func(dir, label string) {
		if dir == "" {
			return
		}
		found, _ := filepath.Glob(filepath.Join(dir, "*.flow.json"))
		sort.Strings(found)
		for _, p := range found {
			name := strings.ToLower(strings.TrimSuffix(filepath.Base(p), ".flow.json"))
			if seen[name] {
				continue
			}
			seen[name] = true
			origin[p] = label
			paths = append(paths, p)
		}
	}
	wsFlows := browser.WorkspaceFlowsDir(workspaceDir)
	add(wsFlows, "workspace")
	if abs, err := filepath.Abs(flowsDir); err != nil || wsFlows == "" || !strings.EqualFold(abs, filepath.Clean(wsFlows)) {
		add(flowsDir, "global")
	}
	return paths, origin
}

func (c flowCLI) list(args []string) int {
	fs := flag.NewFlagSet("flow list", flag.ContinueOnError)
	fs.SetOutput(c.errOut)
	workspace := fs.String("workspace", "", "工作区目录(默认当前目录)")
	if pos, err := parseFlagsAndArgs(fs, args); err != nil || len(pos) != 0 {
		fmt.Fprint(c.errOut, flowUsage)
		return 2
	}
	cfg, _, err := resolveConfig("")
	if err != nil {
		return c.fail("加载浏览器配置失败", err)
	}
	dir := flowsDirOf(cfg)
	ws := workspaceOrCwd(*workspace)
	paths, origin := listFlowFiles(ws, dir)
	if len(paths) == 0 {
		fmt.Fprintf(c.out, "没有 flow(目录 %s、%s)\n", browser.WorkspaceFlowsDir(ws), dir)
		return 0
	}
	for _, p := range paths {
		name := strings.TrimSuffix(filepath.Base(p), ".flow.json")
		f, err := browser.LoadFlowFile(p)
		if err != nil {
			fmt.Fprintf(c.out, "%-24s [%s] 解析失败: %v\n", name, origin[p], err)
			continue
		}
		fmt.Fprintf(c.out, "%-24s [%s] %2d 步  %s\n", f.Name, origin[p], len(f.Steps), f.Description)
	}
	return 0
}

type kvFlag []string

func (k *kvFlag) String() string { return strings.Join(*k, ",") }

func (k *kvFlag) Set(v string) error {
	*k = append(*k, v)
	return nil
}

func (k kvFlag) values() (map[string]string, error) {
	out := make(map[string]string, len(k))
	for _, item := range k {
		idx := strings.IndexByte(item, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("变量格式应为 k=v,收到 %q", item)
		}
		out[item[:idx]] = item[idx+1:]
	}
	return out, nil
}

// parseFlagsAndArgs 允许 flag 出现在位置参数前后(flag 包默认遇到第一个位置参数就停)。
func parseFlagsAndArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		rest = fs.Args()[1:]
	}
}

func (c flowCLI) validate(args []string) int {
	fs := flag.NewFlagSet("flow validate", flag.ContinueOnError)
	fs.SetOutput(c.errOut)
	var vars kvFlag
	fs.Var(&vars, "var", "变量 k=v,可重复")
	workspace := fs.String("workspace", "", "工作区目录(默认当前目录)")
	pos, err := parseFlagsAndArgs(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprint(c.errOut, flowUsage)
		return 2
	}
	cfg, _, err := resolveConfig("")
	if err != nil {
		return c.fail("加载浏览器配置失败", err)
	}
	path, err := browser.ResolveFlowPathIn(workspaceOrCwd(*workspace), flowsDirOf(cfg), pos[0])
	if err != nil {
		return c.fail("找不到 flow", err)
	}
	f, err := browser.LoadFlowFile(path)
	if err != nil {
		return c.fail("flow 校验失败", err)
	}
	varsMap, err := vars.values()
	if err != nil {
		return c.fail("变量格式错误", err)
	}
	if err := browser.ValidateFlow(f, varsMap); err != nil {
		return c.fail("flow 校验失败", err)
	}
	fmt.Fprintf(c.out, "OK %s:%d 步 → %s\n", f.Name, len(f.Steps), path)
	return 0
}

// errNoModel 是独立运行时 Stagehand 需要模型时得到的错误。
var errNoModel = errors.New("plugin-browser flow 独立运行时没有模型:需要模型兜底的步骤请在对话里用 browser_flow 运行")

func (c flowCLI) runFlow(args []string) int {
	fs := flag.NewFlagSet("flow run", flag.ContinueOnError)
	fs.SetOutput(c.errOut)
	var vars kvFlag
	slot := fs.Int("slot", 0, "浏览器槽位(1..maxBrowsers)")
	dryRun := fs.Bool("dry-run", false, "只校验变量和 selector")
	refresh := fs.Bool("refresh", false, "忽略 extract 缓存重新抽取")
	jsonOut := fs.Bool("json", false, "输出 JSON")
	keepTab := fs.Bool("keep-tab", false, "跑完保留标签页")
	workspace := fs.String("workspace", "", "工作区目录(默认当前目录;先找 <workspace>/flows/,profile 也默认落在这里)")
	fs.Var(&vars, "var", "变量 k=v,可重复")
	pos, err := parseFlagsAndArgs(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprint(c.errOut, flowUsage)
		return 2
	}
	varsMap, err := vars.values()
	if err != nil {
		return c.fail("变量格式错误", err)
	}
	cfg, _, err := resolveConfig("")
	if err != nil {
		return c.fail("加载浏览器配置失败", err)
	}
	if !cfg.Enabled {
		return c.fail("浏览器未启用", errors.New("配置里 enabled=false"))
	}
	newDriver := c.newDriver
	if newDriver == nil {
		newDriver = func() browser.Driver { return stagehand.NewDriver(stagehand.Options{Logger: slog.Default()}) }
	}
	mgr, err := browser.New(cfg, browser.Deps{
		Driver: newDriver(),
		Generate: func(context.Context, browser.GenerateRequest) (browser.GenerateResponse, error) {
			return browser.GenerateResponse{}, errNoModel
		},
		Logger: slog.Default(),
	})
	if err != nil {
		return c.fail("初始化浏览器失败", err)
	}
	var closeOnce sync.Once
	closeMgr := func() { closeOnce.Do(func() { _ = mgr.Close() }) }
	defer closeMgr()

	wd := workspaceOrCwd(*workspace)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx = agent.WithScope(ctx, agent.RequestScope{SessionID: "flow-cli", UserID: "local", TaskID: "flow-cli", WorkspaceDir: wd})

	out, err := mgr.RunFlow(ctx, browser.FlowRunRequest{Flow: pos[0], Slot: *slot, Vars: varsMap, DryRun: *dryRun, Refresh: *refresh, KeepTab: *keepTab})
	if err != nil {
		return c.fail("执行 flow 失败", err)
	}
	if *jsonOut {
		raw, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(c.out, string(raw))
	} else {
		fmt.Fprintln(c.out, out.Content)
	}
	if !out.OK {
		return 1
	}
	return 0
}

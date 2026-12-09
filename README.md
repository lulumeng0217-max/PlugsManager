# PlugsManager · goagent 插件源码

goagent 官方插件的**源码仓库**。安装包与市场索引不在这里，在分发仓库
[goagentplugs](https://github.com/lulumeng0217-max/goagentplugs)（`index.json` + Release 资产）。

```
.
├── go.mod            # module github.com/lulumeng0217-max/PlugsManager，依赖宿主模块
├── third_party/
│   └── stagehand-sdk/  # 上游 SDK v4.3.0 的本地副本（只改了一处，见下）
└── plugins/
    ├── browser/      # 浏览器自动化插件（Stagehand + Chrome / 桌面 Dock）
    └── desktop/      # 桌面窗口插件（open_window / close_window）
```

`third_party/stagehand-sdk` 是 `go.mod` 里 `replace github.com/browserbase/stagehand/packages/sdk-go/v4`
的目标。上游 v4.3.0 把 `ConnectLocalBrowser` 的 `ExtensionID` 标成 deprecated 且没接线，
而 Electron 没有 `Extensions` 域，宿主装好扩展后只能把已知 ID 传进来——补丁只有
「有 ID 就跳过 `Extensions` 发现」这一处。等上游修复后删掉 `replace` 和这个目录即可。

## 依赖宿主

插件只用宿主公开的 SDK 与协议包（`plugins/sdk`、`plugins/proto/pluginv1`、`plugins/jsonrpc` 等），
browser 另外用到 `agent`、`llm`、`core/*`。宿主模块名是 `gitee.com/meng-cl/goagent`。

### 本地开发

宿主还没打 tag 时，`go.mod` 里用 `replace` 指向并排检出的宿主目录（见 `go.mod` 注释）：

```powershell
$env:GOFLAGS = '-mod=mod'; $env:GOPROXY = 'off'   # 离线 / 代理不可达时
go build -o bin/plugin-browser.exe ./plugins/browser
go test ./...
```

### 发布前必须做

1. 宿主仓库打 tag（例如 `v0.1.0`）并保证 `GOPRIVATE=gitee.com/meng-cl/*` 或仓库公开。
2. 删掉 `go.mod` 里的 `replace gitee.com/meng-cl/goagent => ...`，把 `require` 改成真实 tag，再 `go mod tidy`。
3. 宿主 `go.mod` 里的 `replace agentbridge => ./sdk` 对依赖方无效，需要处理后才能脱离本地目录解析。
4. `third_party/stagehand-sdk` 等上游修复 `ExtensionID` 后一起删掉（连同 `go.mod` 里的 `replace`）。

## 发布一个版本

1. 编译、打包、签名：见 goagentplugs 的 README「发布新版本」。
2. 在 goagentplugs 创建 Release 并上传 zip，更新它的 `index.json`。
3. 版本号必须是 `major.minor.patch`，且和插件握手时上报的 `Version` 完全一致。

## 宿主联调

宿主的 `dev-desktop.ps1`、`desktop/scripts/prepare.mjs` 和部分端到端测试会从本仓库编译插件：
设置环境变量 `PLUGSMANAGER_DIR` 指向本仓库，或把本仓库放在宿主旁边（`..\PlugsManager`）。

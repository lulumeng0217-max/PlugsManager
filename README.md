# PlugsManager · goagent 插件仓库

这是 goagent 的**插件仓库 + 官方市场源**：插件源码、打好的安装包、市场索引都在这里。
goagent 的「设置 → 插件」读取本仓库 `main` 分支的 `index.json`，按平台从 `dist/` 下载安装包。

```
.
├── index.json        # 市场唯一入口：插件元数据 + 版本 + 平台资产（url/size/sha256/sig）
├── dist/             # 已发布版本的安装包（zip）
├── plugins/
│   ├── browser/      # 浏览器自动化插件源码
│   └── desktop/      # 桌面窗口插件源码
└── README.md
```

## 客户端怎么用

1. goagent → 设置 → 插件 → 市场，点「刷新」。
2. 选插件 → 安装确认（名称/版本/发布者/来源/入口/宿主服务/权限）→ 安装。
3. 流程：解析版本 → 下载 zip → 校验 SHA-256（+ Ed25519 签名）→ 解压核对清单 → 试运行探针 → 写 `plugins.local.json` → 热加载。
4. 更新、启停、卸载都在同一个面板；本地 zip 安装走同一条流水线，但标注「来源未校验」。

当前只提供 `windows/amd64` 资产；其它平台会返回 `MARKET_PLATFORM_UNSUPPORTED`。

## 已发布插件

| id | 版本 | 平台 | 说明 |
|---|---|---|---|
| `browser` | 1.0.0 | windows/amd64 | 浏览器自动化（Stagehand + Chrome），需要宿主提供 `llm` 服务 |
| `desktop` | 1.0.0 | windows/amd64 | 桌面壳窗口 `open_window` / `close_window`，仅在桌面壳里生效 |

## 源码在这里，但编译要去宿主仓库

插件依赖宿主的 SDK（`goagent/plugins/sdk`、`goagent/plugins/proto/pluginv1` 等）。
goagent 的 Go 模块名就是 `goagent`，没有发布到公共代理，所以**本仓库里的源码是已发布版本的源码快照，不能脱离宿主单独 `go build`**。

改插件代码的流程：

1. 在 goagent 宿主仓库改 `plugins/external/browser` / `plugins/external/desktop`（那里能直接编译、跑测试）。
2. 版本号必须是 `major.minor.patch`，且和插件握手时上报的 `Version` 完全一致。
3. 用 `cmd/pluginpack` 打包、签名，把 zip 放进本仓库 `dist/`。
4. 更新 `index.json` 的 `latest`、`versions[]`、`assets["windows/amd64"]`。
5. 把同一份源码同步到 `plugins/`，提交推送。

> 如果以后把 SDK 发布成公共模块，本仓库可以加 `go.mod` 直接独立编译；现在不这么做是为了避免维护两份 SDK。

## 发布新版本

在 goagent 宿主仓库：

```powershell
# 1. 构建（Windows/amd64）
go build -trimpath -ldflags "-s -w" -o dist/browser/bin/plugin-browser.exe ./plugins/external/browser

# 2. 打包
go run ./cmd/pluginpack pack --dir dist/browser --id browser --version 1.0.1 `
  --entry bin/plugin-browser.exe --inject tools,llm --inject-optional fsscope,prompt,subagents --out dist

# 3. 签名（私钥只在发布机，不进仓库）
go run ./cmd/pluginpack sign --key <私钥文件> --id browser --version 1.0.1 `
  --platform windows/amd64 --zip dist/browser-1.0.1-windows-amd64.zip
```

然后把 zip 放到本仓库 `dist/`，按 `pluginpack sign` 输出的 `sha256` / `sig` 更新 `index.json`，并同步 `plugins/browser` 源码。

## 规则

- `latest` 必须指向 `versions[]` 里存在的版本；版本号严格 `major.minor.patch`。
- `assets[].url` 必须 `https`；客户端会跟随跳转并校验 host（`github.com`、`release-assets.githubusercontent.com`、`raw.githubusercontent.com` 等）。
- `sig` 是 Ed25519 对 `goagent-plugin-v1\n<id>\n<version>\n<platform>\n<sha256>` 的签名；官方公钥内置在 goagent 二进制里。
- 私钥绝不提交；轮换公钥时同步更新 goagent 的 `cmd/react/market_keys.go` 与历史版本的 `sig`。

## 为什么用 index + dist，而不是把包塞进每个插件目录

- 客户端只读 `index.json`，按平台拿到唯一 URL；同一份包可以被多个版本引用，升级只需换 `latest`。
- `sha256` / `sig` 和包分离，索引本身很小，改动可审计。
- 包放在 `dist/`（或 Release）而不是源码目录，发布记录和源码目录不混在一起。

## 安全说明

签名只代表「是这个发布者发布的」，不代表代码安全。安装前请自己确认入口、申请的宿主服务与权限；
本地 zip 没有可验证发布者，客户端会固定标注「来源未校验」，并且不提供「更新」按钮。

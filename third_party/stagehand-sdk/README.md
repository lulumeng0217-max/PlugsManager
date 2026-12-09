# stagehand-sdk（vendored）

`github.com/browserbase/stagehand/packages/sdk-go/v4@v4.3.0` 的原样副本，只改了
**一处**，用于让 Stagehand attach 到 Electron：

- `browser_factories.go` 的 `connectLocalBrowserWithDependencies`：
  `LocalBrowserConnectOptions.ExtensionID` 非空时，跳过 `Extensions.getExtensions`
  发现，直接把 ID 交给 `cdpClientOptions.extensionID`。

原因：Electron 没有实现 `Extensions.getExtensions` / `Extensions.loadUnpacked`，
但扩展是桌面壳用 `session.extensions.loadExtension` 装好的，壳知道自己的扩展 ID，
通过 `GET /shell/api/dock` 给插件就够了。

上游 v4.3.0 把 `ExtensionID` 标成 deprecated 且没有接线；等上游接受
「已知 ID 时跳过发现」后删掉这个 replace。

`plugins/browser` 的 `go.mod` 用 `replace` 指向本目录。本目录是独立 module，
主仓库的 `go build ./...` / `go test ./...` 不会进入它；需要单独跑：

```bash
cd third_party/stagehand-sdk
go test -run TestConnectLocalBrowserUsesKnownExtensionID .
```

注意：整份副本的 `go test ./...` 会缺上游 monorepo 的 `tests/fixtures` 与
`protocol/`，那些用例在这里跑不了，与补丁无关。

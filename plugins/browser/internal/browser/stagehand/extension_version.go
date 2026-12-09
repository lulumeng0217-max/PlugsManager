package stagehand

// extension_version.go 比对「壳装进 Dock 的扩展」和「本插件 SDK 内嵌的扩展」的版本。
//
// 扩展归桌面壳管：壳打包时从宿主 go.mod 里的 Stagehand SDK 导出扩展，而与扩展
// 握手的是本插件里的 SDK。两边 SDK 需要同步升级；这里只负责让不同步尽早、讲清楚地暴露出来。

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	sh "github.com/browserbase/stagehand/packages/sdk-go/v4"
)

var bundledExtensionVersion = sync.OnceValue(func() string {
	v, _ := extensionVersionFromArchive(sh.ExtensionArchive())
	return v
})

// extensionVersionFromArchive 读出扩展 zip 里 manifest.json 的 version。
func extensionVersionFromArchive(archive []byte) (string, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return "", fmt.Errorf("打开扩展压缩包: %w", err)
	}
	for _, file := range reader.File {
		if strings.TrimPrefix(file.Name, "./") != "manifest.json" {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return "", err
		}
		raw, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		_ = rc.Close()
		if err != nil {
			return "", err
		}
		var manifest struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return "", fmt.Errorf("解析 manifest.json: %w", err)
		}
		return strings.TrimSpace(manifest.Version), nil
	}
	return "", errors.New("扩展压缩包里没有 manifest.json")
}

// extensionMismatch 返回版本不一致的说明；任一侧未知（旧壳不上报）或一致时返回空串。
func extensionMismatch(shellVersion, pluginVersion string) string {
	shellVersion = strings.TrimSpace(shellVersion)
	pluginVersion = strings.TrimSpace(pluginVersion)
	if shellVersion == "" || pluginVersion == "" || shellVersion == pluginVersion {
		return ""
	}
	return fmt.Sprintf(
		"桌面端的 Stagehand 扩展是 v%s，browser 插件需要 v%s；请把桌面端和 browser 插件升级到同一版 Stagehand SDK",
		shellVersion, pluginVersion,
	)
}

// withExtensionHint 在 attach 失败时补上版本不一致的原因。
// SDK 报协议不兼容时一定补；其余错误只在确知版本不同时补。
func withExtensionHint(err error, shellVersion, pluginVersion string) error {
	if err == nil {
		return nil
	}
	hint := extensionMismatch(shellVersion, pluginVersion)
	var incompatible *sh.RuntimeIncompatibleError
	if hint == "" && errors.As(err, &incompatible) {
		hint = "桌面端的 Stagehand 扩展与 browser 插件的 SDK 协议不兼容，请把两者升级到同一版 Stagehand SDK"
	}
	if hint == "" {
		return err
	}
	return fmt.Errorf("%w（%s）", err, hint)
}

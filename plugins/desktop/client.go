package main

// client.go 是插件到桌面壳的本地 HTTP 通道。
//
// 桌面壳启动 Go 后端时注入两个环境变量，插件作为 Go 后端的子进程继承它们：
//
//	GOAGENT_SHELL_CONTROL  http://127.0.0.1:<port>/shell/api
//	GOAGENT_SHELL_TOKEN    一次性随机 token
//
// 两个变量都不存在时（CLI / -demo / 单测），插件不提供任何工具，行为与没有这个插件一致。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	shellControlEnv = "GOAGENT_SHELL_CONTROL"
	shellTokenEnv   = "GOAGENT_SHELL_TOKEN"

	shellCallTimeout = 20 * time.Second
	shellMaxResponse = 1 << 20 // 1 MiB，防壳返回异常大包
)

// shellControl 是一条到桌面壳的本地 HTTP 通道。
type shellControl struct {
	baseURL string
	token   string
	client  *http.Client
}

// newShellControlFromEnv 读取壳注入的环境变量。
// 第二个返回值为 false 表示当前不在桌面壳里运行，调用方应静默跳过工具注册。
func newShellControlFromEnv() (*shellControl, bool) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(shellControlEnv)), "/")
	token := strings.TrimSpace(os.Getenv(shellTokenEnv))
	if base == "" || token == "" {
		return nil, false
	}
	return &shellControl{
		baseURL: base,
		token:   token,
		client:  &http.Client{Timeout: shellCallTimeout},
	}, true
}

// post 发一次 JSON POST，只把 data 字段解出来。
func (c *shellControl) post(ctx context.Context, path string, body any) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接桌面壳失败（窗口通道不可用）: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, shellMaxResponse))
	if err != nil {
		return nil, fmt.Errorf("读取桌面壳响应失败: %w", err)
	}
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("解析桌面壳响应失败（HTTP %d）: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || !envelope.OK {
		msg := strings.TrimSpace(envelope.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return nil, fmt.Errorf("桌面壳拒绝请求（HTTP %d）: %s", resp.StatusCode, msg)
	}
	return envelope.Data, nil
}

// closeAll 关闭全部子窗口。插件停止（后端退出 / 重启）时调用，
// 避免壳里留下一批没人管的窗口。
func (c *shellControl) closeAll(ctx context.Context) error {
	_, err := c.post(ctx, "/windows/close", map[string]any{"all": true})
	return err
}

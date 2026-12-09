package browser

// panel.go 是「桌面壳右侧 Dock」的宿主客户端。
//
// Dock 的网页标签是 Electron 的 WebContentsView，生命周期归壳；插件只通过
// 壳的控制接口开/关/切标签。协议故意做成最小的 HTTP + Bearer：
//   GET  /shell/api/dock                 → 扩展 ID / CDP 端口 / 标签列表
//   POST /shell/api/dock/tabs            → {id, url, targetId}
//   POST /shell/api/dock/tabs/close      → {id} 或 {all:true}
//   POST /shell/api/dock/tabs/activate   → {id}
//   POST /shell/api/dock/tabs/pin        → {id, pinned}
//   POST /shell/api/dock/tabs/hibernate  → {id} 或空（LRU 巡检）
//
// 环境变量与 desktop 插件共用：GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
)

// PanelTab 是 Dock 里的一个网页标签。
type PanelTab struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	TargetID string `json:"targetId"`
	Loading  bool   `json:"loading"`
	Error    string `json:"error"`
	// Owner / Label 是自动化记在壳里的归属（会话 + 标签名），跨插件 / 应用重启保留。
	Owner string `json:"owner"`
	Label string `json:"label"`
}

// PanelInfo 是壳暴露的 Dock 状态。
type PanelInfo struct {
	Enabled     bool   `json:"enabled"`
	ExtensionID string `json:"extensionId"`
	// ExtensionVersion 是壳装进去的扩展 manifest 版本；旧壳不返回，为空。
	ExtensionVersion string     `json:"extensionVersion"`
	Partition        string     `json:"partition"`
	CDPPort          int        `json:"cdpPort"`
	Tabs             []PanelTab `json:"tabs"`
}

// PanelHost 是 Dock 控制接口的客户端；零值可用（从环境变量取地址和 token）。
type PanelHost struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Timeout 是单次控制请求的上限（开标签可能包含页面加载）。<=0 用 20s。
	Timeout time.Duration
}

// NewPanelHostFromEnv 读取 GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN。
// 没有壳环境时返回 nil，调用方据此回退独立 Chrome。
func NewPanelHostFromEnv() *PanelHost {
	base := strings.TrimSpace(os.Getenv(shellControlEnv))
	token := strings.TrimSpace(os.Getenv(shellTokenEnv))
	if base == "" || token == "" {
		return nil
	}
	return &PanelHost{BaseURL: strings.TrimRight(base, "/"), Token: token}
}

// Available 探活：接口存在且返回 enabled=true 才算可 attach。
func (h *PanelHost) Available(ctx context.Context) error {
	if h == nil {
		return errors.New("browser: 没有壳环境（GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN 未设置）")
	}
	info, err := h.Info(ctx)
	if err != nil {
		return err
	}
	if !info.Enabled {
		return errors.New("browser: 壳没有启用 Dock")
	}
	if info.ExtensionID == "" {
		return errors.New("browser: 壳没有加载 Stagehand 扩展")
	}
	return nil
}

func (h *PanelHost) Info(ctx context.Context) (PanelInfo, error) {
	var info PanelInfo
	if err := h.get(ctx, "/dock", &info); err != nil {
		return PanelInfo{}, err
	}
	return info, nil
}

// Tabs 拉当前标签列表；Attach 驱动用它做 page 白名单和 targetId ↔ tabId 映射。
func (h *PanelHost) Tabs(ctx context.Context) ([]PanelTab, error) {
	info, err := h.Info(ctx)
	if err != nil {
		return nil, err
	}
	return info.Tabs, nil
}

// OpenTab 在 Dock 里开一个网页标签，返回 tabId 与 targetId。
func (h *PanelHost) OpenTab(ctx context.Context, url string) (PanelTab, error) {
	var tab PanelTab
	body := map[string]any{"url": url, "activate": true}
	if err := h.post(ctx, "/dock/tabs", body, &tab); err != nil {
		return PanelTab{}, err
	}
	return tab, nil
}

func (h *PanelHost) CloseTab(ctx context.Context, id string) error {
	return h.post(ctx, "/dock/tabs/close", map[string]any{"id": id}, nil)
}

func (h *PanelHost) ActivateTab(ctx context.Context, id string) error {
	return h.post(ctx, "/dock/tabs/activate", map[string]any{"id": id}, nil)
}

// PinTab 告诉壳：这个标签正被自动化使用，LRU 休眠不要动它。
// 壳的 page_id 就是 CDP targetId，目标一旦被销毁，手里的 page 句柄就失效了。
func (h *PanelHost) PinTab(ctx context.Context, id string, pinned bool) error {
	if h == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	return h.post(ctx, "/dock/tabs/pin", map[string]any{"id": id, "pinned": pinned}, nil)
}

// ReloadExtension 让壳卸载再装回 Stagehand 扩展（重启它的 service worker），返回新的扩展 ID。
// 扩展里的 Stagehand 运行时是单例，初始化卡住或上一个插件进程没正常关闭时只能这样恢复。
func (h *PanelHost) ReloadExtension(ctx context.Context) (string, error) {
	if h == nil {
		return "", errPanelUnavailable
	}
	var out struct {
		ExtensionID string `json:"extensionId"`
	}
	if err := h.post(ctx, "/dock/extension/reload", map[string]any{}, &out); err != nil {
		return "", err
	}
	return out.ExtensionID, nil
}

// SetOwner 把标签归属记到壳里；owner 为空表示释放。旧壳没有这个接口时返回错误，调用方忽略即可。
func (h *PanelHost) SetOwner(ctx context.Context, id, owner, label string) error {
	if h == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	return h.post(ctx, "/dock/tabs/owner", map[string]any{"id": id, "owner": owner, "label": label}, nil)
}

func (h *PanelHost) Navigate(ctx context.Context, id, url string) error {
	return h.post(ctx, "/dock/navigate", map[string]any{"id": id, "url": url}, nil)
}

// OpenLocal 往 Dock 里推一个本地标签（内联图片 / diff / 日志 / 笔记）。
// 载荷原样透传给壳：壳负责判断类型、限流和渲染，插件不碰文件系统。
func (h *PanelHost) OpenLocal(ctx context.Context, payload map[string]any) error {
	if h == nil {
		return errPanelUnavailable
	}
	return h.post(ctx, "/dock/open", payload, nil)
}

func (h *PanelHost) get(ctx context.Context, path string, out any) error {
	return h.do(ctx, http.MethodGet, path, nil, out)
}

func (h *PanelHost) post(ctx context.Context, path string, in, out any) error {
	return h.do(ctx, http.MethodPost, path, in, out)
}

func (h *PanelHost) do(ctx context.Context, method, path string, in, out any) error {
	if h == nil {
		return errPanelUnavailable
	}
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("browser: 编码 Dock 请求: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("browser: 构造 Dock 请求: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := h.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	res, err := client.Do(req)
	if err != nil {
		// 壳退出 / 重启时连接会断，这与「浏览器被关掉」等价。
		return fmt.Errorf("%w: Dock 接口不可达: %v", ErrRuntimeGone, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("%w: 读取 Dock 响应: %v", ErrRuntimeGone, err)
	}
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("browser: 解析 Dock 响应（HTTP %d）: %w", res.StatusCode, err)
	}
	if !envelope.OK {
		if envelope.Error == "" {
			envelope.Error = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return fmt.Errorf("browser: Dock 拒绝请求: %s", envelope.Error)
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("browser: 解析 Dock 数据: %w", err)
		}
	}
	return nil
}

var errPanelUnavailable = errors.New("browser: 没有 Dock 宿主")

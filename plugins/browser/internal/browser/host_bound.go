package browser

// host_bound.go:把「在哪台浏览器里」固定进 Host。
//
// 壳里每台浏览器是独立分区(登录态互不相通),slot N 对应其中一台。驱动与
// Manager 的代码只认 Host 接口,不关心浏览器名;所以这里做一层绑定视图:
// 每个 slot 拿到的 Host 已经知道自己是哪台,驱动照旧调 Session / OpenTab,
// 不会有人把标签开进别的浏览器。

import (
	"context"
	"fmt"
	"strings"
)

// MainBrowser 是壳里默认那台浏览器(slot 1)的名字,分区名沿用老的,已有登录态不丢。
const MainBrowser = "main"

// BrowserForSlot 返回 slot 对应的壳浏览器名:slot 1 = main,slot N = slot-N。
func BrowserForSlot(slot int) string {
	if slot <= 1 {
		return MainBrowser
	}
	return fmt.Sprintf("slot-%d", slot)
}

// HostFactory 是能为指定浏览器生成 Host 的宿主实现(sdkHost 就是)。
type HostFactory interface {
	Host
	// ForBrowser 返回固定在 name 这台浏览器上的 Host。
	ForBrowser(name string) Host
}

// SessionBinder 是宿主的可选能力:替会话挑一台壳浏览器。壳是唯一的分配者,
// 所以宿主的 dock_open 与这里的 browser_* 问同一个 key 得到同一台。
type SessionBinder interface {
	// BindSession 返回会话 key 绑定的壳浏览器名(main 或 slot-N)。
	BindSession(ctx context.Context, key string) (browserName string, shared bool, err error)
	// ReleaseSession 会话结束时把浏览器还给壳。
	ReleaseSession(ctx context.Context, key string) error
}

// BusyReporter 是宿主的可选能力:把「某台浏览器正在被自动化操作」用心跳告诉壳
// (壳按 TTL 过期,面板/chip 据此显示「正在操作」)。不实现时退回壳的活动时间近似。
type BusyReporter interface {
	// ReportBusy busy=true 续命,false 立即清除;browser 为空时宿主按 key 查绑定。
	ReportBusy(ctx context.Context, key, browser string, busy bool) error
}

// SlotOfBrowser 把壳浏览器名还原成 slot:main = 1,slot-N = N,认不出来返回 0。
func SlotOfBrowser(name string) int {
	name = strings.TrimSpace(name)
	if name == "" || name == MainBrowser {
		return 1
	}
	var n int
	if _, err := fmt.Sscanf(name, "slot-%d", &n); err != nil || n < 1 {
		return 0
	}
	return n
}

// hostFor 取 slot 对应的 Host:宿主支持多浏览器就绑定,否则原样返回(只有 main 可用)。
func hostFor(h Host, slot int) Host {
	if h == nil {
		return nil
	}
	if f, ok := h.(HostFactory); ok {
		return f.ForBrowser(BrowserForSlot(slot))
	}
	return h
}

// supportsMultiBrowser 报告宿主是否支持多浏览器(决定能不能放开 slot>1)。
func supportsMultiBrowser(h Host) bool {
	_, ok := h.(HostFactory)
	return ok
}

// ensureCtx 让编译器检查 Host 接口没被悄悄改签名。
var _ = func(h Host) { _, _ = h.Session(context.Background()) }

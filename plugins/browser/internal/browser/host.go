package browser

// host.go 是插件这一侧的宿主能力接口(桌面壳 Dock)。
//
// 以前这里是 PanelHost:自己读 GOAGENT_SHELL_CONTROL / GOAGENT_SHELL_TOKEN、
// 自己拼 /dock 的 HTTP、自报 owner 装扩展。现在这些全部由宿主负责 —— 插件只
// 描述要做什么,宿主决定怎么跟 Electron 说、扩展归谁。所以本包:
//
//   - 没有任何 URL、token、环境变量;
//   - 不 import net/http,也不 import Electron 相关的东西;
//   - 没壳(CLI 单跑 flow)时 Host 为 nil,走独立 Chrome。

import "context"

// Host 是宿主提供的浏览器能力。实现是插件进程里对 sdk.Host 的适配,
// 测试可以是内存实现。
type Host interface {
	// Session 报告壳里的会话:CDP 端点、已经装进壳的扩展、分区与当前标签。
	// ExtensionID 为空表示这个插件还没往壳里装扩展。
	Session(ctx context.Context) (HostSession, error)

	// Tabs 拉当前标签,用于接管时建立 target 与标签的对应关系。
	Tabs(ctx context.Context) ([]HostTab, error)

	// OpenTab 让壳建标签并加载 url;owner/label 是插件自定义的归属(会话 + 标签名)。
	OpenTab(ctx context.Context, url, owner, label string) (HostTab, error)
	CloseTab(ctx context.Context, id string) error
	// ActivateTab 把标签切到前台:截图与某些页面行为只对可见标签成立。
	ActivateTab(ctx context.Context, id string) error
	// PinTab 标记标签正被自动化使用,壳的休眠巡检不要销毁它。
	PinTab(ctx context.Context, id string, pinned bool) error
	// LabelTab 改写标签归属;owner 为空表示释放。
	LabelTab(ctx context.Context, id, owner, label string) error
	Navigate(ctx context.Context, id, url string) error
	// SetViewport 让壳按 width×height(CSS px)给网页布局,并缩放进 Dock 栏位:
	// 用户看到的画面、截图与点击坐标一致。Dock 模式下视口只能走这里,驱动不能自己
	// 用 CDP 改设备尺寸,否则会和壳的缩放互相覆盖。width 为 0 表示恢复壳的默认。
	SetViewport(ctx context.Context, id string, width, height int) error

	// PublishExtension 把未打包扩展目录交给宿主装进壳;扩展归属由宿主盖章。
	PublishExtension(ctx context.Context, dir string) (id, version string, err error)
	// ReloadExtension 卸载再装同一目录(id 不变)。
	ReloadExtension(ctx context.Context, id string) (string, error)
}

// HostSession 是接管壳浏览器需要的最小状态。
type HostSession struct {
	CDPURL           string
	ExtensionID      string
	ExtensionVersion string
	Partition        string
	Tabs             []HostTab
}

// HostTab 是 Dock 里的一个网页标签。
type HostTab struct {
	// ID 是壳的标签 id(activate/close/pin 用它)。
	ID string
	// TargetID 是 CDP target id,也就是驱动眼里的 page_id。
	TargetID string
	Title    string
	URL      string
	Loading  bool
	// Owner/Label 是插件记在壳里的归属:哪个会话开的、标签名。
	Owner string
	Label string
	// Browser 是标签所在的壳浏览器;空 = 默认那台 main。
	Browser string
}

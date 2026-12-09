module github.com/lulumeng0217-max/PlugsManager

go 1.27.4

require (
	gitee.com/meng-cl/goagent v0.0.0
	github.com/browserbase/stagehand/packages/sdk-go/v4 v4.3.0
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.13 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/invopop/jsonschema v0.14.0 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.1 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	go.yaml.in/yaml/v4 v4.0.0-rc.2 // indirect
	golang.org/x/mod v0.38.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.30.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

// 本地开发:宿主还没打 tag / 公开时,指向并排检出的宿主仓库。
// 发布前删掉这一行并 require 真实版本(见 README「开发」)。
replace gitee.com/meng-cl/goagent => ../goagent

// 上游 v4.3.0 的 ConnectLocalBrowser 把 ExtensionID 标成 deprecated 且没接线，
// 而 Electron 没有 Extensions 域，宿主装好扩展后只能把已知 ID 传进来。
// 补丁只有「有 ID 就跳过 Extensions 发现」这一处，见 third_party/stagehand-sdk。
replace github.com/browserbase/stagehand/packages/sdk-go/v4 => ./third_party/stagehand-sdk

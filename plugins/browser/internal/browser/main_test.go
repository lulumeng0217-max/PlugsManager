package browser_test

import (
	"os"
	"testing"

	"gitee.com/meng-cl/goagent/core/statedir"
)

// 运行期产物写到状态目录；测试指向临时目录，不污染开发机的用户缓存。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "goagent-state-*")
	if err != nil {
		panic(err)
	}
	os.Setenv(statedir.EnvRoot, dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
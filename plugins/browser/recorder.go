package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"gitee.com/meng-cl/goagent/agent"
	"gitee.com/meng-cl/goagent/llm"
)

// recorder 记录经本插件执行的 browser 调用,按会话分开,只保留最近 max 条。
//
// browser_flow_record 只关心会话里的 browser 工具调用(工具名、参数、是否成功,以及
// browser_act 结果里 Stagehand 实际执行的 actions)。这些调用全部经过本插件,所以插件自己记,
// 不需要宿主开放消息历史。
//
// dir 非空时每个会话追加写一个 JSONL 文件(<dir>/<sessionID>.jsonl),插件重启后
// 第一次读某个会话时从文件加载,继续之前的子 Agent 也能录到重启前的操作。
// 超过 retention 没写过的文件在启动时清理。dir 为空时只在内存里记。
type recorder struct {
	max       int
	dir       string
	retention time.Duration
	logger    *slog.Logger

	mu       sync.Mutex
	sessions map[string][]agent.Message
	loaded   map[string]bool
}

// recordedCall 是 JSONL 里的一行:一次工具调用。
type recordedCall struct {
	Tool   string          `json:"tool"`
	Args   json.RawMessage `json:"args,omitempty"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	At     time.Time       `json:"at"`
}

const defaultRecordRetention = 7 * 24 * time.Hour

// safeSession 限制会话 ID 只能是文件名安全的字符,防止路径穿越。
var safeSession = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func newRecorder(max int) *recorder {
	if max <= 0 {
		max = 500
	}
	return &recorder{max: max, retention: defaultRecordRetention, logger: slog.Default(),
		sessions: make(map[string][]agent.Message), loaded: make(map[string]bool)}
}

// persistTo 打开落盘:建目录并清理过期文件。失败只记日志,退回纯内存记录。
func (r *recorder) persistTo(dir string, logger *slog.Logger) {
	if logger != nil {
		r.logger = logger
	}
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.logger.Warn("browser recorder: cannot create record dir, recording in memory only", "dir", dir, "err", err)
		return
	}
	r.mu.Lock()
	r.dir = dir
	r.mu.Unlock()
	r.sweep(time.Now())
}

// sweep 删除超过 retention 没写过的记录文件。
func (r *recorder) sweep(now time.Time) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err == nil && now.Sub(info.ModTime()) > r.retention {
			_ = os.Remove(filepath.Join(r.dir, e.Name()))
		}
	}
}

func (r *recorder) file(sessionID string) string {
	if r.dir == "" || !safeSession.MatchString(sessionID) {
		return ""
	}
	return filepath.Join(r.dir, sessionID+".jsonl")
}

// add 记一次调用:一条"调用"消息加一条"结果"消息,与宿主消息历史里的形态一致,
// 所以 browser.BuildFlowFromMessages 可以原样使用。result 是工具结果的 Data(可为空),
// 放在结果消息的 Meta 里。没有会话的调用不记。
func (r *recorder) add(sessionID, tool string, args json.RawMessage, ok bool, result json.RawMessage) {
	if sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadLocked(sessionID)
	r.appendLocked(sessionID, recordedCall{Tool: tool, Args: args, OK: ok, Result: result})
	if path := r.file(sessionID); path != "" {
		line, err := json.Marshal(recordedCall{Tool: tool, Args: args, OK: ok, Result: result, At: time.Now().UTC()})
		if err == nil {
			err = appendLine(path, line)
		}
		if err != nil {
			r.logger.Warn("browser recorder: write failed", "session", sessionID, "err", err)
		}
	}
}

func (r *recorder) appendLocked(sessionID string, c recordedCall) {
	success := c.OK
	msgs := append(r.sessions[sessionID],
		agent.Message{Role: agent.MessageAssistant, ToolName: c.Tool, Arguments: string(c.Args)},
		agent.Message{Role: agent.MessageTool, ToolSuccess: &success, Meta: string(c.Result)},
	)
	if over := len(msgs) - 2*r.max; over > 0 {
		msgs = append([]agent.Message(nil), msgs[over:]...)
	}
	r.sessions[sessionID] = msgs
}

// loadLocked 第一次碰到某个会话时从文件加载之前的记录(插件重启后)。
func (r *recorder) loadLocked(sessionID string) {
	if r.loaded[sessionID] {
		return
	}
	r.loaded[sessionID] = true
	path := r.file(sessionID)
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var prior []recordedCall
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var c recordedCall
		if json.Unmarshal(sc.Bytes(), &c) == nil && c.Tool != "" {
			prior = append(prior, c)
		}
	}
	// 文件里的记录在内存记录之前(内存里只可能是本进程刚写的)。
	current := r.sessions[sessionID]
	r.sessions[sessionID] = nil
	for _, c := range prior {
		r.appendLocked(sessionID, c)
	}
	r.sessions[sessionID] = append(r.sessions[sessionID], current...)
}

func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func (r *recorder) list(sessionID string) []agent.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadLocked(sessionID)
	return append([]agent.Message(nil), r.sessions[sessionID]...)
}

func (r *recorder) store() agent.MessageStore { return recorderStore{r} }

// recorderStore 只实现 ListVisible;browser 工具不使用其他方法,调用到时返回错误而不是假装成功。
type recorderStore struct{ r *recorder }

var errNotSupported = errors.New("plugin-browser: the plugin only records its own browser calls")

func (s recorderStore) ListVisible(_ context.Context, sessionID string) ([]agent.Message, error) {
	return s.r.list(sessionID), nil
}

func (recorderStore) List(context.Context, string) ([]llm.Message, error) {
	return nil, errNotSupported
}
func (recorderStore) Append(context.Context, string, ...llm.Message) error {
	return errNotSupported
}
func (recorderStore) Save(context.Context, *agent.Message) error { return errNotSupported }
func (recorderStore) Find(context.Context, string) (agent.Message, error) {
	return agent.Message{}, errNotSupported
}
func (recorderStore) ListByTask(context.Context, string) ([]agent.Message, error) {
	return nil, errNotSupported
}
func (recorderStore) RecentForLLM(context.Context, string, int) ([]llm.Message, error) {
	return nil, errNotSupported
}
func (recorderStore) ListRange(context.Context, string, uint64, uint64) ([]agent.Message, error) {
	return nil, errNotSupported
}
func (recorderStore) UpdateUsage(context.Context, string, int, int, int, string) error {
	return errNotSupported
}

func absPath(p string) (string, error) { return filepath.Abs(p) }

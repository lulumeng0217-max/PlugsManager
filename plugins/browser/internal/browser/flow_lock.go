package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// flowLock 是机器学到的「怎么做」：每个 step 一组实测动作 + 页面指纹。
// 作者改 flow 时 lock 不跟着改；页面改版时重新学习即可，diff 只落在 lock。
type flowLock struct {
	Version   int                      `json:"version"`
	UpdatedAt string                   `json:"updatedAt,omitempty"`
	Entries   map[string]flowLockEntry `json:"entries"`
}

type flowLockEntry struct {
	IntentHash string          `json:"intentHash"`
	Actions    []ObserveAction `json:"actions"`
	// TemplateArgs 表示 actions[].arguments 里存的是 %var% 模板而不是渲染后的值。
	// 老版本存的是 "China" 这类实参；没有这个标记的条目带参数时不能直接回放，
	// 否则换 --var 仍会输入旧值，密码也会落在 lock 文件里。
	TemplateArgs bool            `json:"templateArgs,omitempty"`
	Fingerprint  flowFingerprint `json:"fingerprint"`
	VerifiedAt   string          `json:"verifiedAt,omitempty"`
	Runs         int             `json:"runs,omitempty"`
	Fails        int             `json:"fails,omitempty"`
	Source       string          `json:"source,omitempty"`
}

var flowLockMu sync.Mutex

// LockPath 由 flow 文件路径推导：x.flow.json -> x.lock.json。
func LockPath(flowPath string) string {
	base := strings.TrimSuffix(flowPath, ".flow.json")
	if base == flowPath {
		base = strings.TrimSuffix(flowPath, ".json")
	}
	return base + ".lock.json"
}

func LoadLock(path string) (*flowLock, error) {
	raw, err := readFileNoBOM(path)
	if errors.Is(err, os.ErrNotExist) {
		return &flowLock{Version: 1, Entries: map[string]flowLockEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("flow: 读取 lock: %w", err)
	}
	var l flowLock
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("flow: 解析 lock %s: %w", path, err)
	}
	if l.Entries == nil {
		l.Entries = map[string]flowLockEntry{}
	}
	// 升级清理：老版本把渲染后的实参（可能含密码）写进了 lock。
	// 这些条目无法安全回放，直接丢掉，下一次运行按模板重学。
	for id, e := range l.Entries {
		if !e.TemplateArgs && actionsHaveArguments(e.Actions) {
			delete(l.Entries, id)
		}
	}
	l.Version = 1
	return &l, nil
}

// SaveLock 原子写入：临时文件 + rename；同进程内按文件串行。
func SaveLock(path string, l *flowLock) error {
	if l == nil {
		return nil
	}
	flowLockMu.Lock()
	defer flowLockMu.Unlock()

	l.Version = 1
	l.UpdatedAt = time.Now().Format(time.RFC3339)
	raw, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return fmt.Errorf("flow: 序列化 lock: %w", err)
	}
	return writeFileAtomic(path, raw)
}

func writeFileAtomic(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// Apply 返回可回放的动作；intent 或页面指纹不一致时视为未命中。
func (l *flowLock) Apply(st FlowStep, fp flowFingerprint) ([]ObserveAction, bool) {
	if l == nil || len(l.Entries) == 0 {
		return nil, false
	}
	e, ok := l.Entries[st.ID]
	if !ok || len(e.Actions) == 0 {
		return nil, false
	}
	if e.IntentHash != intentHash(st) {
		return nil, false
	}
	if e.Fingerprint.Host != fp.Host || e.Fingerprint.Path != fp.Path {
		return nil, false
	}
	// SPA 视图不同（#/content/page vs #/other）不能复用；老条目没有 route，
	// 当前页有 route 时视为未命中，强制重学一次。
	if e.Fingerprint.Route != fp.Route {
		return nil, false
	}
	// 老版本把渲染后的实参写进了 lock（如 "China"）。带参数又没有模板标记的
	// 条目直接跳过，让 direct / fallback 重新学一条模板动作。
	if !e.TemplateArgs && actionsHaveArguments(e.Actions) {
		return nil, false
	}
	// 老条目没有 queryKeys：视为未记录，跳过比较（避免升级后 lock 全部失效）。
	if e.Fingerprint.QueryKeys != "" && e.Fingerprint.QueryKeys != fp.QueryKeys {
		return nil, false
	}
	return e.Actions, true
}

func actionsHaveArguments(actions []ObserveAction) bool {
	for _, a := range actions {
		if len(a.Arguments) > 0 {
			return true
		}
	}
	return false
}

// Learn 记录一次成功执行：authored = 按 flow 里的 selector 直接跑通；
// fallback-act = selector 失效后由 act 学出来的新动作序列。
func (l *flowLock) Learn(st FlowStep, fp flowFingerprint, actions []ObserveAction, source string) {
	if l == nil || len(actions) == 0 {
		return
	}
	if l.Entries == nil {
		l.Entries = map[string]flowLockEntry{}
	}
	e := l.Entries[st.ID]
	e.IntentHash = intentHash(st)
	e.Actions = actions
	e.TemplateArgs = true
	e.Fingerprint = fp
	e.VerifiedAt = time.Now().Format(time.RFC3339)
	e.Runs++
	e.Fails = 0
	e.Source = source
	l.Entries[st.ID] = e
}

// NoteFailure 在回放失败时累计；连续两次就丢掉条目，回到 fallback。
func (l *flowLock) NoteFailure(st FlowStep) {
	if l == nil {
		return
	}
	e, ok := l.Entries[st.ID]
	if !ok {
		return
	}
	e.Fails++
	if e.Fails >= 2 {
		delete(l.Entries, st.ID)
		return
	}
	l.Entries[st.ID] = e
}

// SortEntries 保证 lock 文件 diff 稳定（按 step id 排序由 MarshalIndent 的 map 顺序决定，
// Go 会按键排序编码，所以这里只需要返回有序 key 供调试/日志）。
func (l *flowLock) SortedIDs() []string {
	out := make([]string, 0, len(l.Entries))
	for id := range l.Entries {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ── extract 结果缓存：键包含 URL + 标题 + instruction + schema，条目带时间戳按 TTL 淘汰 ──

type flowExtractCache struct {
	Version int                         `json:"version"`
	Entries map[string]flowExtractEntry `json:"entries"`
}

// flowExtractEntry 是缓存的单条结果。At 用来做时效判断：
// 没有它，同一份 flow 第二次跑会永远返回第一次的数据（日报类流程尤其危险）。
type flowExtractEntry struct {
	At    string          `json:"at"`
	Value json.RawMessage `json:"value"`
}

func LoadExtractCache(path string) *flowExtractCache {
	c := &flowExtractCache{Version: 1, Entries: map[string]flowExtractEntry{}}
	raw, err := readFileNoBOM(path)
	if err != nil {
		return c
	}
	if err := json.Unmarshal(raw, c); err != nil || c.Entries == nil {
		return &flowExtractCache{Version: 1, Entries: map[string]flowExtractEntry{}}
	}
	c.Version = 1
	return c
}

// Get 取未过期的缓存；ttl<=0 表示不按时间淘汰（只用于测试 / 显式关闭）。
func (c *flowExtractCache) Get(key string, now time.Time, ttl time.Duration) (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	e, ok := c.Entries[key]
	if !ok || len(e.Value) == 0 {
		return nil, false
	}
	if ttl > 0 {
		at, err := time.Parse(time.RFC3339, e.At)
		if err != nil || now.Sub(at) > ttl {
			return nil, false
		}
	}
	return e.Value, true
}

func (c *flowExtractCache) Set(key string, value json.RawMessage, now time.Time) {
	if c == nil || len(value) == 0 {
		return
	}
	if c.Entries == nil {
		c.Entries = map[string]flowExtractEntry{}
	}
	c.Entries[key] = flowExtractEntry{At: now.UTC().Format(time.RFC3339), Value: value}
}

// prune 删掉过期条目，避免缓存文件无限长大。
func (c *flowExtractCache) prune(now time.Time, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	for k, e := range c.Entries {
		at, err := time.Parse(time.RFC3339, e.At)
		if err != nil || now.Sub(at) > ttl {
			delete(c.Entries, k)
		}
	}
}

func extractCacheKey(rawURL, title, instruction, extra string, schema json.RawMessage) string {
	sum := sha256.Sum256(append([]byte(rawURL+"\n"+title+"\n"+instruction+"\n"+extra+"\n"), schema...))
	return hex.EncodeToString(sum[:])
}

// ── run 记录：一行一次 run，方便按日期对比 ────────────────

type flowRunRecord struct {
	Time       string           `json:"time"`
	Flow       string           `json:"flow"`
	Hash       string           `json:"hash,omitempty"`
	Slot       int              `json:"slot"`
	OK         bool             `json:"ok"`
	MS         int64            `json:"ms"`
	Tokens     int              `json:"tokens"`
	FailedStep string           `json:"failedStep,omitempty"`
	Error      string           `json:"error,omitempty"`
	Steps      []FlowStepResult `json:"steps"`
}

var flowRunMu sync.Mutex

// flowRunKeepDays 是 runs/ 下保留的天数：一天一个 jsonl，更早的删掉。
const flowRunKeepDays = 60

var flowRunFilePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)

func appendFlowRun(dir string, rec flowRunRecord) error {
	if dir == "" {
		return nil
	}
	flowRunMu.Lock()
	defer flowRunMu.Unlock()

	path := filepath.Join(dir, "runs", time.Now().Format("2006-01-02")+".jsonl")
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	pruneFlowRuns(dir, flowRunKeepDays)
	return nil
}

// pruneFlowRuns 只清理 runs/ 下按日期命名的文件，别的文件一律不碰。
// 失败（没有权限、目录不存在）时静默跳过：它只是历史记录的清理。
func pruneFlowRuns(dir string, keepDays int) {
	if keepDays <= 0 {
		return
	}
	runsDir := filepath.Join(dir, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && flowRunFilePattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	if len(names) <= keepDays {
		return
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, name := range names[keepDays:] {
		_ = os.Remove(filepath.Join(runsDir, name))
	}
}

func flowHash(f *Flow) string {
	raw, err := json.Marshal(f)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

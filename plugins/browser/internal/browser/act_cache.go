package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	actCacheVersion           = 1
	actCacheDefaultTTL        = 7 * 24 * time.Hour
	actCacheDefaultMaxEntries = 500
	actCacheDefaultMinHits    = 1
)

// actCacheEntry 是 browser_act 学到的一条动作序列。
//
// 和 flow lock 的区别：flow lock 按 step id 绑定作者意图；这里按
// instruction + 页面 + 变量名绑定一次自然语言调用，跨 flow / 会话复用。
type actCacheEntry struct {
	Version      int             `json:"version"`
	Instruction  string          `json:"instruction"`
	URL          string          `json:"url,omitempty"`
	VariableKeys []string        `json:"variableKeys,omitempty"`
	Actions      []ObserveAction `json:"actions"`
	Hits         int             `json:"hits,omitempty"`
	Learns       int             `json:"learns,omitempty"`
	Fails        int             `json:"fails,omitempty"`
	// Tokens 是最近一次学会这条动作花掉的 token，命中时作为 tokensSaved 返回。
	Tokens     int    `json:"tokens,omitempty"`
	VerifiedAt string `json:"verifiedAt,omitempty"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
}

func (e *actCacheEntry) lastUsed() time.Time {
	for _, raw := range []string{e.LastUsedAt, e.VerifiedAt} {
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (e *actCacheEntry) verifiedAt() time.Time {
	if e == nil || e.VerifiedAt == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339, e.VerifiedAt)
	return t
}

// ActCacheInfo 是 browser_act 返回给模型 / UI 的缓存状态。
type ActCacheInfo struct {
	Status      string `json:"status"` // HIT / MISS / DISABLED
	MissReason  string `json:"missReason,omitempty"`
	HitCount    int    `json:"hitCount,omitempty"`
	Threshold   int    `json:"threshold,omitempty"`
	TokensSaved int    `json:"tokensSaved,omitempty"`
	AgeMS       int64  `json:"ageMs,omitempty"`
}

// actCache 是本地文件缓存：一个 key 一个 JSON，原子写入。
type actCache struct {
	dir        string
	ttl        time.Duration
	maxEntries int
	minHits    int
	now        func() time.Time
	logger     *slog.Logger

	mu sync.Mutex
}

func newActCache(dir string, ttl time.Duration, maxEntries, minHits int, logger *slog.Logger) *actCache {
	if ttl <= 0 {
		ttl = actCacheDefaultTTL
	}
	if maxEntries <= 0 {
		maxEntries = actCacheDefaultMaxEntries
	}
	if minHits <= 0 {
		minHits = actCacheDefaultMinHits
	}
	return &actCache{
		dir:        dir,
		ttl:        ttl,
		maxEntries: maxEntries,
		minHits:    minHits,
		now:        time.Now,
		logger:     logger,
	}
}

func (c *actCache) path(key string) string {
	return filepath.Join(c.dir, key+".json")
}

// Get 返回可回放的条目。reason 为空表示命中；threshold 表示条目存在但
// 还没达到 minHits，调用方应继续走模型并更新条目。
func (c *actCache) Get(key string) (*actCacheEntry, string) {
	if c == nil {
		return nil, "disabled"
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	path := c.path(key)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "not_found"
	}
	if err != nil {
		c.warn("读取动作缓存失败", "key", key, "err", err)
		return nil, "read_failed"
	}
	var e actCacheEntry
	if err := json.Unmarshal(raw, &e); err != nil || e.Version != actCacheVersion || len(e.Actions) == 0 {
		_ = os.Remove(path)
		return nil, "bad_entry"
	}
	if c.ttl > 0 && c.now().Sub(e.lastUsed()) > c.ttl {
		_ = os.Remove(path)
		return nil, "expired"
	}
	if e.Hits+e.Learns < c.minHits {
		return &e, "threshold"
	}
	return &e, ""
}

// Put 写入 / 更新条目，并做一次 TTL + LRU 清理。
func (c *actCache) Put(key string, e *actCacheEntry) error {
	if c == nil || e == nil || len(e.Actions) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	e.Version = actCacheVersion
	if e.VerifiedAt == "" {
		e.VerifiedAt = now.Format(time.RFC3339)
	}
	e.LastUsedAt = now.Format(time.RFC3339)
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(c.path(key), raw); err != nil {
		return err
	}
	c.pruneLocked(now)
	return nil
}

// Touch 更新命中次数和 lastUsedAt；命中路径不做全目录 prune，避免每次 HIT
// 都扫 500 个文件。
func (c *actCache) Touch(key string, e *actCacheEntry) {
	if c == nil || e == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	e.LastUsedAt = c.now().Format(time.RFC3339)
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(c.path(key), raw)
}

// NoteFailure 记录一次回放失败；连续两次就删掉条目，回到模型重新学。
func (c *actCache) NoteFailure(key string, e *actCacheEntry) {
	if c == nil || e == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	e.Fails++
	if e.Fails >= 2 {
		_ = os.Remove(c.path(key))
		return
	}
	e.LastUsedAt = c.now().Format(time.RFC3339)
	raw, err := json.MarshalIndent(e, "", "  ")
	if err == nil {
		_ = writeFileAtomic(c.path(key), raw)
	}
}

func (c *actCache) warn(msg string, args ...any) {
	if c.logger != nil {
		c.logger.Warn(msg, args...)
	}
}

// pruneLocked 删除过期条目，并按 lastUsedAt 只保留最近 maxEntries 条。
func (c *actCache) pruneLocked(now time.Time) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type item struct {
		path string
		at   time.Time
	}
	items := make([]item, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		path := filepath.Join(c.dir, de.Name())
		at := time.Time{}
		if raw, err := os.ReadFile(path); err == nil {
			var e actCacheEntry
			if json.Unmarshal(raw, &e) == nil {
				at = e.lastUsed()
			}
		}
		if c.ttl > 0 && (at.IsZero() || now.Sub(at) > c.ttl) {
			_ = os.Remove(path)
			continue
		}
		items = append(items, item{path: path, at: at})
	}
	if c.maxEntries <= 0 || len(items) <= c.maxEntries {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.After(items[j].at) })
	for _, it := range items[c.maxEntries:] {
		_ = os.Remove(it.path)
	}
}

// buildActCacheKey 把「这句话 + 这个页面 + 这组变量名 + 作用域」压成 key。
// 变量值不参与：一条记录服务多次输入；回放时再注入当前值。
func buildActCacheKey(instruction, rawURL string, vars map[string]string, scope Scope) (string, error) {
	payload := struct {
		Version      int      `json:"v"`
		Instruction  string   `json:"instruction"`
		URL          string   `json:"url"`
		VariableKeys []string `json:"variableKeys,omitempty"`
		Within       string   `json:"within,omitempty"`
		Ignore       []string `json:"ignore,omitempty"`
	}{
		Version:      actCacheVersion,
		Instruction:  normalizeActInstruction(instruction),
		URL:          normalizeActCacheURL(rawURL),
		VariableKeys: sortedKeys(vars),
		Within:       strings.TrimSpace(scope.Within),
		Ignore:       cleanSorted(scope.Ignore),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// normalizeActInstruction 收敛同一意图的不同写法：大小写、连续空白、句尾标点。
//
// 动作缓存原来按整句精确匹配，模型跨会话换个说法（「点击 Edit 按钮」/
// 「点击 Tours-Description 的 Edit 按钮」/ 英文）就永远 miss，等于没缓存。
// 不做同义词级归一（那需要模型），但至少把纯格式差异吃掉。
func normalizeActInstruction(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimRight(s, "。.!！?？,，;；:：、")
}

func sortedKeys(vars map[string]string) []string {
	if len(vars) == 0 {
		return nil
	}
	out := make([]string, 0, len(vars))
	for k := range vars {
		if strings.TrimSpace(k) != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func cleanSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// normalizeActCacheURL 让等价 URL 落到同一个 key：
//   - host/scheme 小写，path 去尾斜杠
//   - query 排序，去掉 utm / 点击追踪参数
//   - hash 路由保留（含 hash 里的 query），因为 CMS 的视图在 # 后面
func normalizeActCacheURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		u.Path = "/"
	}
	u.Fragment = normalizeActCacheFragment(u.Fragment)
	u.RawFragment = ""
	q := u.Query()
	for k := range q {
		if actCacheTrackingParam(k) {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func normalizeActCacheFragment(frag string) string {
	frag = strings.TrimSpace(frag)
	frag = strings.TrimPrefix(frag, "!")
	if !strings.HasPrefix(frag, "/") {
		return ""
	}
	route, rawQuery, _ := strings.Cut(frag, "?")
	route = strings.TrimRight(route, "/")
	if route == "" {
		route = "/"
	}
	if rawQuery == "" {
		return route
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return route + "?" + rawQuery
	}
	return route + "?" + vals.Encode()
}

func actCacheTrackingParam(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(k, "utm_") {
		return true
	}
	switch k {
	case "gclid", "fbclid", "msclkid", "yclid", "_ga", "_gl", "ref", "ref_src":
		return true
	default:
		return false
	}
}

// cacheableActions 判断这次学到的动作能不能落盘。
//
// 含 fill/type 且参数不是 %var% 模板的调用默认不缓存：instruction 里直接写的
// "secret" 很可能就是密码 / token，写进缓存等于落盘。点击、hover、select 不受影响。
func cacheableActions(actions []ObserveAction, vars map[string]string) (bool, string) {
	if len(actions) == 0 {
		return false, "no_actions"
	}
	for _, a := range actions {
		method, _ := canonicalActMethod(a.Method)
		if method != "fill" && method != "type" {
			continue
		}
		if len(a.Arguments) == 0 {
			return false, "no_arguments"
		}
		for _, arg := range a.Arguments {
			if strings.TrimSpace(arg) == "" {
				continue
			}
			refs := varRefs(arg)
			if len(refs) == 0 {
				return false, "literal_input"
			}
			for _, name := range refs {
				if _, ok := vars[name]; !ok {
					return false, "literal_input"
				}
			}
		}
	}
	return true, ""
}

package browser

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ErrURLBlocked 表示 URL 被安全策略拒绝；工具层统一映射为 CodeDenied。
var ErrURLBlocked = errors.New("browser: url blocked")

// Policy 集中处理 URL 白名单 / 私网拦截 / 协议校验。
// 放在工具执行前，避免每个 browser_* 各写一套判断。
type Policy struct {
	allowedDomains       []string
	blockPrivateNetworks bool
}

// NewPolicy 从配置构造策略。
func NewPolicy(allowedDomains []string, blockPrivateNetworks bool) *Policy {
	domains := make([]string, 0, len(allowedDomains))
	for _, d := range allowedDomains {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, ".")))
		if d != "" {
			domains = append(domains, d)
		}
	}
	return &Policy{allowedDomains: domains, blockPrivateNetworks: blockPrivateNetworks}
}

// Check 校验一个待导航的 URL。
//
// 规则：
//   - 只允许 http / https；
//   - allowedDomains 非空时，主机必须等于或属于白名单域；
//   - blockPrivateNetworks 时拒绝 localhost、私网 IP 字面量和 .local。
//
// 这里不做 DNS 解析：解析既慢又可能被 DNS rebinding 绕过，
// 真正的隔离应当由浏览器 profile / 容器负责；字符串级检查只是第一道门。
func (p *Policy) Check(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%w: empty url", ErrURLBlocked)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid url: %v", ErrURLBlocked, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: only http(s) is allowed, got %q", ErrURLBlocked, scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrURLBlocked)
	}
	if len(p.allowedDomains) > 0 && !matchDomain(host, p.allowedDomains) {
		return fmt.Errorf("%w: %s is not in allowedDomains", ErrURLBlocked, host)
	}
	if p.blockPrivateNetworks {
		if isPrivateHost(host) {
			return fmt.Errorf("%w: %s is a private/local address", ErrURLBlocked, host)
		}
	}
	return nil
}

func matchDomain(host string, allowed []string) bool {
	for _, d := range allowed {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func isPrivateHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "local" || strings.HasSuffix(host, ".local") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

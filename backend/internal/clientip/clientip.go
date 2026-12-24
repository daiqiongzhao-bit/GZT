package clientip

import (
	"net"
	"os"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// 默认仅信任本机回环地址（宿主机同机 nginx 直连转发）。
// 跨机反代或 Docker 网桥网关转发时，通过 TRUSTED_PROXIES 环境变量显式配置代理 IP/CIDR（逗号分隔）。
const defaultTrustedEnv = "127.0.0.1/32,::1/128"

var cache struct {
	sync.RWMutex
	raw  string
	nets []*net.IPNet
}

// CIDRs 返回规范化后的合法 CIDR 列表（单个 IP 自动补 /32 或 /128），供 Gin r.SetTrustedProxies 复用。
// 非法条目直接忽略，保证 Gin 解析恒成功，不会因配置笔误触发未知回退状态。
func CIDRs() []string {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if raw == "" {
		raw = defaultTrustedEnv
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, item := range parts {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if strings.Contains(s, ":") {
				s += "/128"
			} else {
				s += "/32"
			}
		}
		if _, ipnet, err := net.ParseCIDR(s); err == nil {
			out = append(out, ipnet.String())
		}
	}
	return out
}

func trustedNets() []*net.IPNet {
	raw := strings.Join(CIDRs(), ",")
	cache.RLock()
	if cache.raw == raw && cache.nets != nil {
		n := cache.nets
		cache.RUnlock()
		return n
	}
	cache.RUnlock()

	var nets []*net.IPNet
	for _, item := range CIDRs() {
		if _, ipnet, err := net.ParseCIDR(item); err == nil {
			nets = append(nets, ipnet)
		}
	}

	cache.Lock()
	cache.raw, cache.nets = raw, nets
	cache.Unlock()
	return nets
}

func isTrusted(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// RemoteIP 提取不可伪造的 socket 对端 IP（去掉端口）。
func RemoteIP(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	ra := strings.TrimSpace(c.Request.RemoteAddr)
	if host, _, err := net.SplitHostPort(ra); err == nil {
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
		return host
	}
	if ip := net.ParseIP(ra); ip != nil {
		return ip.String()
	}
	return ra
}

// Resolve 返回客户端真实 IP：
//   - 仅当 socket 对端属于可信代理（TRUSTED_PROXIES，默认本机回环）时才采信 X-Forwarded-For / X-Real-IP；
//   - XFF 链从右往左逐级跳过可信代理，取第一个非可信代理地址，避免伪造左侧 XFF；
//   - 对端不是可信代理时完全忽略转发头，直接用对端 IP，杜绝伪造 IP 绕过登录限流。
func Resolve(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	peerStr := RemoteIP(c)
	nets := trustedNets()
	if !isTrusted(net.ParseIP(peerStr), nets) {
		return peerStr
	}

	if xff := c.GetHeader("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		ips := make([]net.IP, 0, len(parts))
		for _, p := range parts {
			if ip := net.ParseIP(strings.TrimSpace(p)); ip != nil {
				ips = append(ips, ip)
			}
		}
		if len(ips) > 0 {
			for i := len(ips) - 1; i >= 0; i-- {
				if !isTrusted(ips[i], nets) {
					return ips[i].String()
				}
			}
			return ips[0].String()
		}
	}
	if xri := strings.TrimSpace(c.GetHeader("X-Real-IP")); xri != "" {
		if ip := net.ParseIP(xri); ip != nil {
			return ip.String()
		}
	}
	return peerStr
}

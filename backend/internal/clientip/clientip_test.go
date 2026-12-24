package clientip

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func ctxWith(remote, xff, xri string) *gin.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/api/auth/login", nil)
	c.Request.RemoteAddr = remote
	if xff != "" {
		c.Request.Header.Set("X-Forwarded-For", xff)
	}
	if xri != "" {
		c.Request.Header.Set("X-Real-IP", xri)
	}
	return c
}

func TestResolveIgnoresSpoofedHeadersFromUntrustedPeer(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1/32,::1/128")
	c := ctxWith("203.0.113.9:5555", "1.2.3.4", "5.6.7.8")
	if got := Resolve(c); got != "203.0.113.9" {
		t.Fatalf("untrusted peer spoofed XFF should be ignored, got %s", got)
	}
}

func TestResolveTrustedProxyRightToLeftChain(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1/32,::1/128,10.0.0.0/8")
	c := ctxWith("127.0.0.1:8080", "198.51.100.1, 203.0.113.2, 10.0.0.1", "")
	if got := Resolve(c); got != "203.0.113.2" {
		t.Fatalf("expected rightmost untrusted hop 203.0.113.2, got %s", got)
	}
	c2 := ctxWith("127.0.0.1:8080", "198.51.100.1, 10.0.0.9, 10.0.0.1", "")
	if got := Resolve(c2); got != "198.51.100.1" {
		t.Fatalf("expected client 198.51.100.1 after skipping trusted hops, got %s", got)
	}
	c4 := ctxWith("[::1]:1234", "", "198.51.100.55")
	if got := Resolve(c4); got != "198.51.100.55" {
		t.Fatalf("expected IPv6 loopback trusted X-Real-IP, got %s", got)
	}
}

func TestResolveUntrustedCustomCIDR(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "172.18.0.2/32")
	c := ctxWith("172.18.0.2:9999", "198.51.100.99", "")
	if got := Resolve(c); got != "198.51.100.99" {
		t.Fatalf("configured gateway proxy should be trusted, got %s", got)
	}
}

func TestCIDRsNormalizedAndSafeForGin(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1, 172.18.0.0/16, bad-host, ::1")
	r := gin.New()
	if err := r.SetTrustedProxies(CIDRs()); err != nil {
		t.Fatalf("SetTrustedProxies rejected normalized CIDRs: %v", err)
	}
}

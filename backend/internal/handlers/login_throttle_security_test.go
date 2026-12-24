package handlers

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestLoginThrottleCannotBypassByRotatingXFF(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1,::1")

	loginMutex.Lock()
	loginAttempts = map[string]*loginAttempt{}
	loginLastSweep = time.Time{}
	loginMutex.Unlock()

	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/api/auth/login", nil)
		c.Request.RemoteAddr = "198.51.100.77:40000"
		c.Request.Header.Set("X-Forwarded-For", fmt.Sprintf("10.99.%d.%d", i/256, i%256))

		ip := realClientIP(c)
		if ip != "198.51.100.77" {
			t.Fatalf("spoofed XFF leaked into realClientIP: %s", ip)
		}
		key := "victim|" + ip
		locked, _ := checkLoginThrottle(key)
		if locked {
			t.Fatalf("unexpected early lock at attempt %d", i)
		}
		recordLoginFailure(key)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/api/auth/login", nil)
	c.Request.RemoteAddr = "198.51.100.77:40001"
	c.Request.Header.Set("X-Forwarded-For", "10.1.1.1")
	locked, left := checkLoginThrottle("victim|" + realClientIP(c))
	if !locked || left == "" {
		t.Fatalf("expected account+realIP throttle to lock after 5 failures, locked=%v left=%s", locked, left)
	}

	loginMutex.Lock()
	loginAttempts = map[string]*loginAttempt{}
	loginMutex.Unlock()
}

func TestLoginAttemptsSweepExpiredAndCapSize(t *testing.T) {
	loginMutex.Lock()
	defer loginMutex.Unlock()

	now := time.Now()
	loginLastSweep = now
	loginAttempts = map[string]*loginAttempt{}
	loginAttempts["old|1.1.1.1"] = &loginAttempt{count: 2, firstTime: now.Add(-30 * time.Minute)}
	loginAttempts["locked|1.1.1.2"] = &loginAttempt{count: 6, firstTime: now.Add(-30 * time.Minute), lockUntil: now.Add(5 * time.Minute)}

	sweepLoginAttemptsLocked(now.Add(2 * time.Minute))
	if _, ok := loginAttempts["old|1.1.1.1"]; ok {
		t.Fatal("expired attempt entry should be swept")
	}
	if _, ok := loginAttempts["locked|1.1.1.2"]; !ok {
		t.Fatal("still-locked attempt entry must not be swept")
	}

	loginLastSweep = now
	for i := 0; i < loginMaxMapEntries+500; i++ {
		loginAttempts[fmt.Sprintf("flood%d|2.2.2.2", i)] = &loginAttempt{count: 1, firstTime: now.Add(-time.Hour)}
	}
	sweepLoginAttemptsLocked(now)
	if len(loginAttempts) > loginMaxMapEntries {
		t.Fatalf("map size %d exceeds cap %d", len(loginAttempts), loginMaxMapEntries)
	}

	loginAttempts = map[string]*loginAttempt{}
	loginLastSweep = time.Time{}
}

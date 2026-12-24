package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebhookTimeoutReturnsPromptly(t *testing.T) {
	orig := robotTimeout
	robotTimeout = 80 * time.Millisecond
	t.Cleanup(func() { robotTimeout = orig })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	start := time.Now()
	err := sendWecomRobot(srv.URL, "hello", nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error for hanging webhook")
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("webhook call took too long despite timeout: %v", elapsed)
	}
}

func TestWebhookRejectsHTTP502HTMLAndBadErrcode(t *testing.T) {
	srv502 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}))
	defer srv502.Close()
	if err := sendDingtalk(srv502.URL, "", "hi"); err == nil {
		t.Fatal("502 HTML response must return error, not false success")
	}

	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"keywords not in content"}`))
	}))
	defer srvErr.Close()
	if err := sendWecomRobot(srvErr.URL, "hi", nil); err == nil {
		t.Fatal("non-zero errcode must return error")
	}
}

func TestWebhookSignURLWithoutQuestionMark(t *testing.T) {
	gotQuery := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	if err := sendDingtalk(srv.URL+"/hook", "SECsecret", "test"); err != nil {
		t.Fatalf("sendDingtalk failed: %v", err)
	}
	if !strings.Contains(gotQuery, "timestamp=") || !strings.Contains(gotQuery, "sign=") {
		t.Fatalf("expected timestamp & sign query params, got %q", gotQuery)
	}
}

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-backend/internal/middleware"
)

func TestIsDirectIPAccess(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"64.90.12.35:63666", true},
		{"64.90.12.35", true},
		{"[2001:db8::1]:63666", true},
		{"[2001:db8::1]", true},
		{"tunnel.yyffi.com", false},
		{"tunnel.yyffi.com:443", false},
		{"localhost:63666", false},
		{"", false},
	}
	for _, c := range cases {
		req := httptest.NewRequest("POST", "/api/v1/user/login", nil)
		req.Host = c.host
		if got := IsDirectIPAccess(req); got != c.want {
			t.Errorf("Host=%q: got %v, want %v", c.host, got, c.want)
		}
	}
}

func TestLicenseGuardDirectIPRecoveryOnly(t *testing.T) {
	verifyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":false,"reason":"域名不匹配"}`))
	}))
	defer verifyServer.Close()

	middleware.UpdateCheckParams(verifyServer.URL, "test-license-key", "old.example.com", "old.example.com", "https:")
	middleware.ForceSyncCheck()
	defer func() {
		middleware.UpdateCheckParams("", "", "", "", "")
		middleware.ForceSyncCheck()
	}()

	if tier, _ := middleware.GetLicenseTier(); tier != middleware.TierBlocked {
		t.Fatalf("expected TierBlocked, got %v", tier)
	}

	wrapped := LicenseGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		host    string
		path    string
		allowed bool
	}{
		{"64.90.12.35:63666", "/api/v1/user/login", true},
		{"64.90.12.35:63666", "/api/v1/config/get", true},
		{"64.90.12.35:63666", "/api/v1/license/config", true},
		{"64.90.12.35:63666", "/api/v1/license/info", true},
		{"64.90.12.35:63666", "/api/v1/tunnel/create", false},
		{"64.90.12.35:63666", "/api/v1/node/create", false},
		{"64.90.12.35:63666", "/api/v1/forward/delete", false},
		{"64.90.12.35:63666", "/api/v1/config/save", false},
		{"tunnel.yyffi.com", "/api/v1/user/login", false},
		{"tunnel.yyffi.com", "/api/v1/tunnel/create", false},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, c.path, nil)
		req.Host = c.host
		res := httptest.NewRecorder()
		wrapped.ServeHTTP(res, req)
		body := res.Body.String()
		blocked := strings.Contains(body, `"code":403`)
		if blocked == c.allowed {
			t.Errorf("Host=%q Path=%q: allowed=%v blocked=%v body=%s", c.host, c.path, c.allowed, blocked, body)
		}
	}
}

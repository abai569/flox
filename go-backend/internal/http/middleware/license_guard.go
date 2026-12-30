package middleware

import (
	"net"
	"net/http"
	"strings"

	"go-backend/internal/http/response"
	"go-backend/internal/middleware"
)

// IsDirectIPAccess reports whether the request Host is a bare IP (optional port).
// Direct IP:port access is the always-available admin recovery channel.
func IsDirectIPAccess(r *http.Request) bool {
	if r == nil {
		return false
	}
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return net.ParseIP(host) != nil
}

// isDirectIPRecoveryPath limits direct IP:port access during TierBlocked to
// login + license domain repair only. All other operations stay blocked.
func isDirectIPRecoveryPath(path string) bool {
	switch path {
	case "/api/v1/user/login",
		"/api/v1/config/get",
		"/api/v1/config/list",
		"/api/v1/captcha/check",
		"/api/v1/captcha/verify",
		"/api/v1/captcha/generate",
		"/api/v1/license/info",
		"/api/v1/license/config":
		return true
	default:
		return false
	}
}

// LicenseGuard middleware blocks all access if license is TierBlocked.
// TierFree and TierPremium flow through to handler-level enforcement.
func LicenseGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Whitelist: license endpoints + WebSocket for agent/panel/terminal connectivity
		if r.URL.Path == "/api/v1/license/info" || r.URL.Path == "/api/v1/license/config" || r.URL.Path == "/system-info" || r.URL.Path == "/node-terminal/ws" {
			next.ServeHTTP(w, r)
			return
		}

		tier, reason := middleware.GetLicenseTier()
		if tier == middleware.TierBlocked {
			// IP:端口 直连仅开放登录与授权域名修复，禁止任何其它操作。
			if IsDirectIPAccess(r) && isDirectIPRecoveryPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			response.WriteJSON(w, response.Err(403, "访问被拒绝：授权无效 ("+reason+")"))
			return
		}

		next.ServeHTTP(w, r)
	})
}

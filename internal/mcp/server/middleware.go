package server

import (
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"

	"sl-cli/internal/mcp/spec"
)

// originGuard 拒绝来自非白名单、非 loopback 页面的浏览器请求（防跨站调用与 DNS rebinding）；
// 不带 Origin 的请求（Agent 等非浏览器客户端）放行
func originGuard(allowed []string, next http.Handler) http.Handler {
	set := make(map[string]bool, len(allowed))
	for _, o := range allowed {
		set[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, set) {
			http.Error(w, "Forbidden: origin not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func originAllowed(origin string, allowed map[string]bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if allowed[strings.ToLower(u.Scheme+"://"+u.Host)] {
		return true
	}
	return spec.IsLoopbackHost(u.Hostname())
}

// bearerAuth 校验 Authorization: Bearer <token>；token 为空时不校验（此时只会监听 loopback，由 E8 保证）
func bearerAuth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, got, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") ||
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sl-cli"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

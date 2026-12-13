package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	authsvc "github.com/godeps/gonacos/pkg/auth"
	"github.com/godeps/gonacos/pkg/observability"
	"github.com/godeps/gonacos/pkg/protocol"
)

type claimsKey struct{}

// ClaimsFromContext returns the verified claims injected by authMiddleware,
// or a zero Claims value when no token was presented.
func ClaimsFromContext(ctx context.Context) authsvc.Claims {
	if v, ok := ctx.Value(claimsKey{}).(authsvc.Claims); ok {
		return v
	}
	return authsvc.Claims{}
}

// authMiddleware verifies access tokens and enforces admin-only routes.
//
// Legacy mode remains permissive for embedded callers. Required mode also
// protects console/client APIs and checks individual config permissions.
// Design:
//   - Open paths (health, login, bootstrap, UI) skip verification entirely.
//   - Admin-only paths (user/role/permission CRUD, ops backup/restore, pprof)
//     require a valid globalAdmin token — a missing or non-admin token is
//     rejected. pprof endpoints are matched by prefix because they expose
//     live process state (heap, goroutines, CPU profile) that an
//     unauthenticated caller could misuse for reconnaissance or secret
//     extraction.
//   - All other paths: a missing token is allowed (anonymous), a presented
//     token is verified and rejected if invalid or expired.
//
// The SDK sends accessToken as a query parameter (GET) or form parameter
// (POST), not as an Authorization header, so the middleware checks all three
// sources in order: Authorization header → accessToken query → accessToken
// form.
type authMiddleware struct {
	auth     *authsvc.Service
	required bool
	audit    AuditLogger
	next     http.Handler
	tokenOK  *observability.Counter
	tokenBad *observability.Counter
	// rejectionMissingToken counts admin-only requests that arrived
	// with no token at all — a missing-token on an open path is fine,
	// but a missing token on /v3/admin/* is a misconfigured client or
	// an unauthenticated probe. Distinct from rejectionInvalidToken
	// (token presented but failed verification) and rejectionAccessDenied
	// (valid token but insufficient permissions) so operators can
	// distinguish the three attack patterns in /metrics.
	rejectionMissingToken *observability.Counter
	rejectionInvalidToken *observability.Counter
	rejectionAccessDenied *observability.Counter
}

func newAuthMiddleware(auth *authsvc.Service, next http.Handler, registry *observability.Registry) http.Handler {
	return newAuthMiddlewareWithPolicy(auth, next, registry, false, nil)
}

func newAuthMiddlewareWithPolicy(auth *authsvc.Service, next http.Handler, registry *observability.Registry, required bool, audit AuditLogger) http.Handler {
	mw := &authMiddleware{auth: auth, next: next, required: required, audit: audit}
	if registry != nil {
		mw.tokenOK = registry.Counter("gonacos_token_validations_total", map[string]string{"result": "valid"})
		mw.tokenBad = registry.Counter("gonacos_token_validations_total", map[string]string{"result": "invalid"})
		mw.rejectionMissingToken = registry.Counter("gonacos_auth_rejections_total", map[string]string{"reason": "missing_token"})
		mw.rejectionInvalidToken = registry.Counter("gonacos_auth_rejections_total", map[string]string{"reason": "invalid_token"})
		mw.rejectionAccessDenied = registry.Counter("gonacos_auth_rejections_total", map[string]string{"reason": "access_denied"})
	}
	return mw
}

// openPaths bypass auth entirely. Login and bootstrap must work without a
// token; health/state/UI are public.
var authMiddlewareOpenPaths = map[string]struct{}{
	"/v3/console/health/liveness":     {},
	"/v3/console/health/readiness":    {},
	"/v3/admin/core/state/liveness":   {},
	"/v3/admin/core/state/readiness":  {},
	"/v3/admin/core/state":            {},
	"/v3/console/server/state":        {},
	"/v3/console/server/announcement": {},
	"/v3/console/server/guide":        {},
	"/v3/auth/user/login":             {},
	"/v1/auth/users/login":            {},
	"/v3/auth/user/admin":             {},
}

// adminOnlyExactPaths require a valid globalAdmin token. Exact match so that
// "/v3/auth/user" does not match "/v3/auth/user/login". These paths are
// under /v3/auth/, not /v3/admin/, so the adminOnlyPrefixes entry for
// /v3/admin/ does not cover them.
var adminOnlyExactPaths = map[string]struct{}{
	"/v3/auth/user":            {},
	"/v3/auth/user/list":       {},
	"/v3/auth/user/search":     {},
	"/v3/auth/role":            {},
	"/v3/auth/role/list":       {},
	"/v3/auth/role/search":     {},
	"/v3/auth/permission":      {},
	"/v3/auth/permission/list": {},
	"/v3/auth/permission/has":  {},
}

// adminOnlyPrefixes require a valid globalAdmin token for any path that
// starts with the prefix. Used for subtrees that should be admin-only in
// their entirety.
var adminOnlyPrefixes = []string{
	// /v3/admin/ covers all admin routes — namespace CRUD, config CRUD,
	// AI CRUD (prompt/skill/agentspec/a2a/mcp/apitomcp/dify/mcp-router),
	// cluster ops, plugin ops, loader ops, and ops (backup/restore/metrics/
	// pprof). The public state/health endpoints under /v3/admin/core/state
	// are in authMiddlewareOpenPaths and allowed through before this check.
	// Fail-closed: any new admin route is admin-only by default; add the
	// route to authMiddlewareOpenPaths explicitly to make it public.
	"/v3/admin/",
}

func (m *authMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/nacos")
	open := isAuthMiddlewareOpenPath(path)
	// Required mode initializes the administrator at startup. Its bootstrap
	// endpoint must not become an anonymous recovery path after user deletion.
	if m.required && path == "/v3/auth/user/admin" {
		open = false
	}
	if open || path == "/metrics" || path == "/v3/console/ui" || strings.HasPrefix(path, "/v3/console/ui/") {
		m.next.ServeHTTP(w, r)
		return
	}

	token, err := extractAccessToken(r)
	if err != nil {
		m.invalidRequest(w, r, "invalid form parameters")
		return
	}
	var claims authsvc.Claims
	if token != "" {
		claims, err = m.auth.VerifyTokenContext(r.Context(), token)
		if err != nil {
			m.reject(w, r, err, "invalid_token")
			return
		}
		if m.tokenOK != nil {
			m.tokenOK.Inc()
		}
		r = r.WithContext(context.WithValue(r.Context(), claimsKey{}, claims))
	}

	_, adminOnly := adminOnlyExactPaths[path]
	for _, prefix := range adminOnlyPrefixes {
		adminOnly = adminOnly || strings.HasPrefix(path, prefix)
	}
	business := strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v2/") || strings.HasPrefix(path, "/v3/")
	action, scopedConfig := configHTTPPermission(path, r.Method)
	if m.required && business && !scopedConfig {
		adminOnly = true
	}
	if (adminOnly || (m.required && business)) && token == "" {
		m.reject(w, r, authsvc.ErrInvalidToken, "missing_token")
		return
	}
	if adminOnly && !claims.GlobalAdmin {
		m.reject(w, r, authsvc.ErrAccessDenied, "access_denied")
		return
	}
	if m.required && scopedConfig {
		if err := readAuthForm(r); err != nil {
			m.invalidRequest(w, r, "invalid form parameters")
			return
		}
		namespaceID := strings.TrimSpace(r.Form.Get("namespaceId"))
		groupName := strings.TrimSpace(r.Form.Get("groupName"))
		dataID := strings.TrimSpace(r.Form.Get("dataId"))
		if groupName == "" || dataID == "" || strings.ContainsAny(namespaceID, " \t\r\n") {
			m.invalidRequest(w, r, "groupName and dataId are required; namespaceId must not contain whitespace")
			return
		}
		resource := authsvc.ConfigResource(namespaceID, groupName, dataID)
		if err := m.auth.AuthorizeContext(r.Context(), claims, resource, action); err != nil {
			m.reject(w, r, err, "access_denied")
			return
		}
	}

	if m.required && business && m.audit != nil {
		// Record downstream validation failures too. Handler-specific mutation
		// events remain unchanged; this event never includes the request body.
		recorder := &authResponseWriter{ResponseWriter: w, status: http.StatusOK}
		m.next.ServeHTTP(recorder, r)
		if recorder.status >= http.StatusBadRequest {
			auditLog(m.audit, r, AuditActionRequestFailed, path, fmt.Sprintf("http status=%d", recorder.status), AuditResultFailure)
		}
		return
	}
	m.next.ServeHTTP(w, r)
}

// Only these single-configuration routes support scoped non-admin access.
// Other APIs, including list/export/import/history/batch operations, remain
// administrator-only in required mode.
func configHTTPPermission(path, method string) (string, bool) {
	if path == "/v3/client/cs/config" && method == http.MethodGet {
		return "r", true
	}
	if path == "/v3/console/cs/config" {
		switch method {
		case http.MethodGet:
			return "r", true
		case http.MethodPost, http.MethodDelete:
			return "w", true
		}
	}
	return "", false
}

func (m *authMiddleware) reject(w http.ResponseWriter, r *http.Request, err error, reason string) {

	if isStateFailure(err) {
		auditLog(m.audit, r, AuditActionRequestFailed, r.URL.Path, "state_unavailable", AuditResultFailure)
		writeStateFailure(w, err)
		return
	}

	if reason == "missing_token" || reason == "invalid_token" {
		if m.tokenBad != nil {
			m.tokenBad.Inc()
		}
	}
	var counter *observability.Counter
	switch reason {
	case "missing_token":
		counter = m.rejectionMissingToken
	case "invalid_token":
		counter = m.rejectionInvalidToken
	case "access_denied":
		counter = m.rejectionAccessDenied
	}
	if counter != nil {
		counter.Inc()
	}
	auditLog(m.audit, r, AuditActionAuthRejected, r.URL.Path, reason, AuditResultFailure)
	writeAuthMiddlewareError(w, err)
}

func (m *authMiddleware) invalidRequest(w http.ResponseWriter, r *http.Request, message string) {
	auditLog(m.audit, r, AuditActionRequestFailed, r.URL.Path, message, AuditResultFailure)
	protocol.WriteError(w, http.StatusBadRequest, protocol.Error{Code: protocol.CodeParameterValidateError, Message: message})
}

type authResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *authResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *authResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *authResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *authResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// extractAccessToken checks the bearer header, query, then form body. Parsing
// errors are returned before ParseForm's cached values can hide a bad request.
func extractAccessToken(r *http.Request) (string, error) {
	if h := r.Header.Get(authsvc.AuthorizationHeader); h != "" {
		if token := authsvc.ParseAuthorization(h); token != "" {
			return token, nil
		}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", err
	}
	if token := query.Get("accessToken"); token != "" {
		return token, nil
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if err := readAuthForm(r); err != nil {
			return "", err
		}
		return r.PostForm.Get("accessToken"), nil
	}
	return "", nil
}

// readAuthForm also handles DELETE form bodies, which net/http.ParseForm
// does not consume. It preserves the parsed values for the actual handler.
func readAuthForm(r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		return err
	}
	if r.Body == nil || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return err
	}
	for key, vals := range values {
		if _, ok := r.Form[key]; !ok {
			r.Form[key] = vals
		}
		if _, ok := r.PostForm[key]; !ok {
			r.PostForm[key] = vals
		}
	}
	return nil
}

func isAuthMiddlewareOpenPath(path string) bool {
	_, ok := authMiddlewareOpenPaths[path]
	return ok
}

func writeAuthMiddlewareError(w http.ResponseWriter, err error) {
	if writeStateFailure(w, err) {
		return
	}
	status := http.StatusUnauthorized
	code := protocol.CodeAccessDenied
	switch {
	case errors.Is(err, authsvc.ErrExpiredToken):
		code = protocol.CodeAccessDenied
	case errors.Is(err, authsvc.ErrInvalidToken):
		code = protocol.CodeAccessDenied
	case errors.Is(err, authsvc.ErrAccessDenied):
		status = http.StatusForbidden
	}
	protocol.WriteError(w, status, protocol.Error{
		Code:    code,
		Message: err.Error(),
	})
}

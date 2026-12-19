// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/auth"
)

const (
	sessionCookieName = "kc_session"
	csrfCookieName    = "kc_csrf"
)

type authContextKey string

const userContextKey authContextKey = "auth_user"

// userFromCtx returns the authenticated user from the request context, or nil.
func userFromCtx(ctx context.Context) *auth.User {
	u, _ := ctx.Value(userContextKey).(*auth.User)
	return u
}

// bearerContextKey marks requests authenticated via bearer token (CSRF exempt).
type bearerContextKey struct{}

// isBearerAuth reports whether the request was authenticated by a bearer token.
func isBearerAuth(ctx context.Context) bool {
	v, _ := ctx.Value(bearerContextKey{}).(bool)
	return v
}

// localIdentityContextKey marks requests authenticated via the loopback
// X-Kaos-Local-User header (CSRF exempt, loopback-only).
type localIdentityContextKey struct{}

// isLocalIdentity reports whether the request was authenticated via the
// loopback local-identity path.
func isLocalIdentity(ctx context.Context) bool {
	v, _ := ctx.Value(localIdentityContextKey{}).(bool)
	return v
}

// mcpAgentIdentity stores the verified identity of an active in-run agent
// authenticating to an MCP endpoint via X-Kaos-Run-Id + Bearer run secret.
type mcpAgentIdentity struct {
	RunID           string
	AgentName       string
	ProjectName     string
	Roles           []string
	MCPAllowedTools []string
}

type mcpAgentContextKey struct{}

func mcpAgentFromCtx(ctx context.Context) *mcpAgentIdentity {
	v, _ := ctx.Value(mcpAgentContextKey{}).(*mcpAgentIdentity)
	return v
}

// isMCPPath reports whether path targets a root or project-scoped MCP endpoint.
func isMCPPath(path string) bool {
	if path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return true
	}
	if strings.HasPrefix(path, "/api/p/") {
		if strings.HasSuffix(path, "/mcp") || strings.HasSuffix(path, "/mcp/sse") {
			return true
		}
	}
	return false
}

// sessionMiddleware reads the session cookie and injects the user into the context.
// If no valid session cookie is found, it falls back to checking an
// Authorization: Bearer <token> header. Bearer-authenticated requests are
// flagged in context so csrfMiddleware can skip CSRF enforcement.
// On MCP endpoints (/mcp, /mcp/*, /api/p/*/mcp*), session cookies are ignored
// (per FR-1) and authentication accepts only per-run agent secrets, Bearer user
// tokens, or loopback X-Kaos-Local-User.
// It is a no-op for non-MCP paths when the server has no auth store configured.
func (s *Server) sessionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isMCPPath(r.URL.Path) {
			// 1. In-run agent secret (X-Kaos-Run-Id + Bearer <run-secret>).
			if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
				token := strings.TrimPrefix(hdr, "Bearer ")
				if runID := strings.TrimSpace(r.Header.Get("X-Kaos-Run-Id")); runID != "" {
					if ag := s.validateActiveAgentRun(runID, token); ag != nil {
						ctx := context.WithValue(r.Context(), mcpAgentContextKey{}, ag)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
				// 2. Bearer user token.
				if s.cfg.Auth != nil {
					if user, _ := s.cfg.Auth.ValidateToken(token); user != nil {
						ctx := context.WithValue(r.Context(), userContextKey, user)
						ctx = context.WithValue(ctx, bearerContextKey{}, true)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
			}
			// 3. Loopback X-Kaos-Local-User (gated strictly by raw TCP peer RemoteAddr).
			if s.cfg.Auth != nil {
				if email := r.Header.Get("X-Kaos-Local-User"); email != "" && isLoopback(r.RemoteAddr) {
					if user, _ := s.cfg.Auth.GetUser(email); user != nil {
						ctx := context.WithValue(r.Context(), userContextKey, user)
						ctx = context.WithValue(ctx, localIdentityContextKey{}, true)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
			}
			// Cookie-only or unauthenticated MCP requests proceed with no auth
			// context so requireAuth rejects them with 401 Unauthorized.
			next.ServeHTTP(w, r)
			return
		}

		if s.cfg.Auth != nil {
			// 1. Try session cookie.
			if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
				if user, _ := s.cfg.Auth.GetSession(cookie.Value); user != nil {
					ctx := context.WithValue(r.Context(), userContextKey, user)
					r = r.WithContext(ctx)
					next.ServeHTTP(w, r)
					return
				}
			}
			// 2. Try Authorization: Bearer <token>.
			if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
				token := strings.TrimPrefix(hdr, "Bearer ")
				if user, _ := s.cfg.Auth.ValidateToken(token); user != nil {
					ctx := context.WithValue(r.Context(), userContextKey, user)
					ctx = context.WithValue(ctx, bearerContextKey{}, true)
					r = r.WithContext(ctx)
				}
			}
			// 3. Try X-Kaos-Local-User (loopback-only trusted identity).
			if userFromCtx(r.Context()) == nil {
				if email := r.Header.Get("X-Kaos-Local-User"); email != "" {
					if isLoopback(r.RemoteAddr) {
						if user, _ := s.cfg.Auth.GetUser(email); user != nil {
							ctx := context.WithValue(r.Context(), userContextKey, user)
							ctx = context.WithValue(ctx, localIdentityContextKey{}, true)
							r = r.WithContext(ctx)
						}
						// Unknown email: leave unauthenticated → downstream 401.
					}
					// Non-loopback: ignore header entirely (don't 401 differently).
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// csrfMiddleware enforces the double-submit cookie pattern for non-GET mutations.
// Auth endpoints, bearer-token requests, and the bootstrap user-creation call are exempt.
func (s *Server) csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// MCP endpoints never accept session cookies; bearer/agent/loopback
		// requests are CSRF-exempt and unauthenticated requests 401 in requireAuth.
		if isMCPPath(r.URL.Path) || mcpAgentFromCtx(r.Context()) != nil {
			next.ServeHTTP(w, r)
			return
		}
		// Bearer-authenticated and local-identity requests are not vulnerable to CSRF.
		if isBearerAuth(r.Context()) || isLocalIdentity(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		// Unauthenticated mutations: requireAuth will reject with 401.
		// CSRF is irrelevant when there is no session to forge against, and
		// returning 403/csrf_missing here masks the underlying 401, which
		// makes "session expired" indistinguishable from "missing CSRF".
		if userFromCtx(r.Context()) == nil {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/auth/") {
			next.ServeHTTP(w, r)
			return
		}
		// Bootstrap path: first-ever user creation requires no CSRF.
		if r.URL.Path == "/api/admin/users" && s.cfg.Auth != nil {
			if count, _ := s.cfg.Auth.UserCount(); count == 0 {
				next.ServeHTTP(w, r)
				return
			}
		}
		csrfCookie, err := r.Cookie(csrfCookieName)
		if err != nil || csrfCookie.Value == "" {
			writeJSON(w, http.StatusForbidden, apiError("csrf_missing", "CSRF cookie missing; re-login required"))
			return
		}
		if r.Header.Get("X-CSRF-Token") != csrfCookie.Value {
			writeJSON(w, http.StatusForbidden, apiError("csrf_invalid", "X-CSRF-Token header does not match cookie"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAuth is a global middleware that returns 401 for unauthenticated requests
// on all paths except the explicitly exempt ones listed below.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Exempt: anything not under /api/ and not an MCP endpoint. The SPA
		// shell (index.html, assets, and all client-side routes like /login or
		// /p/<project>/...) is served by handleFrontend and must always load so
		// the client-side router can redirect unauthenticated users to /login.
		if !strings.HasPrefix(path, "/api/") && !isMCPPath(path) {
			next.ServeHTTP(w, r)
			return
		}

		// MCP endpoints (root /mcp* and /api/p/{project}/mcp*) require Bearer
		// token, active in-run agent secret, or loopback local identity.
		if isMCPPath(path) {
			ctx := r.Context()
			if mcpAgentFromCtx(ctx) != nil || isBearerAuth(ctx) || (isLocalIdentity(ctx) && isLoopback(r.RemoteAddr)) {
				next.ServeHTTP(w, r)
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		// Exempt: login, health, and version endpoints.
		if path == "/api/auth/login" || path == "/api/health" || path == "/api/version" {
			next.ServeHTTP(w, r)
			return
		}

		// Exempt: WebSocket upgrades. The handler does its own auth check and
		// closes the connection with code 4401 if unauthenticated, so the JS
		// client (which only treats 4401 as auth-failure) stops reconnecting.
		// A plain HTTP 401 here would surface as close code 1006 and the
		// client would reconnect forever, spewing requests.
		if strings.HasPrefix(path, "/api/p/") && strings.HasSuffix(path, "/ws") {
			next.ServeHTTP(w, r)
			return
		}

		// Exempt: bootstrap — first user creation when no users exist yet.
		if path == "/api/admin/users" && r.Method == http.MethodPost && s.cfg.Auth != nil {
			if count, _ := s.cfg.Auth.UserCount(); count == 0 {
				next.ServeHTTP(w, r)
				return
			}
		}

		if userFromCtx(r.Context()) == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleLogin handles POST /api/auth/login
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("auth_disabled", "authentication not configured"))
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON"))
		return
	}
	user, err := s.cfg.Auth.Authenticate(req.Email, req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("invalid_credentials", "invalid email or password"))
		return
	}
	sessionID, err := s.cfg.Auth.CreateSession(user.Email)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	csrfToken := randomHex(16)
	secure := s.cfg.TLSOn
	maxAge := int(s.cfg.Auth.SessionTTL / time.Second)

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    csrfToken,
		Path:     "/",
		HttpOnly: false, // readable by JS for double-submit
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

// handleLogout handles POST /api/auth/logout
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && s.cfg.Auth != nil {
		_ = s.cfg.Auth.DeleteSession(cookie.Value)
	}
	// Even on logout, set the same security attributes the login cookies use.
	// Browsers honour Secure/SameSite on Set-Cookie deletion and gosec flags
	// the absence as a CWE-614 issue, so apply for hygiene.
	secure := s.cfg.TLSOn
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: false, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleMe handles GET /api/auth/me
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "not logged in"))
		return
	}
	roleMap := map[string][]string{}
	for name, p := range s.projects {
		if roles := p.Config().RolesFor(user.Email); len(roles) > 0 {
			roleMap[name] = roles
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"email":        user.Email,
		"display_name": user.DisplayName,
		"roles":        roleMap,
	})
}

// handleCreateUser handles POST /api/admin/users
// The very first user can be created without authentication (bootstrap).
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("auth_disabled", "authentication not configured"))
		return
	}
	count, err := s.cfg.Auth.UserCount()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	user := userFromCtx(r.Context())
	if count > 0 && user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required to add more users"))
		return
	}
	if count > 0 && !s.appUserHasRole(user, RoleProductOwner) {
		writeJSON(w, http.StatusForbidden, apiError("forbidden", "product-owner role required"))
		return
	}
	var req struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON"))
		return
	}
	if req.Email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "email and password are required"))
		return
	}
	if req.DisplayName == "" {
		req.DisplayName = req.Email
	}
	if err := s.cfg.Auth.CreateUser(req.Email, req.DisplayName, req.Password, false); err != nil {
		writeJSON(w, http.StatusConflict, apiError("conflict", err.Error()))
		return
	}
	user, _ = s.cfg.Auth.GetUser(req.Email)
	writeJSON(w, http.StatusCreated, map[string]any{"user": user})
}

// randomHex generates n random bytes and returns them as a lowercase hex string.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// isLoopback reports whether addr (host:port or bare host) originates from a
// loopback address (127.0.0.0/8 or ::1). Returns false for parse errors so
// that the caller treats unparseable addresses as non-loopback.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// addr may be a bare host with no port.
		host = addr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

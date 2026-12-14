package api

import (
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/tidemarq/tidemarq/internal/auth"
)

// sensitiveQueryKeys are query-parameter names whose values must never reach
// the request log. Currently just the short-lived WebSocket auth token.
var sensitiveQueryKeys = []string{"token"}

// requestLogger is a drop-in replacement for chi's middleware.Logger that
// redacts sensitive query-string values before writing the access log line.
// Chi's own Logger prints the raw RequestURI and leaks /ws?token=<jwt>.
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		log.Printf("%s %s %d %dB %s",
			r.Method, redactURL(r.URL), ww.Status(), ww.BytesWritten(),
			time.Since(start).Round(time.Millisecond))
	})
}

// maxRequestBodyBytes caps the body of any single request at 1 MiB. Every
// current endpoint takes small JSON envelopes — logins, mount definitions,
// job configs — which fit comfortably inside this ceiling. The cap guards
// against an unauthenticated POST (login) streaming an attacker-controlled
// gigabyte into memory.
const maxRequestBodyBytes = 1 << 20

// maxBodyBytes caps each request's body at the given byte limit so
// json.Decoder cannot be coerced into unbounded allocations.
func maxBodyBytes(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// redactURL returns u's string form with every sensitive query value
// replaced by REDACTED. Safe on nil / empty query.
func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	if u.RawQuery == "" {
		return u.Path
	}
	q := u.Query()
	dirty := false
	for _, k := range sensitiveQueryKeys {
		if q.Has(k) {
			q.Set(k, "REDACTED")
			dirty = true
		}
	}
	if !dirty {
		return u.RequestURI()
	}
	clone := *u
	clone.RawQuery = q.Encode()
	return clone.RequestURI()
}

// requirePasswordCurrent blocks every authenticated request except the
// change-password endpoint when the user's JWT carries the
// PasswordChangeRequired flag. Must be chained after authSvc.Middleware so
// claims are present in the request context. Returns 403 with code
// "password_change_required" — the frontend uses this code to know it should
// render the forced-change view.
func requirePasswordCurrent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if claims != nil && claims.PasswordChangeRequired &&
			!(r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/change-password") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"password change required","code":"password_change_required"}`)) //nolint:errcheck
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders sets defensive HTTP response headers on every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; form-action 'self'")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

// Routes builds and returns the application router.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.RealIP)
	r.Use(maxBodyBytes(maxRequestBodyBytes))
	r.Use(securityHeaders)

	// Public endpoints.
	r.Get("/health", s.handleHealth)
	r.Post("/api/v1/auth/login", s.handleLogin)

	// WebSocket — authenticated via short-lived token in query param.
	r.Get("/ws", s.handleWS)

	// Authenticated endpoints.
	r.Group(func(r chi.Router) {
		r.Use(s.authSvc.Middleware)

		// Change-password is reachable as soon as the user is authenticated,
		// even if the account is flagged as needing a password change. This
		// is the one endpoint that can clear the flag, so it must sit outside
		// the requirePasswordCurrent gate.
		r.Post("/api/v1/auth/change-password", s.handleChangePassword)

		// All other authenticated endpoints sit inside this nested group and
		// are blocked while the account is flagged. Chi requires Use() to be
		// declared before any routes on the router it applies to, so the
		// nested group exists purely to anchor that ordering.
		r.Group(func(r chi.Router) {
			r.Use(requirePasswordCurrent)

			// WS token issuance — any authenticated user.
			r.Get("/api/v1/auth/ws-token", s.handleWSToken)

			// Admin-only: user management.
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))

				r.Get("/api/v1/users", s.handleListUsers)
				r.Post("/api/v1/users", s.handleCreateUser)
				r.Get("/api/v1/users/{id}", s.handleGetUser)
				r.Put("/api/v1/users/{id}", s.handleUpdateUser)
				r.Delete("/api/v1/users/{id}", s.handleDeleteUser)
			})

			// Job management: read access for all authenticated users.
			r.Get("/api/v1/jobs", s.handleListJobs)
			r.Get("/api/v1/jobs/schedule-preview", s.handleSchedulePreview)
			r.Get("/api/v1/jobs/{id}", s.handleGetJob)

			// Job write access: admin and operator.
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin", "operator"))

				r.Post("/api/v1/jobs", s.handleCreateJob)
				r.Put("/api/v1/jobs/{id}", s.handleUpdateJob)
				r.Delete("/api/v1/jobs/{id}", s.handleDeleteJob)
				r.Post("/api/v1/jobs/{id}/run", s.handleRunJob)
				r.Post("/api/v1/jobs/{id}/verify", s.handleVerifyJob)
				r.Post("/api/v1/jobs/{id}/pause", s.handlePauseJob)
				r.Post("/api/v1/jobs/{id}/resume", s.handleResumeJob)
			})

			// Conflicts: read for all authenticated; resolve/clear for admin/operator.
			r.Get("/api/v1/conflicts", s.handleListConflicts)
			r.Get("/api/v1/conflicts/{id}", s.handleGetConflict)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin", "operator"))
				r.Post("/api/v1/conflicts/{id}/resolve", s.handleResolveConflict)
				r.Post("/api/v1/conflicts/clear-resolved", s.handleClearResolvedConflicts)
			})

			// Versions and quarantine: read for all; restore/clear for admin/operator.
			r.Get("/api/v1/versions", s.handleListVersions)
			r.Get("/api/v1/quarantine", s.handleListQuarantine)
			r.Get("/api/v1/quarantine/removed", s.handleListRemovedQuarantine)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin", "operator"))
				r.Post("/api/v1/versions/{id}/restore", s.handleRestoreVersion)
				r.Post("/api/v1/quarantine/{id}/restore", s.handleRestoreQuarantine)
				r.Delete("/api/v1/quarantine/{id}", s.handleDeleteQuarantine)
				r.Post("/api/v1/quarantine/clear-removed", s.handleClearRemovedQuarantine)
			})

			// Mounts: admin/operator write, all authenticated read.
			r.Get("/api/v1/mounts", s.handleListMounts)
			r.Get("/api/v1/mounts/{id}", s.handleGetMount)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin", "operator"))
				r.Post("/api/v1/mounts", s.handleCreateMount)
				r.Put("/api/v1/mounts/{id}", s.handleUpdateMount)
				r.Delete("/api/v1/mounts/{id}", s.handleDeleteMount)
				r.Post("/api/v1/mounts/{id}/test", s.handleTestMount)
			})

			// Settings: read by any authenticated user; write is admin only.
			r.Get("/api/v1/settings", s.handleGetSettings)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.Put("/api/v1/settings", s.handleUpdateSettings)
			})

			// Directory browser: admin/operator only. The handler accepts any
			// absolute path (it's the picker that feeds job source/destination
			// selection), so a Viewer-role token would otherwise be able to
			// enumerate the host filesystem the service process can see.
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin", "operator"))
				r.Get("/api/v1/browse", s.handleBrowse)
			})

			// Audit log: all authenticated can read; export is admin only.
			r.Get("/api/v1/audit", s.handleListAuditLog)
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole("admin"))
				r.Get("/api/v1/audit/export", s.handleExportAuditLog)
			})
		})
	})

	// Static frontend.
	r.Handle("/*", staticHandler(s.cfg.Server.StaticDir))

	return r
}

// Package http serves the ecs-phoenix-ext dashboard, wallboard, JSON API and
// health endpoints. It renders server-side Go templates — no JS framework.
package http

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/identity"
	"github.com/fiztoz/ecs-phoenix-ext/internal/mcp"
	"github.com/fiztoz/ecs-phoenix-ext/internal/ops"
	"github.com/fiztoz/ecs-phoenix-ext/internal/poller"
	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

//go:embed views/dashboard.html views/wallboard.html views/icon.svg
var assets embed.FS

// SnapshotSource is what the HTTP layer reads from the poller.
type SnapshotSource interface {
	Snapshot() poller.Snapshot
	StaleThreshold() time.Duration
}

// DashboardLaunch exchanges a single-use Phoenix ticket and verifies the
// resulting read-only dashboard session; it is never consulted by callerAuth.
type DashboardLaunch interface {
	Exchange(http.ResponseWriter, *http.Request)
	HasSession(*http.Request) bool
}

// Deps wires the server.
type Deps struct {
	Launch    DashboardLaunch
	Namespace string
	BasePath  string // e.g. "/storage"; "/" for local dev
	UIToken   string // empty falls back to Phoenix identity (health is always open)
	// AllowAnonymousRead explicitly opens telemetry routes for local
	// development when no authenticator is configured.
	AllowAnonymousRead bool
	// Identity verifies X-Phoenix-Identity from the Phoenix extension
	// gateway; nil means the header is refused (PHOENIX_IDENTITY_SECRET
	// unset). See callerAuth.
	Identity *identity.Verifier
	Version  string // reported as MCP serverInfo.version
	// ExtensionID is this extension's id in Phoenix's catalog; the usage
	// guide builds the gateway URL from it.
	ExtensionID string
	Snapshots   SnapshotSource
	Store       store.Store
	Log         *slog.Logger
}

// Server is the ecs-phoenix-ext HTTP server.
type Server struct {
	deps Deps
	tmpl *template.Template
	icon []byte
	ops  *ops.Service
	mcp  *mcp.Server
	// sessions backs the ecs_ui_session cookie with opaque random ids;
	// in-memory, single-replica (see sessionStore).
	sessions *sessionStore
}

// New parses templates and builds the server.
func New(deps Deps) (*Server, error) {
	funcs := template.FuncMap{
		"bytes": HumanBytes,
		"pct": func(p *float64) string {
			if p == nil {
				return "—"
			}
			return fmt.Sprintf("%.1f%%", *p)
		},
		"ts": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.UTC().Format("2006-01-02 15:04 UTC")
		},
		"age": func(t time.Time, now time.Time) string {
			if t.IsZero() {
				return "—"
			}
			d := now.Sub(t)
			switch {
			case d < time.Minute:
				return fmt.Sprintf("%ds", int(d.Seconds()))
			case d < time.Hour:
				return fmt.Sprintf("%dm", int(d.Minutes()))
			case d < 24*time.Hour:
				return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
			default:
				// ECS can report metering current only to a timestamp days
				// old; "51h20m" hides that, "2d3h" does not.
				return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
			}
		},
	}
	tmpl, err := template.New("").Funcs(funcs).ParseFS(assets, "views/*.html")
	if err != nil {
		return nil, fmt.Errorf("http: parse templates: %w", err)
	}
	icon, err := assets.ReadFile("views/icon.svg")
	if err != nil {
		return nil, fmt.Errorf("http: read icon: %w", err)
	}
	svc := &ops.Service{DefaultNamespace: deps.Namespace, Snapshots: deps.Snapshots, Store: deps.Store}
	version := deps.Version
	if version == "" {
		version = "dev"
	}
	return &Server{deps: deps, tmpl: tmpl, icon: icon, ops: svc,
		mcp:      mcp.New(svc, deps.Log, "ecs-phoenix-ext", version),
		sessions: newSessionStore(12 * time.Hour)}, nil
}

// Handler returns the mux with routes registered under BASE_PATH and, when
// BASE_PATH != "/", also at the root (local `go run` convenience and so
// probes work with or without the Ingress prefix).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.register(mux, s.deps.BasePath)
	if s.deps.BasePath != "/" {
		s.register(mux, "/")
	}
	if s.deps.Launch != nil {
		// Reject old credential-bearing links before ServeMux canonicalizes a path
		// or appends a slash: no redirect may copy an incoming credential.
		return s.securityHeaders(func(w http.ResponseWriter, r *http.Request) {
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || q.Has("ticket") || q.Has("ui_token") {
				s.relaunch(w, http.StatusBadRequest)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	return mux
}

func (s *Server) register(mux *http.ServeMux, prefix string) {
	p := strings.TrimRight(prefix, "/")

	// Open routes.
	mux.HandleFunc("GET "+p+"/icon.svg", s.securityHeaders(s.handleIcon))
	mux.HandleFunc("GET "+p+"/health/live", s.securityHeaders(s.handleLive))
	mux.HandleFunc("GET "+p+"/health/ready", s.securityHeaders(s.handleReady))
	mux.HandleFunc("GET "+p+"/health/quota", s.securityHeaders(s.handleQuotaAll))
	// Keep the legacy per-bucket path usable by monitors, but report only the
	// aggregate result so an open probe cannot reveal bucket membership.
	mux.HandleFunc("GET "+p+"/health/quota/{bucket}", s.securityHeaders(s.handleQuotaAll))

	// Programmatic API and MCP use their own credentials. The new dashboard
	// cookie cannot authenticate query APIs, even those used by legacy clients.
	read := func(h http.HandlerFunc) http.HandlerFunc {
		return s.securityHeaders(s.callerAuth(identity.ScopeRead, h))
	}
	if s.deps.Launch != nil {
		if prefix == s.deps.BasePath {
			mux.HandleFunc("POST "+p+"/session", s.securityHeaders(s.deps.Launch.Exchange))
			mux.HandleFunc("GET "+p+"/{$}", s.securityHeaders(s.ticketDashboard(s.handleDashboard)))
			mux.HandleFunc("GET "+p+"/wallboard", s.securityHeaders(s.ticketDashboard(s.handleWallboard)))
		}
		mux.HandleFunc("GET "+p+"/api/buckets", read(s.handleAPIBuckets))
	} else {
		mux.HandleFunc("GET "+p+"/", s.securityHeaders(s.uiAuth(s.handleDashboard)))
		mux.HandleFunc("GET "+p+"/wallboard", s.securityHeaders(s.uiAuth(s.handleWallboard)))
		mux.HandleFunc("GET "+p+"/api/buckets", s.securityHeaders(s.uiAuth(s.handleAPIBuckets)))
	}
	mux.HandleFunc("GET "+p+"/api/v1/whoami", read(s.handleV1WhoAmI))
	mux.HandleFunc("GET "+p+"/api/v1/namespace", read(s.handleV1Namespace))
	mux.HandleFunc("GET "+p+"/api/v1/buckets", read(s.handleV1Buckets))
	mux.HandleFunc("GET "+p+"/api/v1/buckets/{bucket}", read(s.handleV1Bucket))
	mux.HandleFunc("GET "+p+"/api/v1/buckets/{bucket}/activity", read(s.handleV1BucketActivity))
	// MCP checks per-tool scopes itself; callerAuth only requires a caller.
	// GET/DELETE reach the handler so it can answer the transport's 405.
	mcpHandler := s.securityHeaders(s.callerAuth("", s.mcp.ServeHTTP))
	for _, m := range []string{"POST", "GET", "DELETE"} {
		mux.HandleFunc(m+" "+p+"/mcp", mcpHandler)
	}
}

// ticketDashboard is applied only to the registered server-rendered views.
func (s *Server) ticketDashboard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.deps.Launch.HasSession(r) {
			s.relaunch(w, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) relaunch(w http.ResponseWriter, status int) {
	http.Error(w, "Launch the ECS dashboard again from Phoenix.", status)
}

// securityHeaders sets the locked header set on every response.
// frame-ancestors 'self' lets a same-host Phoenix admin iframe work and
// blocks random sites. Never '*' in v1.
func (s *Server) securityHeaders(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "frame-ancestors 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next(w, r)
	}
}

// uiAuth guards dashboard/API/form routes with Phoenix identity or UI_TOKEN.
// Health endpoints are deliberately NOT behind this guard: Phoenix HTTP
// monitors hit them without a Bearer token.
//
// Credential hand-off: a valid Authorization: Bearer or legacy ui_token
// parameter is exchanged for a session
// cookie carrying an opaque random id (never the credential itself), because
// the extension's own links and subsequent navigations cannot carry the
// token forward. The iframe embedding Phoenix is same-host, so the
// cookie is first-party; SameSite=Lax keeps cross-site top-level POSTs from
// replaying it.
// Query hand-offs redirect to the same path without ui_token.
func (s *Server) uiAuth(next http.HandlerFunc) http.HandlerFunc {
	serveClean := func(w http.ResponseWriter, r *http.Request) {
		if !redirectWithoutUIToken(w, r) {
			next(w, r)
		}
	}
	withIdentity := s.callerAuth(identity.ScopeRead, serveClean)
	return func(w http.ResponseWriter, r *http.Request) {
		// A supplied Phoenix identity is authoritative and never falls back to
		// UI_TOKEN if it is invalid or lacks read scope.
		if r.Header.Get(identity.Header) != "" {
			withIdentity(w, r)
			return
		}
		want := s.deps.UIToken
		if want == "" {
			if s.deps.AllowAnonymousRead && s.deps.Identity == nil {
				serveClean(w, r)
				return
			}
			s.uiAuthError(w, r, http.StatusUnauthorized, "unauthorized")
			return
		}
		// Session cookie from an earlier hand-off: an opaque id backed by
		// the in-memory store, not the credential.
		if c, err := r.Cookie(uiCookieName); err == nil && s.sessions.valid(c.Value) {
			serveClean(w, r)
			return
		}
		got := bearerToken(r)
		if got == "" {
			if err := r.ParseForm(); err == nil {
				got = r.Form.Get("ui_token")
			}
		}
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			s.uiAuthError(w, r, http.StatusUnauthorized, "unauthorized")
			return
		}
		// Valid credential: swap it for a fresh opaque session id so
		// follow-up navigations inside the extension stay authenticated
		// without the token reappearing in URLs or in the cookie itself.
		id, err := s.sessions.issue()
		if err != nil {
			http.Error(w, "session issuance failed", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     uiCookieName,
			Value:    id,
			Path:     uiCookiePath(s.deps.BasePath),
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   12 * 60 * 60,
		})
		serveClean(w, r)
	}
}

// redirectWithoutUIToken replaces an authenticated query hand-off with a
// same-path URL that preserves unrelated query parameters. URL.Query decodes
// parameter names before Del, so encoded and repeated ui_token keys are all
// removed from the redirect target.
func redirectWithoutUIToken(w http.ResponseWriter, r *http.Request) bool {
	query := r.URL.Query()
	if _, ok := query["ui_token"]; !ok {
		return false
	}
	query.Del("ui_token")
	cleanURL := *r.URL
	cleanURL.RawQuery = query.Encode()
	cleanURL.ForceQuery = false
	http.Redirect(w, r, cleanURL.RequestURI(), http.StatusSeeOther)
	return true
}

func (s *Server) uiAuthError(w http.ResponseWriter, r *http.Request, status int, message string) {
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.Contains(r.URL.Path, "/api/") ||
		strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSONErr(w, status, message)
		return
	}
	http.Error(w, message, status)
}

// uiCookieName is the session cookie set after a successful UI_TOKEN hand-off.
const uiCookieName = "ecs_ui_session"

// uiCookiePath scopes the session cookie to the extension's Ingress prefix so
// it is never sent to Phoenix or sibling extensions on the same host.
func uiCookiePath(basePath string) string {
	p := strings.TrimRight(basePath, "/")
	if p == "" {
		return "/"
	}
	return p
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
		return strings.TrimSpace(h[len(p):])
	}
	return ""
}

// --- health ---

func (s *Server) handleLive(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	snap := s.deps.Snapshots.Snapshot()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if snap.PollOK {
		_, _ = w.Write([]byte("ok"))
		return
	}
	// This endpoint is unauthenticated, so never echo LastError: it can wrap
	// transport errors carrying the internal ECS host, port and TLS detail.
	// The poller already logs the full error.
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("last poll failed"))
}

func (s *Server) handleQuotaAll(w http.ResponseWriter, _ *http.Request) {
	snap := s.deps.Snapshots.Snapshot()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if snap.NamespaceConfirmedOver {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("over quota"))
		return
	}
	for _, b := range snap.Buckets {
		if b.ConfirmedOver {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("over quota"))
			return
		}
	}
	_, _ = w.Write([]byte("ok"))
}

// --- icon ---

func (s *Server) handleIcon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	_, _ = w.Write(s.icon)
}

// --- JSON API ---

// The legacy /api/buckets wire types live in package ops so REST v1 and MCP
// serve the identical shapes.
type (
	apiBucket   = ops.Bucket
	apiActivity = ops.Activity
)

func (s *Server) handleAPIBuckets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.ops.Report())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

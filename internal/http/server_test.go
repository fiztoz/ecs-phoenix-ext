package http

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/poller"
	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

type fakeSnap struct {
	snap poller.Snapshot
	th   time.Duration
}

func (f *fakeSnap) Snapshot() poller.Snapshot     { return f.snap }
func (f *fakeSnap) StaleThreshold() time.Duration { return f.th }

func newTestServer(t *testing.T, snap poller.Snapshot, mem *store.Mem, ui string) *Server {
	t.Helper()
	s, err := New(Deps{
		Namespace:          "prod-ns",
		BasePath:           "/",
		UIToken:            ui,
		AllowAnonymousRead: ui == "", // Ordinary handler tests opt into development mode.
		Snapshots:          &fakeSnap{snap: snap, th: time.Hour},
		Store:              mem,
		Log:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func goodSnapshot() poller.Snapshot {
	q := int64(107374182400)
	pct := 11.0
	return poller.Snapshot{
		Namespace:        "prod-ns",
		PolledAt:         time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC),
		PollOK:           true,
		NamespaceBytes:   11811160064,
		NamespaceObjects: 2,
		Buckets: []poller.BucketState{{
			Name:         "sample-bkt",
			Namespace:    "prod-ns",
			UsedBytes:    11811160064,
			Objects:      2,
			QuotaBytes:   &q,
			UsedPercent:  &pct,
			UptodateTill: time.Date(2026, 8, 18, 9, 50, 0, 0, time.UTC),
		}},
	}
}

func TestAPIBucketsWireShape(t *testing.T) {
	mem := store.NewMem()
	s := newTestServer(t, goodSnapshot(), mem, "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/buckets", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}

	raw := rr.Body.Bytes()
	lower := strings.ToLower(string(raw))
	for _, banned := range []string{"\"token\"", "\"password\"", "x-sds-auth-token", "dsn"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("wire body leaks %q: %s", banned, string(raw))
		}
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, key := range []string{"namespace", "polled_at", "poll_ok", "last_error",
		"namespace_used_bytes", "namespace_objects", "stale_after_seconds", "buckets"} {
		if _, ok := body[key]; !ok {
			t.Errorf("missing snake_case key %q", key)
		}
	}
	buckets := body["buckets"].([]any)
	b0 := buckets[0].(map[string]any)
	for _, key := range []string{"name", "used_bytes", "objects", "mpu_bytes", "quota_bytes",
		"used_percent", "stale", "at_quota", "over_streak", "confirmed_over"} {
		if _, ok := b0[key]; !ok {
			t.Errorf("bucket missing snake_case key %q", key)
		}
	}
	if b0["used_bytes"].(float64) != 11811160064 {
		t.Errorf("used_bytes = %v", b0["used_bytes"])
	}

	// quota_bytes must be null when unset
	snap := goodSnapshot()
	snap.Buckets[0].QuotaBytes = nil
	snap.Buckets[0].UsedPercent = nil
	s2 := newTestServer(t, snap, mem, "")
	rr2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, "/api/buckets", nil))
	var body2 map[string]any
	_ = json.Unmarshal(rr2.Body.Bytes(), &body2)
	b2 := body2["buckets"].([]any)[0].(map[string]any)
	if b2["quota_bytes"] != nil {
		t.Fatalf("quota_bytes must be null when unset, got %v", b2["quota_bytes"])
	}
}

func TestCSPHeader(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), "")
	for _, path := range []string{"/", "/api/buckets", "/wallboard", "/health/ready"} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		csp := rr.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-ancestors 'self'") {
			t.Errorf("%s: CSP = %q, want frame-ancestors 'self'", path, csp)
		}
		if rr.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff", path)
		}
	}
}

func TestHealthReady(t *testing.T) {
	ok := goodSnapshot()
	fail := goodSnapshot()
	fail.PollOK = false
	fail.LastError = "ecs: POST https://ecs.internal.example/object/billing?namespace=prod-ns returned HTTP 503"

	s := newTestServer(t, ok, store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("ready with good poll = %d, want 200", rr.Code)
	}
	if body := rr.Body.String(); body != "ok" {
		t.Fatalf("ready with good poll body = %q, want %q", body, "ok")
	}

	s = newTestServer(t, fail, store.NewMem(), "")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready after poll failure = %d, want 503", rr.Code)
	}
	if body := rr.Body.String(); body != "last poll failed" {
		t.Fatalf("ready after poll failure body = %q, want fixed public response", body)
	}
}

// /health/ready is unauthenticated by design (Phoenix monitors hit it), so it
// must never echo poller error text: those wrap transport errors that name the
// internal ECS management host, its port and TLS diagnostics.
func TestHealthReadyDoesNotLeakInternalDetail(t *testing.T) {
	fail := goodSnapshot()
	fail.PollOK = false
	fail.LastError = `ecs: login: Get "https://internal-ecs.corp:4443/login": x509: certificate signed by unknown authority`

	s := newTestServer(t, fail, store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready after poll failure = %d, want 503", rr.Code)
	}
	body := rr.Body.String()
	if body != "last poll failed" {
		t.Errorf("ready body = %q, want %q", body, "last poll failed")
	}
	for _, banned := range []string{"internal-ecs.corp", "internal-ecs", "x509", "4443"} {
		if strings.Contains(body, banned) {
			t.Errorf("ready body leaks %q: %s", banned, body)
		}
	}

	// The healthy path is unchanged.
	s = newTestServer(t, goodSnapshot(), store.NewMem(), "")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("ready with good poll = %d, want 200", rr.Code)
	}
	if got := rr.Body.String(); got != "ok" {
		t.Errorf("ready body = %q, want %q", got, "ok")
	}
}

func TestHealthQuota(t *testing.T) {
	over := goodSnapshot()
	over.Buckets[0].ConfirmedOver = true
	over.Buckets[0].OverStreak = 2
	namespaceOver := goodSnapshot()
	namespaceOver.NamespaceConfirmedOver = true
	namespaceOver.NamespaceOverStreak = 3

	s := newTestServer(t, goodSnapshot(), store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/quota", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("quota all under = %d, want 200", rr.Code)
	}
	if body := rr.Body.String(); body != "ok" {
		t.Fatalf("quota all under body = %q, want %q", body, "ok")
	}

	s = newTestServer(t, over, store.NewMem(), "")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/quota", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("confirmed over = %d, want 503", rr.Code)
	}
	if body := rr.Body.String(); body != "over quota" {
		t.Fatalf("confirmed over body = %q, want fixed public response", body)
	}

	s = newTestServer(t, namespaceOver, store.NewMem(), "")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/quota", nil))
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "over quota" {
		t.Fatalf("namespace over = (%d, %q), want (503, %q)", rr.Code, rr.Body.String(), "over quota")
	}

	// The legacy per-bucket path deliberately has aggregate semantics: known
	// and unknown names receive identical status and body in either state.
	for _, tc := range []struct {
		name string
		path string
		snap poller.Snapshot
		code int
		body string
	}{
		{"known name while over", "/health/quota/sample-bkt", over, http.StatusServiceUnavailable, "over quota"},
		{"unknown name while over", "/health/quota/ghost-bkt", over, http.StatusServiceUnavailable, "over quota"},
		{"known name while under", "/health/quota/sample-bkt", goodSnapshot(), http.StatusOK, "ok"},
		{"unknown name while under", "/health/quota/ghost-bkt", goodSnapshot(), http.StatusOK, "ok"},
	} {
		s = newTestServer(t, tc.snap, store.NewMem(), "")
		rr = httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rr.Code != tc.code || rr.Body.String() != tc.body {
			t.Errorf("%s = (%d, %q), want (%d, %q)", tc.name, rr.Code, rr.Body.String(), tc.code, tc.body)
		}
	}
}

func TestUITokenGuard(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), "test-ui-value")

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/buckets", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API = %d, want 401", rr.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/buckets", nil)
	req.Header.Set("Authorization", "Bearer test-ui-value")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("authenticated API = %d, want 200", rr.Code)
	}

	// Health stays open — Phoenix monitors carry no Bearer credential.
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("health must stay open, got %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon.svg", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("icon must stay open, got %d", rr.Code)
	}
}

func TestAuthenticationFailsClosedByDefault(t *testing.T) {
	s, err := New(Deps{
		Namespace: "prod-ns",
		BasePath:  "/",
		Snapshots: &fakeSnap{snap: goodSnapshot(), th: time.Hour},
		Store:     store.NewMem(),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/"},
		{http.MethodGet, "/wallboard"},
		{http.MethodGet, "/api/buckets"},
		{http.MethodGet, "/api/v1/namespace"},
		{http.MethodPost, "/mcp"},
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	if rr.Code != http.StatusOK {
		t.Errorf("health live = %d, want 200", rr.Code)
	}
}

// The Phoenix iframe flow: the gated /frame redirect arrives once with the
// credential in the query, and every later navigation (wallboard link, form
// POST) must keep working off the exchanged session cookie alone.
func TestUITokenCookieExchange(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), "test-ui-value")
	h := s.Handler()

	// Hand-off: ui_token authenticates, sets the cookie, and redirects to the
	// same path without retaining the token or dropping unrelated parameters.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/?ui_token=test-ui-value&view=compact", nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("ui_token hand-off = %d, want 303", rr.Code)
	}
	if got := rr.Header().Get("Location"); got != "/?view=compact" {
		t.Fatalf("ui_token hand-off Location = %q, want %q", got, "/?view=compact")
	}
	var session *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == "ecs_ui_session" {
			session = c
		}
	}
	if session == nil {
		t.Fatal("hand-off did not set the ecs_ui_session cookie")
	}
	if !session.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
	if !session.Secure {
		t.Error("session cookie must be Secure")
	}
	if session.SameSite != http.SameSiteLaxMode {
		t.Errorf("session cookie SameSite = %v, want Lax", session.SameSite)
	}

	// Following the redirect with only the new cookie renders the dashboard.
	req := httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil)
	req.AddCookie(session)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("clean hand-off target = %d, want 200", rr.Code)
	}

	// Follow-up navigation with ONLY the cookie — no token in the URL.
	for _, path := range []string{"/", "/wallboard", "/api/buckets"} {
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(session)
		rr = httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("cookie-authenticated GET %s = %d, want 200", path, rr.Code)
		}
	}

	// A repeated launch is also cleaned when the browser already has a valid
	// session cookie; the cookie fast path must not retain the query token.
	req = httptest.NewRequest(http.MethodGet, "/?ui_token=test-ui-value&view=compact", nil)
	req.AddCookie(session)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/?view=compact" {
		t.Errorf("cookie-authenticated hand-off = %d Location %q, want 303 and clean URL",
			rr.Code, rr.Header().Get("Location"))
	}

	// A wrong cookie value is rejected.
	req = httptest.NewRequest(http.MethodGet, "/api/buckets", nil)
	req.AddCookie(&http.Cookie{Name: "ecs_ui_session", Value: "wrong"})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("wrong cookie = %d, want 401", rr.Code)
	}

	// Bearer hand-off also sets the cookie.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer test-ui-value")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("bearer hand-off = %d, want 200", rr.Code)
	}
	found := false
	for _, c := range rr.Result().Cookies() {
		if c.Name == "ecs_ui_session" {
			found = true
		}
	}
	if !found {
		t.Error("bearer hand-off did not set the session cookie")
	}
}

func TestUITokenRedirectRemovesEquivalentQueryKeys(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	for _, key := range []string{"ui_token", "%75i_token"} {
		query := key + "=" + url.QueryEscape(s.deps.UIToken) + "&view=compact&ui_token=unused"
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/wallboard?"+query, nil))
		if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/wallboard?view=compact" {
			t.Errorf("handoff using %s: got %d; want 303 to the clean wallboard URL", key, rr.Code)
		}
	}
}

// Explicit anonymous development mode does not issue an authentication cookie.
func TestUITokenCookieNotSetWhenOpen(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("open UI = %d, want 200", rr.Code)
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == "ecs_ui_session" {
			t.Fatal("session cookie set although UI_TOKEN is empty")
		}
	}
}

// sessionCookieFromHandOff performs the one-time hand-off, deriving the
// parameter value from the configured deps field (never a literal), and
// returns the issued session cookie.
func sessionCookieFromHandOff(t *testing.T, s *Server) *http.Cookie {
	t.Helper()
	q := url.Values{}
	q.Set("ui_token", s.deps.UIToken)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/?"+q.Encode(), nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("hand-off = %d, want 303", rr.Code)
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == "ecs_ui_session" {
			return c
		}
	}
	t.Fatal("hand-off did not set the ecs_ui_session cookie")
	return nil
}

// The cookie carries an opaque random hex id, never the credential; the
// credential itself is rejected as a cookie value, while the Bearer header
// keeps working on /api/v1. The dummy credential is the test name, so no
// credential literal appears in source.
func TestUITokenCookieOpaqueSessionID(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	h := s.Handler()
	session := sessionCookieFromHandOff(t, s)

	if session.Value == s.deps.UIToken {
		t.Fatal("session cookie carries the configured credential")
	}
	if raw, err := hex.DecodeString(session.Value); err != nil || len(raw) != 32 {
		t.Errorf("session cookie value is not a 32-byte hex id (err=%v)", err)
	}

	// Follow-up requests with only the cookie authenticate, on both the
	// uiAuth-guarded UI routes and the callerAuth-guarded /api/v1.
	for _, path := range []string{"/", "/api/buckets", "/api/v1/buckets"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(session)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("cookie-authenticated GET %s = %d, want 200", path, rr.Code)
		}
	}

	// The configured credential used directly as cookie value is rejected.
	bad := *session
	bad.Value = s.deps.UIToken
	for _, path := range []string{"/api/buckets", "/api/v1/buckets"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&bad)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("credential-as-cookie GET %s = %d, want 401", path, rr.Code)
		}
	}

	// Authorization header still authenticates /api/v1, statelessly.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/buckets", nil)
	req.Header.Set("Authorization", "Bearer "+s.deps.UIToken)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("bearer-authenticated /api/v1/buckets = %d, want 200", rr.Code)
	}
}

// An expired session id no longer validates (injected store clock).
func TestUITokenSessionExpiry(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	now := time.Now()
	s.sessions.now = func() time.Time { return now }
	session := sessionCookieFromHandOff(t, s)

	now = now.Add(13 * time.Hour) // past the 12h ttl
	for _, path := range []string{"/api/buckets", "/api/v1/buckets"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(session)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("expired session GET %s = %d, want 401", path, rr.Code)
		}
	}
}

// Sessions live in memory: a fresh Server (restart) rejects a cookie issued
// by the previous one; the Phoenix hand-off re-issues a working session.
func TestUITokenSessionLostOnRestart(t *testing.T) {
	old := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	session := sessionCookieFromHandOff(t, old)

	fresh := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	req := httptest.NewRequest(http.MethodGet, "/api/buckets", nil)
	req.AddCookie(session)
	rr := httptest.NewRecorder()
	fresh.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("pre-restart cookie on fresh server = %d, want 401", rr.Code)
	}

	// Re-launch via the hand-off issues a new working session.
	session2 := sessionCookieFromHandOff(t, fresh)
	req = httptest.NewRequest(http.MethodGet, "/api/buckets", nil)
	req.AddCookie(session2)
	rr = httptest.NewRecorder()
	fresh.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("re-issued session after restart = %d, want 200", rr.Code)
	}
}

func TestBucketQuotaAPIRemoved(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), "")
	h := s.Handler()

	do := func(method, path, body string) int {
		rr := httptest.NewRecorder()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rr, req)
		return rr.Code
	}

	// Bucket quotas come from the ECS inventory poll; manual set/delete is
	// gone. PUT/DELETE hit no route (405 via the dashboard catch-all);
	// POST lands on the quota form, which rejects bucket quotas with an
	// explanatory redirect.
	if c := do(http.MethodPut, "/api/quotas/prod-ns/good-bkt", `{"quota_bytes":107374182400}`); c != http.StatusMethodNotAllowed {
		t.Errorf("PUT removed route = %d, want 405", c)
	}
	if c := do(http.MethodDelete, "/api/quotas/prod-ns/good-bkt", ""); c != http.StatusMethodNotAllowed {
		t.Errorf("DELETE removed route = %d, want 405", c)
	}
	if c := do(http.MethodPost, "/api/quotas", `{"namespace":"prod-ns"}`); c != http.StatusMethodNotAllowed {
		t.Errorf("POST removed route = %d, want 405 (quota form gone)", c)
	}
}

func TestNamespaceQuotaAPIAndFormsRemoved(t *testing.T) {
	mem := store.NewMem()
	s := newTestServer(t, goodSnapshot(), mem, "")
	h := s.Handler()

	do := func(method, path, body string) int {
		rr := httptest.NewRecorder()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rr, req)
		return rr.Code
	}

	// Namespace quota is ECS-native now: the manual API and both HTML form
	// paths (namespace + bucket) are gone.
	for _, tc := range [][3]string{
		{http.MethodPut, "/api/namespace-quotas/prod-ns", `{"quota_bytes":107374182400}`},
		{http.MethodDelete, "/api/namespace-quotas/prod-ns", ""},
		{http.MethodPost, "/", "scope=namespace&quota=2&unit=GiB"},
		{http.MethodPost, "/", "bucket=sample-bkt&quota=2&unit=GiB"},
	} {
		if c := do(tc[0], tc[1], tc[2]); c == http.StatusOK || c == http.StatusSeeOther {
			t.Errorf("%s %s = %d, want removed (404/405)", tc[0], tc[1], c)
		}
	}
	_ = do // silence unused-parameter lint on the helper when methods vary
}

func TestDashboardUnlimitedQuotaOff(t *testing.T) {
	// No ECS block threshold (quota off in the ECS UI) renders as Unlimited
	// with no manual Set form anywhere on the page.
	snap := goodSnapshot()
	snap.Buckets[0].QuotaBytes = nil
	snap.Buckets[0].UsedPercent = nil
	snap.Buckets[0].BlockSize = nil
	snap.Buckets[0].NotificationSize = nil
	s := newTestServer(t, snap, store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rr.Body.String()
	if !strings.Contains(body, "Unlimited") {
		t.Error("quota-off bucket must show Unlimited")
	}
	if strings.Contains(body, `name="bucket"`) {
		t.Error("bucket quota Set form must be gone (quotas come from ECS)")
	}
	// Namespace and bucket quotas are both ECS-native: no manual forms remain.
	if strings.Contains(body, "scope=namespace") || strings.Contains(body, `name="bucket"`) {
		t.Error("manual quota forms must be gone (quotas come from ECS)")
	}
	if strings.Contains(body, "Set namespace quota") {
		t.Error("namespace quota Set form must be gone")
	}

	// Wallboard agrees: unlimited label, no block/notify numbers.
	rr2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, "/wallboard", nil))
	wb := rr2.Body.String()
	if !strings.Contains(wb, "unlimited quota") || !strings.Contains(wb, "Unlimited") {
		t.Error("wallboard must label quota-off buckets unlimited")
	}
}

func TestDashboardNamespaceThresholds(t *testing.T) {
	nsBSize, nsNotify := int64(10737418240), int64(8589934592)
	snap := goodSnapshot()
	snap.NamespaceBlockSize = &nsBSize
	snap.NamespaceNotificationSize = &nsNotify
	s := newTestServer(t, snap, store.NewMem(), "")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rr.Body.String()
	// 10 GiB block / 8 GiB notify chips appear only because ECS set them.
	for _, want := range []string{"10.00 GiB", "8.00 GiB"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing namespace threshold %q", want)
		}
	}
}

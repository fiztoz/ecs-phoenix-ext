package http

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

// The launch package tests the signed cookie and the redemption protocol. This
// test exercises authority in the real ECS router, including its root aliases.
type dashboardLaunchStub struct{}

func (dashboardLaunchStub) Exchange(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusSeeOther)
}
func (dashboardLaunchStub) HasSession(r *http.Request) bool {
	c, err := r.Cookie("ecs_dashboard_session")
	return err == nil && c.Value == "fixture"
}

func TestLaunchSessionGrantsOnlyRegisteredDashboardViews(t *testing.T) {
	s, err := New(Deps{Namespace: "prod-ns", BasePath: "/storage", Launch: dashboardLaunchStub{}, UIToken: "legacy-fixture", Snapshots: &fakeSnap{snap: goodSnapshot(), th: time.Hour}, Store: store.NewMem(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/storage/", 200}, {"GET", "/storage/wallboard", 200}, {"GET", "/storage/icon.svg", 200},
		{"GET", "/storage/api/buckets", 401}, {"GET", "/storage/api/v1/whoami", 401}, {"POST", "/storage/mcp", 401},
		{"GET", "/api/buckets", 401}, {"GET", "/api/v1/whoami", 401}, {"POST", "/mcp", 401},
		{"GET", "/wallboard", 404}, {"GET", "/storage/unknown", 404}, {"POST", "/storage/wallboard", 405},
		{"POST", "/session", 404}, {"GET", "/storage/session", 405}, {"GET", "/storage/health/live", 200},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(&http.Cookie{Name: "ecs_dashboard_session", Value: "fixture"})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != tc.status {
			t.Errorf("%s %s = %d; want %d", tc.method, tc.path, rr.Code, tc.status)
		}
	}
	for _, uri := range []string{"/storage?ui_token=legacy-fixture", "/storage/?ticket=secret-fixture"} {
		req := httptest.NewRequest("GET", uri, nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != 400 || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("Location") != "" || strings.Contains(rr.Body.String(), "fixture") {
			t.Errorf("unsafe credential-bearing redirect or response for %s", uri)
		}
	}
	req := httptest.NewRequest("GET", "/storage/", nil)
	req.Header.Set("Authorization", "Bearer legacy-fixture")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 401 {
		t.Fatalf("ticket-only dashboard accepted static bearer: %d", rr.Code)
	}
	req = httptest.NewRequest("GET", "/storage/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer legacy-fixture")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("existing independent API bearer refused: %d", rr.Code)
	}
}

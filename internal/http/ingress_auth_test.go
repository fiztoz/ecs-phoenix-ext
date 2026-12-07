package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

// Exercise the public handler: ServeMux may redirect before a route-local
// check runs. No credential-bearing redirect or session may leave the server.
func TestLegacyIngressRejectsAuthParametersBeforeRouting(t *testing.T) {
	s := newTestServer(t, goodSnapshot(), store.NewMem(), t.Name())
	base := "/storage"
	s.deps.BasePath = base
	h := s.Handler()
	legacyParam := "ui_token"
	query := url.Values{legacyParam: {""}}.Encode()
	ticketQuery := url.Values{"ticket": {""}}.Encode()
	for _, target := range []string{
		base + "/?" + query,
		base + "?" + query,
		base + "//wallboard?" + query,
		base + "/wallboard?%75i_token&" + query,
		base + "/?view=%ZZ",
		base + "/session?" + ticketQuery,
		"/wallboard?" + query,
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != http.StatusBadRequest || res.Header().Get("Location") != "" ||
			res.Header().Get("Set-Cookie") != "" || res.Header().Get("Cache-Control") != "no-store" ||
			res.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: expected a non-cacheable 400 without redirect or cookie (status %d)", target, res.Code)
		}
	}
}

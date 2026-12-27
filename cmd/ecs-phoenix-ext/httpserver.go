package main

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/config"
	srvhttp "github.com/fiztoz/ecs-phoenix-ext/internal/http"
	"github.com/fiztoz/ecs-phoenix-ext/internal/identity"
	"github.com/fiztoz/ecs-phoenix-ext/internal/poller"
	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

// version is stamped at build time: -ldflags "-X main.version=0.4.0".
var version = "dev"

const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 30 * time.Second
	httpWriteTimeout      = 30 * time.Second
	httpIdleTimeout       = 60 * time.Second
)

// newHTTPServer wires the dashboard/API server deps from environment config.
func newHTTPServer(cfg *config.Config, p *poller.Poller, st store.Store, log *slog.Logger) (*srvhttp.Server, error) {
	deps := srvhttp.Deps{
		Namespace: cfg.ECSNamespace,
		BasePath:  cfg.BasePath,
		Snapshots: p,
		Store:     st,
		Log:       log,
	}
	if cfg.LaunchReceiver != nil {
		deps.Launch = cfg.LaunchReceiver
	}
	deps.UIToken = cfg.UIToken
	deps.AllowAnonymousRead = cfg.AllowAnonymousRead
	deps.Version = version
	deps.ExtensionID = cfg.PhoenixExtensionID
	if cfg.PhoenixIdentitySecret != "" {
		v, err := identity.NewVerifier(cfg.PhoenixIdentitySecret, cfg.PhoenixExtensionID)
		if err != nil {
			return nil, err
		}
		deps.Identity = v
	}
	return srvhttp.New(deps)
}

// newNetHTTPServer bounds every phase in which a client can retain a
// connection. All handlers, including the stateless JSON-only /mcp endpoint,
// return a single response; none keep a streaming connection open.
func newNetHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}
}

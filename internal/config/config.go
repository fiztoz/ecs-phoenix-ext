// Package config loads ecs-phoenix-ext configuration from the environment.
package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"

	"github.com/fiztoz/ecs-phoenix-ext/internal/launchticket"
)

// Config is the full environment surface of ecs-phoenix-ext.
type Config struct {
	ECSMgmtURL   string `env:"ECS_MGMT_URL,required"`  // https://ecs.example.com:4443 — no trailing slash
	ECSNamespace string `env:"ECS_NAMESPACE,required"` // one namespace in v1
	ECSUsername  string `env:"ECS_USERNAME,required"`  // ECS management user (example: ecs-usage)
	ECSCred      string `env:"ECS_PASSWORD,required"`  // from Secret; never logged
	SizeUnit     string `env:"ECS_SIZEUNIT" envDefault:"KB"`

	PollInterval time.Duration `env:"ECS_POLL_INTERVAL" envDefault:"15m"`
	// ActivityWindow is the rolling lookback behind the derived "busy in N of
	// the last M hours" counters; ActivityRetention bounds the hourly history
	// table. Activity is derived from billing deltas: ECS reports no request
	// counters, so read traffic is never visible in it.
	ActivityWindow    time.Duration `env:"ECS_ACTIVITY_WINDOW" envDefault:"24h"`
	ActivityRetention time.Duration `env:"ECS_ACTIVITY_RETENTION" envDefault:"336h"`
	TLSCAFile         string        `env:"ECS_TLS_CA_FILE"`
	TLSCA             string        `env:"ECS_TLS_CA"`
	TLSInsecure       bool          `env:"ECS_TLS_INSECURE" envDefault:"false"`
	HTTPTimeout       time.Duration `env:"ECS_HTTP_TIMEOUT" envDefault:"60s"`

	ListenAddr     string `env:"LISTEN_ADDR" envDefault:":80"`
	DatabaseDSN    string `env:"DATABASE_DSN,required"` // MariaDB DSN or file:/data/ecs-phoenix-ext.db
	DatabaseEngine string `env:"DATABASE_ENGINE"`       // mariadb | sqlite; inferred when empty
	BasePath       string `env:"BASE_PATH" envDefault:"/storage"`
	PublicURL      string `env:"PUBLIC_URL"`
	UIToken        string `env:"UI_TOKEN"`
	// LaunchReceiver is present only for a fully configured ticket-v1 registration.
	LaunchReceiver *launchticket.Receiver `env:"-"`
	// PhoenixIdentitySecret verifies the X-Phoenix-Identity JWT the Phoenix
	// extension gateway signs per proxied request (HS256, >= 32 bytes). Empty
	// refuses the header; protected routes then fall back to UI_TOKEN.
	PhoenixIdentitySecret string `env:"PHOENIX_IDENTITY_SECRET"`
	// AllowAnonymousRead is a development-only escape hatch. Production
	// deployments must configure UI_TOKEN or PHOENIX_IDENTITY_SECRET.
	AllowAnonymousRead bool `env:"ALLOW_ANONYMOUS_READ" envDefault:"false"`
	// PhoenixExtensionID is the aud claim the gateway must sign for: this
	// extension's id in Phoenix's extension catalog.
	PhoenixExtensionID string `env:"PHOENIX_EXTENSION_ID" envDefault:"ecs-phoenix-ext"`
	LogLevel           string `env:"LOG_LEVEL" envDefault:"info"`
}

// Load parses the environment and validates locked constraints.
func Load() (*Config, error) {
	var cfg Config
	if err := env.Parse(&cfg); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	// Login uses HTTP Basic auth. ECS_TLS_INSECURE only skips certificate
	// verification; it must never enable plaintext HTTP.
	var err error
	cfg.ECSMgmtURL, err = validateECSMgmtURL(cfg.ECSMgmtURL)
	if err != nil {
		return nil, err
	}
	cfg.SizeUnit = strings.ToUpper(strings.TrimSpace(cfg.SizeUnit))
	if cfg.SizeUnit == "" {
		cfg.SizeUnit = "KB"
	}
	if cfg.PollInterval < time.Minute {
		return nil, fmt.Errorf("config: ECS_POLL_INTERVAL must be >= 1m, got %s", cfg.PollInterval)
	}
	if cfg.ActivityWindow < time.Hour {
		return nil, fmt.Errorf("config: ECS_ACTIVITY_WINDOW must be >= 1h, got %s", cfg.ActivityWindow)
	}
	if cfg.ActivityRetention < cfg.ActivityWindow {
		return nil, fmt.Errorf("config: ECS_ACTIVITY_RETENTION (%s) must be >= ECS_ACTIVITY_WINDOW (%s), or history is pruned before the window ends",
			cfg.ActivityRetention, cfg.ActivityWindow)
	}
	if cfg.ActivityRetention > 90*24*time.Hour {
		return nil, fmt.Errorf("config: ECS_ACTIVITY_RETENTION must be <= 2160h (90 days), got %s", cfg.ActivityRetention)
	}

	// The ticket registration must bind the exact canonical operator-supplied
	// path. Legacy mode keeps its existing path normalization below.
	cfg.LaunchReceiver, err = launchticket.FromEnv(cfg.BasePath, "ecs_dashboard_session")
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cfg.LaunchReceiver != nil && cfg.AllowAnonymousRead {
		return nil, fmt.Errorf("config: ticket-v1 requires ALLOW_ANONYMOUS_READ=false")
	}
	cfg.BasePath = strings.TrimSpace(cfg.BasePath)
	if cfg.BasePath == "" {
		cfg.BasePath = "/"
	}
	if !strings.HasPrefix(cfg.BasePath, "/") {
		cfg.BasePath = "/" + cfg.BasePath
	}
	cfg.BasePath = strings.TrimRight(cfg.BasePath, "/")
	if cfg.BasePath == "" {
		cfg.BasePath = "/"
	}

	if cfg.PhoenixIdentitySecret != "" && len(cfg.PhoenixIdentitySecret) < 32 {
		return nil, fmt.Errorf("config: PHOENIX_IDENTITY_SECRET must be at least 32 bytes")
	}
	if cfg.LaunchReceiver == nil && cfg.UIToken == "" && cfg.PhoenixIdentitySecret == "" && !cfg.AllowAnonymousRead {
		return nil, fmt.Errorf("config: set UI_TOKEN or PHOENIX_IDENTITY_SECRET; ALLOW_ANONYMOUS_READ=true is for local development only")
	}
	cfg.PhoenixExtensionID = strings.TrimSpace(cfg.PhoenixExtensionID)
	if cfg.PhoenixExtensionID == "" {
		return nil, fmt.Errorf("config: PHOENIX_EXTENSION_ID must not be empty")
	}

	switch cfg.DatabaseEngine {
	case "":
		if strings.HasPrefix(cfg.DatabaseDSN, "file:") {
			cfg.DatabaseEngine = "sqlite"
		} else {
			cfg.DatabaseEngine = "mariadb"
		}
	case "mariadb", "sqlite":
	default:
		return nil, fmt.Errorf("config: DATABASE_ENGINE must be mariadb or sqlite, got %q", cfg.DatabaseEngine)
	}

	return &cfg, nil
}

func validateECSMgmtURL(raw string) (string, error) {
	normalized := strings.TrimRight(strings.TrimSpace(raw), "/")
	if normalized == "" {
		return "", fmt.Errorf("config: ECS_MGMT_URL must not be empty")
	}
	if strings.ContainsAny(normalized, "?#") {
		return "", fmt.Errorf("config: ECS_MGMT_URL must not contain a query or fragment")
	}

	u, err := url.Parse(normalized)
	if err != nil {
		// A parse error can contain the original URL, including userinfo.
		return "", fmt.Errorf("config: ECS_MGMT_URL must be a valid URL")
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("config: ECS_MGMT_URL must be an absolute HTTPS URL")
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("config: ECS_MGMT_URL must include a host")
	}
	if u.User != nil {
		return "", fmt.Errorf("config: ECS_MGMT_URL must not contain userinfo")
	}

	// Parse lowercases the scheme; return the validated URL, not the raw input.
	return u.String(), nil
}

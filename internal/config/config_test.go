package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setRequiredEnv sets the env vars Load requires, with dummy non-secret values.
func setRequiredEnv(t *testing.T, mgmtURL string) {
	t.Helper()
	t.Setenv("ECS_MGMT_URL", mgmtURL)
	t.Setenv("ECS_NAMESPACE", "prod-ns")
	t.Setenv("ECS_USERNAME", "ecs-usage")
	t.Setenv("ECS_PASSWORD", "dummy-password")
	t.Setenv("DATABASE_DSN", "file:/tmp/x.db")
	t.Setenv("UI_TOKEN", "test-ui-token")
}

func TestLoadECSMgmtURL(t *testing.T) {
	cases := []struct {
		name        string
		url         string
		wantErr     bool
		errContains string
		wantURL     string
	}{
		{
			name:    "https with port",
			url:     "https://ecs.example.com:4443",
			wantURL: "https://ecs.example.com:4443",
		},
		{
			name:    "https trailing slash trimmed",
			url:     "https://ecs.example.com:4443/",
			wantURL: "https://ecs.example.com:4443",
		},
		{
			name:        "http rejected",
			url:         "http://ecs.example.com:4443",
			wantErr:     true,
			errContains: "HTTPS",
		},
		{
			name:        "ftp rejected",
			url:         "ftp://ecs.example.com:4443",
			wantErr:     true,
			errContains: "HTTPS",
		},
		{
			name:        "empty rejected",
			url:         "",
			wantErr:     true,
			errContains: "ECS_MGMT_URL",
		},
		{
			name:        "hostless https rejected",
			url:         "https://",
			wantErr:     true,
			errContains: "host",
		},
		{
			name:        "query rejected by Load",
			url:         "https://ecs.example.com/?view=test",
			wantErr:     true,
			errContains: "query",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setRequiredEnv(t, c.url)
			cfg, err := Load()
			if c.wantErr {
				if err == nil {
					t.Fatalf("Load() with ECS_MGMT_URL %q: expected error, got nil", c.url)
				}
				if !strings.Contains(err.Error(), c.errContains) {
					t.Fatalf("Load() error = %q, want it to contain %q", err.Error(), c.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() with ECS_MGMT_URL %q: unexpected error: %v", c.url, err)
			}
			if cfg.ECSMgmtURL != c.wantURL {
				t.Errorf("Load() ECSMgmtURL = %q, want %q", cfg.ECSMgmtURL, c.wantURL)
			}
		})
	}
}

func TestValidateECSMgmtURLAcceptsHTTPS(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "hostname and port", raw: "https://ecs.example.com:4443", want: "https://ecs.example.com:4443"},
		{name: "surrounding space", raw: " https://ecs.example.com:4443/ ", want: "https://ecs.example.com:4443"},
		{name: "IPv6 and base path", raw: "HTTPS://[2001:db8::1]:4443/ecs", want: "https://[2001:db8::1]:4443/ecs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateECSMgmtURL(tt.raw)
			if err != nil {
				t.Fatalf("validateECSMgmtURL(%q): %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("validateECSMgmtURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestValidateECSMgmtURLRejectsUnsafeForms(t *testing.T) {
	tests := map[string]string{
		"empty":          " ",
		"plaintext HTTP": "http://ecs.example.com:4443",
		"relative URL":   "//ecs.example.com:4443",
		"missing host":   "https:///management",
		"empty hostname": "https://:4443",
		"userinfo":       "https://operator:secret@ecs.example.com:4443",
		"query":          "https://ecs.example.com:4443?mode=admin",
		"empty query":    "https://ecs.example.com:4443?",
		"fragment":       "https://ecs.example.com:4443#login",
		"empty fragment": "https://ecs.example.com:4443#",
		"malformed URL":  "https://ecs.example.com/%zz",
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			if got, err := validateECSMgmtURL(raw); err == nil {
				t.Fatalf("validateECSMgmtURL(%q) = %q, want error", raw, got)
			} else if s := strings.TrimSpace(raw); s != "" && strings.Contains(err.Error(), s) {
				t.Error("validation error echoed the configured URL")
			}
		})
	}
}

func setValidEnvironment(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"ECS_MGMT_URL":            "https://ecs.example.com:4443",
		"ECS_NAMESPACE":           "prod-ns",
		"ECS_USERNAME":            "ecs-usage",
		"ECS_PASSWORD":            "credential",
		"ECS_SIZEUNIT":            "KB",
		"ECS_POLL_INTERVAL":       "15m",
		"ECS_ACTIVITY_WINDOW":     "24h",
		"ECS_ACTIVITY_RETENTION":  "336h",
		"ECS_TLS_INSECURE":        "false",
		"ECS_HTTP_TIMEOUT":        "60s",
		"DATABASE_DSN":            "file:test.db",
		"DATABASE_ENGINE":         "sqlite",
		"BASE_PATH":               "/",
		"PHOENIX_EXTENSION_ID":    "ecs-phoenix-ext",
		"UI_TOKEN":                "",
		"PHOENIX_IDENTITY_SECRET": "",
		"ALLOW_ANONYMOUS_READ":    "false",
	} {
		t.Setenv(key, value)
	}
}

func TestLoadRequiresAuthenticationByDefault(t *testing.T) {
	setValidEnvironment(t)
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "set UI_TOKEN or PHOENIX_IDENTITY_SECRET") {
		t.Fatalf("Load error = %v, want missing authenticator error", err)
	}
}

func TestLoadAcceptsConfiguredAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value string
	}{
		{"ui token", "UI_TOKEN", "test-ui-token"},
		{"phoenix identity", "PHOENIX_IDENTITY_SECRET", "0123456789abcdef0123456789abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setValidEnvironment(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestLoadAllowsExplicitDevelopmentAnonymousRead(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("ALLOW_ANONYMOUS_READ", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.AllowAnonymousRead {
		t.Fatal("ALLOW_ANONYMOUS_READ was not preserved")
	}
}

func TestLoadTicketOnlyReceiver(t *testing.T) {
	setRequiredEnv(t, "https://ecs.test:4443")
	t.Setenv("UI_TOKEN", "")
	t.Setenv("PHOENIX_LAUNCH_MODE", "ticket-v1")
	t.Setenv("PHOENIX_LAUNCH_ORIGIN", "https://dashboard.test")
	t.Setenv("PHOENIX_LAUNCH_EXTENSION_ID", "ecs-phoenix-ext")
	t.Setenv("PHOENIX_LAUNCH_REDEEM_URL", "https://phoenix.internal/api/internal/extension-launch/v1/redeem")
	t.Setenv("BASE_PATH", "/storage")
	for i, name := range []string{"PHOENIX_LAUNCH_SECRET_FILE", "PHOENIX_LAUNCH_SESSION_KEY_FILE"} {
		path := filepath.Join(t.TempDir(), "fixture")
		key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 32))
		if err := os.WriteFile(path, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
	cfg, err := Load()
	if err != nil || cfg.LaunchReceiver == nil {
		t.Fatalf("ticket-only config: %v", err)
	}
	t.Setenv("ALLOW_ANONYMOUS_READ", "true")
	if _, err := Load(); err == nil {
		t.Fatal("anonymous fallback enabled in ticket profile")
	}
}

package config

import (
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
			errContains: "https",
		},
		{
			name:        "ftp rejected",
			url:         "ftp://ecs.example.com:4443",
			wantErr:     true,
			errContains: "https",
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
			errContains: "https",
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

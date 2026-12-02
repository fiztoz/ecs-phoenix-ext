package config

import "testing"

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
			}
		})
	}
}

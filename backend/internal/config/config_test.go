package config

import "testing"

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{name: "defaults", want: "127.0.0.1:8080"},
		{name: "custom", env: map[string]string{"HTTP_HOST": "0.0.0.0", "HTTP_PORT": "9090"}, want: "0.0.0.0:9090"},
		{name: "ipv6", env: map[string]string{"HTTP_HOST": "::1"}, want: "[::1]:8080"},
		{name: "invalid port", env: map[string]string{"HTTP_PORT": "abc"}, wantErr: true},
		{name: "empty port", env: map[string]string{"HTTP_PORT": ""}, wantErr: true},
		{name: "zero", env: map[string]string{"HTTP_PORT": "0"}, wantErr: true},
		{name: "negative", env: map[string]string{"HTTP_PORT": "-1"}, wantErr: true},
		{name: "overflow", env: map[string]string{"HTTP_PORT": "65536"}, wantErr: true},
		{name: "empty host", env: map[string]string{"HTTP_HOST": ""}, wantErr: true},
		{name: "invalid host", env: map[string]string{"HTTP_HOST": "not-an-ip"}, wantErr: true},
		{name: "trusted proxies", env: map[string]string{"TRUSTED_PROXIES": "127.0.0.1, 10.1.0.0/16"}, want: "127.0.0.1:8080"},
		{name: "invalid proxy", env: map[string]string{"TRUSTED_PROXIES": "10.0.0.1,not-an-ip"}, wantErr: true},
	}
	baseProdSecrets := map[string]string{
		"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
		"REALTIME_INTERNAL_SECRET": "internal-secret-16",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := load(func(key string) (string, bool) {
				if v, ok := tt.env[key]; ok {
					return v, true
				}
				v, ok := baseProdSecrets[key]
				return v, ok
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("load error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && cfg.Address() != tt.want {
				t.Fatalf("address = %q, want %q", cfg.Address(), tt.want)
			}
		})
	}
}

func TestLoadExtendedDefaultsAndCompanionValidation(t *testing.T) {
	if _, err := load(func(string) (string, bool) { return "", false }); err == nil {
		t.Fatal("expected load with empty env (non-sandbox) to fail without realtime secrets")
	}
	cfg, err := load(func(k string) (string, bool) {
		v, ok := map[string]string{
			"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
			"REALTIME_INTERNAL_SECRET": "internal-secret-16",
		}[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("unexpected default load error with realtime secrets: %v", err)
	}
	if cfg.RuleCoreAddr != "rulecore:50051" || cfg.SandboxPlatformSecret != "local-sandbox-not-a-platform-key" || cfg.IsSandbox() {
		t.Fatalf("unexpected extended defaults: %+v", cfg)
	}

	sandboxCfg, err := load(func(k string) (string, bool) {
		v, ok := map[string]string{
			"APP_ENV":            "sandbox",
			"COMPANION_CHAT_URL": "http://127.0.0.1:11434/v1/chat/completions",
			"COMPANION_MODEL":    "qwen",
		}[k]
		return v, ok
	})
	if err != nil || !sandboxCfg.IsSandbox() {
		t.Fatalf("sandbox http companion rejected: cfg=%+v err=%v", sandboxCfg, err)
	}

	for _, tc := range []struct {
		name string
		env  map[string]string
		ok   bool
	}{
		{
			name: "prod https companion with model",
			env: map[string]string{
				"APP_ENV":                  "production",
				"COMPANION_CHAT_URL":       "https://api.example.com/v1/chat/completions",
				"COMPANION_MODEL":          "gpt-4o-mini",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "prod http companion rejected",
			env: map[string]string{
				"APP_ENV":            "production",
				"COMPANION_CHAT_URL": "http://api.example.com/v1/chat/completions",
				"COMPANION_MODEL":    "gpt-4o-mini",
			},
			ok: false,
		},
		{
			name: "companion url missing model rejected",
			env: map[string]string{
				"APP_ENV":            "sandbox",
				"COMPANION_CHAT_URL": "https://api.example.com/v1/chat/completions",
			},
			ok: false,
		},
		{
			name: "companion url with userinfo rejected",
			env: map[string]string{
				"APP_ENV":            "sandbox",
				"COMPANION_CHAT_URL": "https://user:pass@api.example.com/v1/chat/completions",
				"COMPANION_MODEL":    "gpt-4o-mini",
			},
			ok: false,
		},
		{
			name: "ops agent https with model",
			env: map[string]string{
				"APP_ENV":                  "production",
				"OPS_AGENT_URL":            "https://api.example.com/v1/chat/completions",
				"OPS_AGENT_MODEL":          "gpt-4o",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "ops agent missing model rejected",
			env: map[string]string{
				"APP_ENV":       "sandbox",
				"OPS_AGENT_URL": "http://127.0.0.1:11434/v1/chat/completions",
			},
			ok: false,
		},
		{
			name: "ops agent prod http rejected",
			env: map[string]string{
				"APP_ENV":         "production",
				"OPS_AGENT_URL":   "http://127.0.0.1:11434/v1/chat/completions",
				"OPS_AGENT_MODEL": "qwen",
			},
			ok: false,
		},
		{
			name: "ops agent secret hex 32 bytes",
			env: map[string]string{
				"OPS_AGENT_SECRET_KEY":     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "ops agent secret base64 32 bytes",
			env: map[string]string{
				"OPS_AGENT_SECRET_KEY":     "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "ops agent secret invalid length rejected",
			env: map[string]string{
				"OPS_AGENT_SECRET_KEY": "too-short",
			},
			ok: false,
		},
		{
			name: "metrics bearer token valid",
			env: map[string]string{
				"METRICS_BEARER_TOKEN":     "prom-scrape-secret-1234",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "sandbox without realtime secrets accepted",
			env: map[string]string{
				"APP_ENV": "sandbox",
			},
			ok: true,
		},
		{
			name: "realtime allocation remote accepted",
			env: map[string]string{
				"APP_ENV":                "sandbox",
				"REALTIME_ALLOCATION":    "remote",
				"REALTIME_INTERNAL_URL":  "http://roomserver:8090",
				"REALTIME_PUBLIC_WS_URL": "ws://127.0.0.1:18090/v1/realtime/ws",
			},
			ok: true,
		},
		{
			name: "realtime allocation invalid rejected",
			env: map[string]string{
				"APP_ENV":             "sandbox",
				"REALTIME_ALLOCATION": "bogus",
			},
			ok: false,
		},
		{
			name: "metrics bearer token too short rejected",
			env: map[string]string{
				"METRICS_BEARER_TOKEN": "short",
			},
			ok: false,
		},
		{
			name: "production requires realtime secrets",
			env: map[string]string{
				"APP_ENV": "production",
			},
			ok: false,
		},
		{
			name: "production short realtime ticket secret rejected",
			env: map[string]string{
				"APP_ENV":                  "production",
				"REALTIME_TICKET_SECRET":   "too-short",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: false,
		},
		{
			name: "production short realtime internal secret rejected",
			env: map[string]string{
				"APP_ENV":                  "production",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "short",
			},
			ok: false,
		},
		{
			name: "production valid realtime secrets accepted",
			env: map[string]string{
				"APP_ENV":                  "production",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
			},
			ok: true,
		},
		{
			name: "steam app id map valid",
			env: map[string]string{
				"APP_ENV":                "production",
				"REALTIME_TICKET_SECRET": "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
				"STEAM_WEB_API_KEY":      "steam-key",
				"STEAM_APP_ID_MAP":       "sky-island=480,card-game=12345",
				"STEAM_VERIFY_OWNERSHIP": "true",
			},
			ok: true,
		},
		{
			name: "steam app id map invalid rejected",
			env: map[string]string{
				"APP_ENV":          "sandbox",
				"STEAM_APP_ID_MAP": "sky-island=notanumber",
			},
			ok: false,
		},
		{
			name: "steam prod http base url rejected",
			env: map[string]string{
				"APP_ENV":                  "production",
				"REALTIME_TICKET_SECRET":   "0123456789abcdef0123456789abcdef",
				"REALTIME_INTERNAL_SECRET": "internal-secret-16",
				"STEAM_API_BASE_URL":       "http://api.steampowered.com",
			},
			ok: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
			if (err == nil) != tc.ok {
				t.Fatalf("got err=%v, want ok=%v", err, tc.ok)
			}
		})
	}
}

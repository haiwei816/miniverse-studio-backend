package platformauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSteamVerifySuccessAndOwnership(t *testing.T) {
	owns := true
	vacBanned := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ISteamUserAuth/AuthenticateUserTicket/v1/":
			if r.URL.Query().Get("key") != "secret-key" || r.URL.Query().Get("appid") != "480" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("ticket") == "bad-ticket" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"response": map[string]any{"error": map[string]any{"errorcode": 101, "errordesc": "Invalid ticket"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"params": map[string]any{
						"result":          "OK",
						"steamid":         "76561198000000001",
						"ownersteamid":    "76561198000000001",
						"vacbanned":       vacBanned,
						"publisherbanned": false,
					},
				},
			})
		case "/ISteamUser/CheckAppOwnership/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"appownership": map[string]any{"ownsapp": owns},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Unix(1700000000, 0)
	s := Steam{
		WebAPIKey:       "secret-key",
		AppIDs:          map[string]string{"sky-island": "480"},
		VerifyOwnership: true,
		BaseURL:         srv.URL,
		Client:          srv.Client(),
		Now:             func() time.Time { return now },
	}

	id, err := s.Verify(context.Background(), "sky-island", "hex-ticket-001")
	if err != nil {
		t.Fatalf("expected valid verify, got %v", err)
	}
	if id.Channel != "steam" || id.App != "sky-island" || id.Subject != "76561198000000001" || len(id.Nonce) != 64 {
		t.Fatalf("unexpected identity: %+v", id)
	}
	if id.Expires != now.Add(5*time.Minute).Unix() {
		t.Fatalf("unexpected expires: %d", id.Expires)
	}

	// Ownership rejected
	owns = false
	if _, err := s.Verify(context.Background(), "sky-island", "hex-ticket-001"); !errors.Is(err, ErrOwnershipRequired) {
		t.Fatalf("expected ErrOwnershipRequired, got %v", err)
	}
	owns = true

	// VAC banned rejected
	vacBanned = true
	if _, err := s.Verify(context.Background(), "sky-island", "hex-ticket-001"); err == nil {
		t.Fatal("expected VAC banned user to be rejected")
	}
	vacBanned = false

	// Invalid ticket rejected
	if _, err := s.Verify(context.Background(), "sky-island", "bad-ticket"); err == nil {
		t.Fatal("expected invalid ticket error")
	}

	// Missing game mapping or missing API key returns ErrProviderNotConfigured
	if _, err := s.Verify(context.Background(), "unmapped-game", "hex-ticket-001"); !errors.Is(err, ErrProviderNotConfigured) {
		t.Fatalf("expected ErrProviderNotConfigured for unmapped game, got %v", err)
	}
	s.WebAPIKey = ""
	if _, err := s.Verify(context.Background(), "sky-island", "hex-ticket-001"); !errors.Is(err, ErrProviderNotConfigured) {
		t.Fatalf("expected ErrProviderNotConfigured for missing key, got %v", err)
	}
}

func TestSteamVerifyRedactsAPIKeyAndMapsUpstreamUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	s := Steam{
		WebAPIKey: "super-secret-steam-key-999",
		AppIDs:    map[string]string{"sky-island": "480"},
		BaseURL:   srv.URL,
		Client:    srv.Client(),
	}
	_, err := s.Verify(context.Background(), "sky-island", "ticket-1")
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("expected ErrProviderUnavailable on 503, got %v", err)
	}
	if strings.Contains(err.Error(), "super-secret-steam-key-999") {
		t.Fatalf("error leaked API key: %v", err)
	}

	// Closed server triggers transport *url.Error; verify key is redacted.
	srv.Close()
	_, err = s.Verify(context.Background(), "sky-island", "ticket-1")
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("expected ErrProviderUnavailable on transport failure, got %v", err)
	}
	if strings.Contains(err.Error(), "super-secret-steam-key-999") {
		t.Fatalf("transport error leaked API key: %v", err)
	}
}

package platformauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrProviderNotConfigured indicates production platform auth lacks required credentials/config.
	ErrProviderNotConfigured = errors.New("real_provider_not_configured")
	// ErrOwnershipRequired indicates the Steam account does not own the configured Steam AppID.
	ErrOwnershipRequired = errors.New("steam_ownership_required")
	// ErrProviderUnavailable indicates an upstream network, rate-limit, or 5xx failure from Steam Web API.
	ErrProviderUnavailable = errors.New("steam_provider_unavailable")
)

// Steam verifies Steamworks AuthSessionTicket proofs via the Steam Web API.
type Steam struct {
	WebAPIKey       string
	AppIDs          map[string]string
	VerifyOwnership bool
	BaseURL         string
	Client          *http.Client
	Now             func() time.Time
}

func (s Steam) Verify(ctx context.Context, game, ticket string) (Identity, error) {
	if strings.TrimSpace(s.WebAPIKey) == "" {
		return Identity{}, ErrProviderNotConfigured
	}
	appID := strings.TrimSpace(s.AppIDs[strings.TrimSpace(game)])
	if appID == "" {
		return Identity{}, ErrProviderNotConfigured
	}
	cleanTicket := strings.TrimSpace(ticket)
	if cleanTicket == "" || len(cleanTicket) > 2048 {
		return Identity{}, errors.New("invalid_steam_ticket")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.steampowered.com"
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}

	authQ := url.Values{}
	authQ.Set("key", s.WebAPIKey)
	authQ.Set("appid", appID)
	authQ.Set("ticket", cleanTicket)
	authURL := baseURL + "/ISteamUserAuth/AuthenticateUserTicket/v1/?" + authQ.Encode()

	var authResp struct {
		Response struct {
			Params struct {
				Result          string `json:"result"`
				SteamID         string `json:"steamid"`
				OwnerSteamID    string `json:"ownersteamid"`
				VACBanned       bool   `json:"vacbanned"`
				PublisherBanned bool   `json:"publisherbanned"`
			} `json:"params"`
			Error *struct {
				ErrorCode int    `json:"errorcode"`
				ErrorDesc string `json:"errordesc"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := doSteamGet(ctx, client, authURL, &authResp); err != nil {
		return Identity{}, err
	}
	if authResp.Response.Error != nil {
		return Identity{}, fmt.Errorf("steam_auth_error_%d", authResp.Response.Error.ErrorCode)
	}
	p := authResp.Response.Params
	if p.Result != "OK" || strings.TrimSpace(p.SteamID) == "" || len(p.SteamID) > 128 {
		return Identity{}, errors.New("steam_ticket_rejected")
	}
	if p.VACBanned || p.PublisherBanned {
		return Identity{}, errors.New("steam_account_banned")
	}

	if s.VerifyOwnership {
		ownQ := url.Values{}
		ownQ.Set("key", s.WebAPIKey)
		ownQ.Set("steamid", p.SteamID)
		ownQ.Set("appid", appID)
		ownURL := baseURL + "/ISteamUser/CheckAppOwnership/v2/?" + ownQ.Encode()

		var ownResp struct {
			AppOwnership struct {
				OwnsApp bool `json:"ownsapp"`
			} `json:"appownership"`
		}
		if err := doSteamGet(ctx, client, ownURL, &ownResp); err != nil {
			return Identity{}, err
		}
		if !ownResp.AppOwnership.OwnsApp {
			return Identity{}, ErrOwnershipRequired
		}
	}

	sum := sha256.Sum256([]byte("steam:" + game + ":" + cleanTicket))
	return Identity{
		Channel: "steam",
		App:     game,
		Subject: p.SteamID,
		Nonce:   hex.EncodeToString(sum[:]),
		Expires: now.Add(5 * time.Minute).Unix(),
	}, nil
}

func doSteamGet(ctx context.Context, client *http.Client, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ErrProviderUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		// Never expose full request URL (contains Steam Web API key) in returned errors.
		var ue *url.Error
		if errors.As(err, &ue) && ue.Timeout() {
			return fmt.Errorf("%w: timeout", ErrProviderUnavailable)
		}
		return fmt.Errorf("%w: transport", ErrProviderUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return fmt.Errorf("%w: http_%d", ErrProviderUnavailable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("steam_http_%d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst)
}

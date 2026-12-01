package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"net/http"
	"strings"
	"time"
)

// SettlementRequest holds the deterministic summary produced when a Room Actor finishes.
type SettlementRequest struct {
	MatchID          string
	GameID           string
	RoomID           string
	InstanceID       string
	BoardID          string
	Season           string
	RewardItem       string
	WinnerReward     int64
	Seed             uint32
	TickCount        int
	WinnerID         string
	StateHash        string
	StateHashUint64  uint64
	SuspiciousInputs int
	ActionLog        []uint32
	Ranked           []RankedPlayer
}

// Settler persists completed real-time matches idempotently to Game Backend.
type Settler interface {
	Settle(ctx context.Context, req SettlementRequest) error
}

// DirectSettler settles directly through an embedded *gamebackend.Service instance.
type DirectSettler struct {
	GameBackend *gamebackend.Service
}

func (d *DirectSettler) Settle(ctx context.Context, req SettlementRequest) error {
	if d == nil || d.GameBackend == nil {
		return nil
	}
	verified := d.verifyReplayBestEffort(ctx, req)
	payload := buildSettlementPayload(req, verified)
	_, err := d.GameBackend.SettleRealtimeMatch(ctx, payload)
	return err
}

func (d *DirectSettler) verifyReplayBestEffort(ctx context.Context, req SettlementRequest) *bool {
	if strings.TrimSpace(d.GameBackend.RuleCoreAddr) == "" || len(req.ActionLog) == 0 {
		return nil
	}
	valid, _, cppHash, err := d.GameBackend.VerifyArenaReplayWithRuleCore(ctx, req.Seed, req.ActionLog)
	if err != nil {
		return nil
	}
	ok := valid && cppHash == req.StateHashUint64
	return &ok
}

// HTTPSettler posts completed match settlements from a standalone roomserver to the API node.
type HTTPSettler struct {
	APIBaseURL     string
	InternalSecret string
	Client         *http.Client
}

func (h *HTTPSettler) Settle(ctx context.Context, req SettlementRequest) error {
	base := strings.TrimRight(strings.TrimSpace(h.APIBaseURL), "/")
	if base == "" {
		return fmt.Errorf("empty_api_base_url")
	}
	payload := buildSettlementPayload(req, nil)
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/internal/realtime/settle", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if h.InternalSecret != "" {
		httpReq.Header.Set("X-Internal-Secret", h.InternalSecret)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("http_settle_status_%d", resp.StatusCode)
	}
	return nil
}

func buildSettlementPayload(req SettlementRequest, verified *bool) gamebackend.RealtimeMatchSettlement {
	results := make([]gamebackend.RealtimePlayerResult, 0, len(req.Ranked))
	for _, r := range req.Ranked {
		results = append(results, gamebackend.RealtimePlayerResult{
			PlayerID: r.PlayerID,
			Score:    r.Score,
			Rank:     r.Rank,
		})
	}
	return gamebackend.RealtimeMatchSettlement{
		MatchID:          req.MatchID,
		GameID:           req.GameID,
		RoomID:           req.RoomID,
		InstanceID:       req.InstanceID,
		BoardID:          req.BoardID,
		Season:           req.Season,
		Seed:             int64(req.Seed),
		TickCount:        req.TickCount,
		WinnerID:         req.WinnerID,
		StateHash:        req.StateHash,
		Suspicious:       req.SuspiciousInputs > 0,
		RuleCoreVerified: verified,
		RewardItem:       req.RewardItem,
		WinnerReward:     req.WinnerReward,
		Results:          results,
	}
}

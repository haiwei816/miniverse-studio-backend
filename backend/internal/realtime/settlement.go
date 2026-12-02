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
	MatchID          string         `json:"match_id"`
	GameID           string         `json:"game_id"`
	RoomID           string         `json:"room_id"`
	InstanceID       string         `json:"instance_id"`
	BoardID          string         `json:"board_id,omitempty"`
	Season           string         `json:"season,omitempty"`
	RewardItem       string         `json:"reward_item,omitempty"`
	WinnerReward     int64          `json:"winner_reward,omitempty"`
	Seed             uint32         `json:"seed"`
	TickCount        int            `json:"tick_count"`
	WinnerID         string         `json:"winner_id"`
	StateHash        string         `json:"state_hash"`
	StateHashUint64  uint64         `json:"state_hash_uint64,omitempty"`
	SuspiciousInputs int            `json:"suspicious_inputs,omitempty"`
	ActionLog        []uint32       `json:"action_log,omitempty"`
	Ranked           []RankedPlayer `json:"ranked,omitempty"`
	Attempts         int            `json:"attempts,omitempty"`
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
	payload := buildSettlementPayload(req)
	_, err := d.GameBackend.SettleRealtimeMatch(ctx, payload)
	return err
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
	payload := buildSettlementPayload(req)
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

func buildSettlementPayload(req SettlementRequest) gamebackend.RealtimeMatchSettlement {
	results := make([]gamebackend.RealtimePlayerResult, 0, len(req.Ranked))
	for _, r := range req.Ranked {
		results = append(results, gamebackend.RealtimePlayerResult{
			PlayerID: r.PlayerID,
			Score:    r.Score,
			Rank:     r.Rank,
		})
	}
	return gamebackend.RealtimeMatchSettlement{
		MatchID:         req.MatchID,
		GameID:          req.GameID,
		RoomID:          req.RoomID,
		InstanceID:      req.InstanceID,
		BoardID:         req.BoardID,
		Season:          req.Season,
		Seed:            int64(req.Seed),
		TickCount:       req.TickCount,
		WinnerID:        req.WinnerID,
		StateHash:       req.StateHash,
		StateHashUint64: req.StateHashUint64,
		ActionLog:       req.ActionLog,
		Suspicious:      req.SuspiciousInputs > 0,
		RewardItem:      req.RewardItem,
		WinnerReward:    req.WinnerReward,
		Results:         results,
	}
}

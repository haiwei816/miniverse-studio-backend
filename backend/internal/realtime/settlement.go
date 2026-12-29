package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"net/http"
	"strings"
	"time"
)

// PermanentSettleError marks a settlement failure caused by invalid/rejected input
// (4xx other than 408/429) that must not be retried indefinitely.
type PermanentSettleError struct {
	Err error
}

func (e *PermanentSettleError) Error() string {
	if e == nil || e.Err == nil {
		return "permanent_settlement_error"
	}
	return e.Err.Error()
}

func (e *PermanentSettleError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsPermanentSettleError reports whether err represents a non-retryable 4xx settlement failure.
func IsPermanentSettleError(err error) bool {
	if err == nil {
		return false
	}
	var perm *PermanentSettleError
	if errors.As(err, &perm) {
		return true
	}
	var prob gamebackend.Problem
	if errors.As(err, &prob) {
		return prob.Status >= 400 && prob.Status < 500 && prob.Status != http.StatusRequestTimeout && prob.Status != http.StatusTooManyRequests
	}
	return false
}

// SettlementRequest holds the deterministic summary produced when a Room Actor finishes.
type SettlementRequest struct {
	Mode             string         `json:"mode,omitempty"`
	MatchID          string         `json:"match_id"`
	GameID           string         `json:"game_id"`
	RoomID           string         `json:"room_id"`
	InstanceID       string         `json:"instance_id"`
	Roster           []string       `json:"roster,omitempty"`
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

// DirectSettler settles directly through an embedded BackendPort implementation.
type DirectSettler struct {
	GameBackend BackendPort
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
		err := fmt.Errorf("http_settle_status_%d", resp.StatusCode)
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return &PermanentSettleError{Err: err}
		}
		return err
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
		Mode:            req.Mode,
		MatchID:         req.MatchID,
		GameID:          req.GameID,
		RoomID:          req.RoomID,
		InstanceID:      req.InstanceID,
		Roster:          append([]string(nil), req.Roster...),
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

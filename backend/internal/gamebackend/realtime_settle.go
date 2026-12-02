package gamebackend

import (
	"context"
	"database/sql"
	"encoding/json"
	"miniverse/backend/internal/rulepb"
	"strings"
	"time"
)

type RealtimePlayerResult struct {
	PlayerID string `json:"player_id"`
	Score    int64  `json:"score"`
	Rank     int    `json:"rank"`
}

// RealtimeRewardPolicy defines the server-authoritative leaderboard target and
// winner item grant for realtime matches.
type RealtimeRewardPolicy struct {
	BoardID      string
	Season       string
	RewardItem   string
	WinnerReward int64
}

// DefaultRealtimeRewardPolicy resolves the authoritative reward policy for gameID,
// ensuring caller-supplied match settlement payloads cannot inflate rewards.
func DefaultRealtimeRewardPolicy(gameID string) RealtimeRewardPolicy {
	item := "wood"
	if gameID == "card-game" {
		item = "gem"
	}
	return RealtimeRewardPolicy{
		BoardID:      "arena",
		Season:       "live",
		RewardItem:   item,
		WinnerReward: 1,
	}
}

type RealtimeMatchSettlement struct {
	MatchID          string                 `json:"match_id"`
	GameID           string                 `json:"game_id"`
	RoomID           string                 `json:"room_id"`
	InstanceID       string                 `json:"instance_id"`
	BoardID          string                 `json:"-"`
	Season           string                 `json:"-"`
	Seed             int64                  `json:"seed"`
	TickCount        int                    `json:"tick_count"`
	WinnerID         string                 `json:"winner_id"`
	StateHash        string                 `json:"state_hash"`
	StateHashUint64  uint64                 `json:"state_hash_uint64,omitempty"`
	ActionLog        []uint32               `json:"action_log,omitempty"`
	Suspicious       bool                   `json:"suspicious"`
	RuleCoreVerified *bool                  `json:"rulecore_verified,omitempty"`
	RewardItem       string                 `json:"-"`
	WinnerReward     int64                  `json:"-"`
	Results          []RealtimePlayerResult `json:"results"`
}

// SettleRealtimeMatch idempotently persists a completed real-time match by match_id,
// updates leaderboard scores, and grants winner rewards inside a single transaction.
func (s *Service) SettleRealtimeMatch(ctx context.Context, in RealtimeMatchSettlement) (bool, error) {
	if s.DB == nil {
		return true, nil
	}
	if strings.TrimSpace(in.MatchID) == "" || strings.TrimSpace(in.GameID) == "" {
		return false, bad(400, "invalid_match_settlement")
	}
	if in.RuleCoreVerified == nil && len(in.ActionLog) > 0 && strings.TrimSpace(s.RuleCoreAddr) != "" {
		valid, _, cppHash, vErr := s.VerifyArenaReplayWithRuleCore(ctx, uint32(in.Seed), in.ActionLog)
		if vErr == nil {
			ok := valid && (in.StateHashUint64 == 0 || cppHash == in.StateHashUint64)
			in.RuleCoreVerified = &ok
		}
	}
	policy := DefaultRealtimeRewardPolicy(in.GameID)
	boardID := policy.BoardID
	season := policy.Season
	resultsRaw, _ := json.Marshal(in.Results)
	if len(resultsRaw) == 0 {
		resultsRaw = []byte("[]")
	}

	var duplicate bool
	var updatedScores []RealtimePlayerResult
	now := time.Now().Unix()
	reachedNano := time.Now().UnixNano()

	err := s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"INSERT IGNORE INTO realtime_matches(match_id,game_id,room_id,instance_id,seed,tick_count,winner_id,state_hash,suspicious,rulecore_verified,results,settled_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
			in.MatchID, in.GameID, in.RoomID, in.InstanceID, in.Seed, in.TickCount, in.WinnerID, in.StateHash, in.Suspicious, in.RuleCoreVerified, resultsRaw, now,
		)
		if err != nil {
			return err
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			duplicate = true
			return nil
		}
		updatedScores = s.applyMatchScoresTx(ctx, tx, in, boardID, season, reachedNano)
		if in.WinnerID != "" && policy.WinnerReward > 0 && policy.RewardItem != "" {
			if err := grant(ctx, tx, in.GameID, in.WinnerID, "rt:"+in.MatchID, policy.RewardItem, policy.WinnerReward); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if !duplicate {
		for _, r := range updatedScores {
			s.updateBoardScoreRedis(ctx, in.GameID, boardID, season, "max", r.PlayerID, r.Score, reachedNano)
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordMatchSettled()
		}
	}
	return duplicate, nil
}

func (s *Service) applyMatchScoresTx(ctx context.Context, tx *sql.Tx, in RealtimeMatchSettlement, boardID, season string, reachedNano int64) []RealtimePlayerResult {
	var mode string
	var frozen bool
	if err := tx.QueryRowContext(ctx,
		"SELECT mode,frozen FROM boards WHERE game_id=? AND id=? AND season=?",
		in.GameID, boardID, season,
	).Scan(&mode, &frozen); err != nil || frozen || mode != "max" {
		return nil
	}
	var updated []RealtimePlayerResult
	for _, r := range in.Results {
		var old int64
		err := tx.QueryRowContext(ctx,
			"SELECT score FROM scores WHERE game_id=? AND board_id=? AND season=? AND player_id=?",
			in.GameID, boardID, season, r.PlayerID,
		).Scan(&old)
		if err == sql.ErrNoRows || (err == nil && r.Score > old) {
			if _, uErr := tx.ExecContext(ctx,
				"INSERT INTO scores(game_id,board_id,season,player_id,score,reached_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE score=VALUES(score),reached_at=VALUES(reached_at)",
				in.GameID, boardID, season, r.PlayerID, r.Score, reachedNano,
			); uErr == nil {
				updated = append(updated, r)
			}
		}
	}
	return updated
}

// VerifyArenaReplayWithRuleCore runs deterministic C++20 arena-v1 verification when RuleCore is reachable.
func (s *Service) VerifyArenaReplayWithRuleCore(ctx context.Context, seed uint32, actions []uint32) (valid bool, score int64, stateHash uint64, err error) {
	addr := strings.TrimSpace(s.RuleCoreAddr)
	if addr == "" {
		addr = "rulecore:50051"
	}
	if s.workers.ruleBreaker != nil {
		if allowed, _ := s.workers.ruleBreaker.Allow(); !allowed {
			return false, 0, 0, bad(503, "rulecore_circuit_open")
		}
	}
	client, err := s.ruleClient(addr)
	if err != nil {
		if s.workers.ruleBreaker != nil {
			s.workers.ruleBreaker.Record(false)
		}
		return false, 0, 0, err
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	t0 := time.Now()
	res, err := client.Replay(rpcCtx, &rulepb.ReplayRequest{Version: "arena-v1", Seed: seed, Actions: actions})
	lat := time.Since(t0)
	if err != nil {
		if s.workers.ruleBreaker != nil {
			s.workers.ruleBreaker.Record(false)
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordRuleCore(false, lat, "rulecore_unavailable")
		}
		return false, 0, 0, err
	}
	if s.workers.ruleBreaker != nil {
		s.workers.ruleBreaker.Record(true)
	}
	if s.Telemetry != nil {
		s.Telemetry.RecordRuleCore(true, lat, "")
	}
	return res.Valid, res.Score, res.StateHash, nil
}

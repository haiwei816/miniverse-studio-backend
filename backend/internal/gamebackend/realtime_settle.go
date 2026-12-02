package gamebackend

import (
	"context"
	"database/sql"
	"encoding/json"
	"miniverse/backend/internal/rulepb"
	"miniverse/backend/internal/telemetry"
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
	RuleCoreVerified *bool                  `json:"-"`
	RewardItem       string                 `json:"-"`
	WinnerReward     int64                  `json:"-"`
	Results          []RealtimePlayerResult `json:"results"`
}

// SettleRealtimeMatch idempotently persists a completed real-time match by match_id,
// enforces RuleCore deterministic verification, updates leaderboard scores atomically,
// and grants winner rewards inside a single transaction.
func (s *Service) SettleRealtimeMatch(ctx context.Context, in RealtimeMatchSettlement) (bool, error) {
	if s.DB == nil {
		return true, nil
	}
	if strings.TrimSpace(in.MatchID) == "" || strings.TrimSpace(in.GameID) == "" {
		return false, bad(400, "invalid_match_settlement")
	}
	// Never trust caller-supplied verification flag.
	in.RuleCoreVerified = nil

	var existing int
	if err := s.DB.QueryRowContext(ctx, "SELECT 1 FROM realtime_matches WHERE match_id=?", in.MatchID).Scan(&existing); err == nil {
		return true, nil
	} else if err != sql.ErrNoRows {
		return false, err
	}

	verified, err := s.verifyRealtimeSettlement(ctx, in)
	if err != nil {
		return false, err
	}
	in.RuleCoreVerified = verified
	rejected := verified != nil && !*verified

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

	err = s.transaction(ctx, func(tx *sql.Tx) error {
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
		if rejected {
			return nil
		}
		updatedScores, err = s.applyMatchScoresTx(ctx, tx, in, boardID, season, reachedNano)
		if err != nil {
			return err
		}
		if len(in.Results) >= 2 && in.WinnerID != "" && policy.WinnerReward > 0 && policy.RewardItem != "" {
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
		if rejected {
			if s.Telemetry != nil {
				s.Telemetry.RecordEvent(telemetry.Event{
					GameID:    in.GameID,
					PlayerID:  in.WinnerID,
					Category:  "settlement",
					ErrorCode: "realtime_settle_rejected",
					Detail:    in.MatchID,
				})
			}
			return false, nil
		}
		for _, r := range updatedScores {
			s.updateBoardScoreRedis(ctx, in.GameID, boardID, season, "max", r.PlayerID, r.Score, reachedNano)
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordMatchSettled()
		}
	}
	return duplicate, nil
}

func (s *Service) verifyRealtimeSettlement(ctx context.Context, in RealtimeMatchSettlement) (*bool, error) {
	if len(in.ActionLog) < 2 {
		return nil, bad(400, "missing_action_log")
	}
	playerCount := int(in.ActionLog[0])
	if playerCount < 1 || playerCount > 4 || playerCount != len(in.Results) {
		return nil, bad(400, "invalid_match_settlement")
	}
	actionSteps := len(in.ActionLog) - 1
	if actionSteps%playerCount != 0 || in.TickCount != actionSteps/playerCount {
		return nil, bad(400, "invalid_match_settlement")
	}
	seen := make(map[string]struct{}, len(in.Results))
	var winnerScore int64
	var maxScore int64
	winnerFound := false
	for i, r := range in.Results {
		if strings.TrimSpace(r.PlayerID) == "" {
			return nil, bad(400, "invalid_match_settlement")
		}
		if _, dup := seen[r.PlayerID]; dup {
			return nil, bad(400, "invalid_match_settlement")
		}
		seen[r.PlayerID] = struct{}{}
		if i == 0 || r.Score > maxScore {
			maxScore = r.Score
		}
		if r.PlayerID == in.WinnerID {
			winnerScore = r.Score
			winnerFound = true
		}
	}
	if !winnerFound {
		return nil, bad(400, "invalid_match_settlement")
	}
	valid, cppScore, cppHash, vErr := s.VerifyArenaReplayWithRuleCore(ctx, uint32(in.Seed), in.ActionLog)
	if vErr != nil {
		if !s.Sandbox {
			return nil, bad(503, "rulecore_unavailable_settlement_deferred")
		}
		return nil, nil
	}
	ok := valid && cppHash == in.StateHashUint64 && maxScore == cppScore && winnerScore == cppScore
	return &ok, nil
}

func (s *Service) applyMatchScoresTx(ctx context.Context, tx *sql.Tx, in RealtimeMatchSettlement, boardID, season string, reachedNano int64) ([]RealtimePlayerResult, error) {
	var mode string
	var frozen bool
	if err := tx.QueryRowContext(ctx,
		"SELECT mode,frozen FROM boards WHERE game_id=? AND id=? AND season=?",
		in.GameID, boardID, season,
	).Scan(&mode, &frozen); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if frozen || mode != "max" {
		return nil, nil
	}
	var updated []RealtimePlayerResult
	for _, r := range in.Results {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO scores(game_id,board_id,season,player_id,score,reached_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE reached_at=IF(VALUES(score)>score,VALUES(reached_at),reached_at), score=GREATEST(score,VALUES(score))",
			in.GameID, boardID, season, r.PlayerID, r.Score, reachedNano,
		); err != nil {
			return nil, err
		}
		var finalScore int64
		if err := tx.QueryRowContext(ctx,
			"SELECT score FROM scores WHERE game_id=? AND board_id=? AND season=? AND player_id=?",
			in.GameID, boardID, season, r.PlayerID,
		).Scan(&finalScore); err != nil {
			return nil, err
		}
		updated = append(updated, RealtimePlayerResult{
			PlayerID: r.PlayerID,
			Score:    finalScore,
			Rank:     r.Rank,
		})
	}
	return updated, nil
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

package gamebackend

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/rulepb"
	"miniverse/backend/internal/telemetry"
	"sort"
	"strings"
	"time"
)

const maxRealtimeBoardScore int64 = 1_000_000_000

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
	Mode             string                 `json:"mode,omitempty"`
	MatchID          string                 `json:"match_id"`
	GameID           string                 `json:"game_id"`
	RoomID           string                 `json:"room_id"`
	InstanceID       string                 `json:"instance_id"`
	Roster           []string               `json:"roster,omitempty"`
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

// ValidateRelayResults enforces identical validation rules in both RelaySim and settlement persistence.
func ValidateRelayResults(winnerID string, tickCount int, stateHash string, results []RealtimePlayerResult, allowedPlayers map[string]bool) error {
	winnerID = strings.TrimSpace(winnerID)
	if winnerID == "" || len(winnerID) > 64 {
		return errors.New("invalid_winner_id")
	}
	if tickCount < 0 || len(stateHash) > 128 {
		return errors.New("invalid_relay_metadata")
	}
	if len(results) < 1 || len(results) > 4 {
		return errors.New("invalid_ranked_count")
	}
	seen := make(map[string]struct{}, len(results))
	winnerFound := false
	var winnerScore int64
	for i, r := range results {
		pid := strings.TrimSpace(r.PlayerID)
		if pid == "" || len(pid) > 64 {
			return errors.New("invalid_player_id")
		}
		if len(allowedPlayers) > 0 && !allowedPlayers[pid] {
			return errors.New("player_not_in_room")
		}
		if _, dup := seen[pid]; dup {
			return errors.New("duplicate_player_id")
		}
		seen[pid] = struct{}{}
		if r.Score < 0 || r.Score > maxRealtimeBoardScore {
			return errors.New("invalid_player_score")
		}
		if r.Rank < 1 || r.Rank > len(results) {
			return errors.New("invalid_player_rank")
		}
		if i == 0 && r.Rank != 1 {
			return errors.New("invalid_top_rank")
		}
		if i > 0 {
			if r.Score > results[i-1].Score {
				return errors.New("scores_not_sorted")
			}
			if r.Rank < results[i-1].Rank {
				return errors.New("ranks_not_monotonic")
			}
			if r.Score < results[i-1].Score && r.Rank <= results[i-1].Rank {
				return errors.New("distinct_scores_share_rank")
			}
		}
		if pid == winnerID {
			winnerFound = true
			winnerScore = r.Score
		}
	}
	if !winnerFound || winnerScore != results[0].Score {
		return errors.New("winner_not_top_ranked")
	}
	return nil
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
	in.WinnerID = strings.TrimSpace(in.WinnerID)
	for i := range in.Results {
		in.Results[i].PlayerID = strings.TrimSpace(in.Results[i].PlayerID)
	}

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
	var boardMode string
	var updatedScores []settledScoreUpdate
	now := time.Now().Unix()
	reachedNano := time.Now().UnixNano()

	err = s.transaction(ctx, func(tx *sql.Tx) error {
		duplicate = false
		updatedScores = nil
		boardMode = ""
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
		updatedScores, boardMode, err = s.applyMatchScoresTx(ctx, tx, in, boardID, season, now, reachedNano)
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
		if boardMode != "" {
			for _, u := range updatedScores {
				s.updateBoardScoreRedis(ctx, in.GameID, boardID, season, boardMode, u.playerID, u.score, u.reachedAt)
			}
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordMatchSettled()
		}
	}
	return duplicate, nil
}

func (s *Service) resolveAuthoritativeRoomRoster(ctx context.Context, gameID, roomID string, fallback []string) map[string]bool {
	if s.Redis != nil && s.Redis.Raw() != nil && strings.TrimSpace(roomID) != "" {
		rCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		raw, err := s.Redis.Raw().Get(rCtx, "mv:rt:roster:"+strings.TrimSpace(roomID)).Result()
		cancel()
		if err == nil && raw != "" {
			var rec struct {
				GameID string   `json:"game_id"`
				Roster []string `json:"roster"`
			}
			if json.Unmarshal([]byte(raw), &rec) == nil && (rec.GameID == "" || rec.GameID == gameID) && len(rec.Roster) > 0 {
				allowed := make(map[string]bool, len(rec.Roster))
				for _, p := range rec.Roster {
					if p = strings.TrimSpace(p); p != "" {
						allowed[p] = true
					}
				}
				if len(allowed) > 0 {
					return allowed
				}
			}
		}
	}
	if len(fallback) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(fallback))
	for _, p := range fallback {
		if p = strings.TrimSpace(p); p != "" {
			allowed[p] = true
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	return allowed
}

func (s *Service) verifyRealtimeSettlement(ctx context.Context, in RealtimeMatchSettlement) (*bool, error) {
	allowed := s.resolveAuthoritativeRoomRoster(ctx, in.GameID, in.RoomID, in.Roster)
	if in.Mode == "relay-v1" {
		if err := ValidateRelayResults(in.WinnerID, in.TickCount, in.StateHash, in.Results, allowed); err != nil {
			return nil, bad(400, "invalid_match_settlement")
		}
		return nil, nil
	}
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
	if len(allowed) > 0 && len(allowed) != len(in.Results) {
		return nil, bad(400, "invalid_match_settlement")
	}
	seen := make(map[string]struct{}, len(in.Results))
	var winnerScore int64
	var maxScore int64
	winnerFound := false
	resultsStructurallySound := true
	for i, r := range in.Results {
		pid := strings.TrimSpace(r.PlayerID)
		if pid == "" {
			return nil, bad(400, "invalid_match_settlement")
		}
		if len(allowed) > 0 && !allowed[pid] {
			return nil, bad(400, "invalid_match_settlement")
		}
		if _, dup := seen[pid]; dup {
			return nil, bad(400, "invalid_match_settlement")
		}
		seen[pid] = struct{}{}
		if r.Score < 0 || r.Score > maxRealtimeBoardScore {
			resultsStructurallySound = false
		}
		if r.Rank != i+1 {
			resultsStructurallySound = false
		}
		if i > 0 && r.Score > in.Results[i-1].Score {
			resultsStructurallySound = false
		}
		if i == 0 || r.Score > maxScore {
			maxScore = r.Score
		}
		if pid == in.WinnerID {
			winnerScore = r.Score
			winnerFound = true
		}
	}
	if !winnerFound {
		return nil, bad(400, "invalid_match_settlement")
	}

	detValid, detPlayerScores, detSortedScores, detMaxScore, detHash := replayArenaV1(uint32(in.Seed), in.ActionLog)
	rosterMatch := matchRosterScores(in.Results, in.Roster, detPlayerScores)

	valid, cppScore, cppHash, vErr := s.VerifyArenaReplayWithRuleCore(ctx, uint32(in.Seed), in.ActionLog)
	if vErr != nil {
		if !s.Sandbox {
			return nil, bad(503, "rulecore_unavailable_settlement_deferred")
		}
		ok := resultsStructurallySound && detValid && detHash == in.StateHashUint64 && maxScore == detMaxScore && winnerScore == detMaxScore && matchSortedScores(in.Results, detSortedScores) && rosterMatch
		return &ok, nil
	}
	ok := resultsStructurallySound &&
		valid &&
		detValid &&
		cppHash == in.StateHashUint64 &&
		detHash == cppHash &&
		maxScore == cppScore &&
		winnerScore == cppScore &&
		detMaxScore == cppScore &&
		matchSortedScores(in.Results, detSortedScores) &&
		rosterMatch
	return &ok, nil
}

func matchRosterScores(results []RealtimePlayerResult, roster []string, expectedByIndex []int64) bool {
	if len(roster) == 0 || len(roster) != len(expectedByIndex) {
		return true
	}
	expectedByPlayer := make(map[string]int64, len(roster))
	for i, pid := range roster {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			return false
		}
		if _, dup := expectedByPlayer[pid]; dup {
			return false
		}
		expectedByPlayer[pid] = expectedByIndex[i]
	}
	for _, r := range results {
		exp, ok := expectedByPlayer[r.PlayerID]
		if !ok || r.Score != exp {
			return false
		}
	}
	return true
}

func matchSortedScores(results []RealtimePlayerResult, expected []int64) bool {
	if len(results) != len(expected) {
		return false
	}
	for i := range results {
		if results[i].Score != expected[i] {
			return false
		}
	}
	return true
}

// replayArenaV1 mirrors rulecore/arena_v1.cpp bit-for-bit so every player's final score
// (not just the winner's max score) is deterministically verified on settlement.
func replayArenaV1(seed uint32, actions []uint32) (valid bool, playerScores, sortedScores []int64, maxScore int64, hash uint64) {
	const (
		arenaSize        int32 = 1000
		normalMaxStep    int32 = 10
		dashMaxStep      int32 = 25
		dashCooldownTick int   = 20
		pickupRadiusSq   int32 = 30 * 30
		maxActiveOrbs    int   = 5
		maxArenaTicks    int   = 2400
	)
	if seed == 0 || len(actions) < 2 {
		return false, nil, nil, 0, 0
	}
	playerCount := int(actions[0])
	if playerCount < 1 || playerCount > 4 {
		return false, nil, nil, 0, 0
	}
	payloadLen := len(actions) - 1
	if payloadLen == 0 || payloadLen%playerCount != 0 {
		return false, nil, nil, 0, 0
	}
	tickCount := payloadLen / playerCount
	if tickCount > maxArenaTicks {
		return false, nil, nil, 0, 0
	}

	type player struct {
		x, y          int32
		score         int64
		dashReadyTick int
	}
	type orb struct {
		x, y, val int32
	}
	spawns := [4][2]int32{{150, 150}, {850, 850}, {150, 850}, {850, 150}}
	players := make([]player, playerCount)
	for i := 0; i < playerCount; i++ {
		sp := spawns[i%len(spawns)]
		players[i].x = sp[0]
		players[i].y = sp[1]
	}

	xorShift := func(state *uint32) uint32 {
		s := *state
		if s == 0 {
			s = 2463534242
		}
		s ^= s << 13
		s ^= s >> 17
		s ^= s << 5
		*state = s
		return s
	}
	fnv32 := func(h uint64, v uint32) uint64 {
		for i := 0; i < 4; i++ {
			h ^= uint64((v >> (i * 8)) & 0xff)
			h *= 1099511628211
		}
		return h
	}
	clamp := func(v, lo, hi int32) int32 {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}

	rng := seed
	orbs := make([]orb, 0, maxActiveOrbs)
	h := fnv32(14695981039346656037, seed)
	h = fnv32(h, uint32(playerCount))

	for tick := 0; tick < tickCount; tick++ {
		if tick%10 == 0 && len(orbs) < maxActiveOrbs {
			ox := int32(50 + xorShift(&rng)%901)
			oy := int32(50 + xorShift(&rng)%901)
			oval := int32(10 + (xorShift(&rng)%3)*5)
			orbs = append(orbs, orb{x: ox, y: oy, val: oval})
		}
		for i := 0; i < playerCount; i++ {
			packed := actions[1+tick*playerCount+i]
			if (packed & ^uint32(0x1ffff)) != 0 {
				return false, nil, nil, 0, 0
			}
			dx := int32(int8(packed & 0xff))
			dy := int32(int8((packed >> 8) & 0xff))
			dash := (packed & (1 << 16)) != 0

			limit := normalMaxStep
			if dash {
				if tick < players[i].dashReadyTick {
					return false, nil, nil, 0, 0
				}
				limit = dashMaxStep
				players[i].dashReadyTick = tick + dashCooldownTick
			}
			if dx < -limit || dx > limit || dy < -limit || dy > limit {
				return false, nil, nil, 0, 0
			}
			players[i].x = clamp(players[i].x+dx, 0, arenaSize)
			players[i].y = clamp(players[i].y+dy, 0, arenaSize)
		}
		for i := range players {
			for j := 0; j < len(orbs); {
				dx := players[i].x - orbs[j].x
				dy := players[i].y - orbs[j].y
				if dx*dx+dy*dy <= pickupRadiusSq {
					players[i].score += int64(orbs[j].val)
					orbs = append(orbs[:j], orbs[j+1:]...)
					continue
				}
				j++
			}
		}
		for _, p := range players {
			h = fnv32(h, uint32(p.x))
			h = fnv32(h, uint32(p.y))
			h = fnv32(h, uint32(p.score))
		}
		h = fnv32(h, rng)
	}

	rawScores := make([]int64, playerCount)
	scores := make([]int64, playerCount)
	var best int64
	for i, p := range players {
		rawScores[i] = p.score
		scores[i] = p.score
		if p.score > best {
			best = p.score
		}
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i] > scores[j] })
	return true, rawScores, scores, best, h
}

type settledScoreUpdate struct {
	playerID  string
	score     int64
	reachedAt int64
}

func (s *Service) applyMatchScoresTx(ctx context.Context, tx *sql.Tx, in RealtimeMatchSettlement, boardID, season string, nowUnix, reachedNano int64) ([]settledScoreUpdate, string, error) {
	var mode string
	var startsAt, endsAt int64
	var frozen, settled bool
	if err := tx.QueryRowContext(ctx,
		"SELECT mode,starts_at,ends_at,frozen,settled FROM boards WHERE game_id=? AND id=? AND season=? FOR SHARE",
		in.GameID, boardID, season,
	).Scan(&mode, &startsAt, &endsAt, &frozen, &settled); err != nil {
		if err == sql.ErrNoRows {
			return nil, "", nil
		}
		return nil, "", err
	}
	if frozen || settled || nowUnix < startsAt || nowUnix >= endsAt {
		return nil, "", nil
	}
	if mode != "max" && mode != "min" && mode != "sum" {
		return nil, "", nil
	}
	var upsertSQL string
	switch mode {
	case "max":
		upsertSQL = "INSERT INTO scores(game_id,board_id,season,player_id,score,reached_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE reached_at=IF(VALUES(score)>score,VALUES(reached_at),reached_at), score=GREATEST(score,VALUES(score))"
	case "min":
		upsertSQL = "INSERT INTO scores(game_id,board_id,season,player_id,score,reached_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE reached_at=IF(VALUES(score)<score,VALUES(reached_at),reached_at), score=LEAST(score,VALUES(score))"
	case "sum":
		upsertSQL = "INSERT INTO scores(game_id,board_id,season,player_id,score,reached_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE reached_at=IF(VALUES(score)>0 AND score<1000000000,VALUES(reached_at),reached_at), score=LEAST(1000000000,score+VALUES(score))"
	}
	var updated []settledScoreUpdate
	for _, r := range in.Results {
		if _, err := tx.ExecContext(ctx, upsertSQL,
			in.GameID, boardID, season, r.PlayerID, r.Score, reachedNano,
		); err != nil {
			return nil, "", err
		}
		var finalScore, finalReached int64
		if err := tx.QueryRowContext(ctx,
			"SELECT score,reached_at FROM scores WHERE game_id=? AND board_id=? AND season=? AND player_id=?",
			in.GameID, boardID, season, r.PlayerID,
		).Scan(&finalScore, &finalReached); err != nil {
			return nil, "", err
		}
		updated = append(updated, settledScoreUpdate{
			playerID:  r.PlayerID,
			score:     finalScore,
			reachedAt: finalReached,
		})
	}
	return updated, mode, nil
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

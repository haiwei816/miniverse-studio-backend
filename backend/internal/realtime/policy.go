package realtime

import "miniverse/backend/internal/gamebackend"

const (
	// MinArenaTicks and MaxArenaTicks bound server-authoritative arena matches.
	MinArenaTicks = 20
	// Must match C++ rulecore kMaxArenaTicks (2400).
	MaxArenaTicks = 2400
)

// RewardPolicy defines the server-authoritative leaderboard target and winner
// item grant for a realtime match. Players cannot override these fields.
type RewardPolicy struct {
	BoardID      string
	Season       string
	RewardItem   string
	WinnerReward int64
}

// DefaultRewardPolicy delegates to gamebackend.DefaultRealtimeRewardPolicy as the
// single source of truth for realtime settlement rewards.
func DefaultRewardPolicy(gameID string) RewardPolicy {
	p := gamebackend.DefaultRealtimeRewardPolicy(gameID)
	return RewardPolicy{
		BoardID:      p.BoardID,
		Season:       p.Season,
		RewardItem:   p.RewardItem,
		WinnerReward: p.WinnerReward,
	}
}

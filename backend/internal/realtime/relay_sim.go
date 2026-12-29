package realtime

import (
	"encoding/json"
	"errors"
	"miniverse/backend/internal/gamebackend"
	"sort"
	"strings"
	"time"
)

const (
	DefaultRelayHostGrace   = 15 * time.Second
	DefaultRelayMaxDuration = 30 * time.Minute
)

// RelayResultPayload is submitted by the host when a relay-v1 match concludes.
type RelayResultPayload struct {
	WinnerID  string          `json:"winner_id,omitempty"`
	StateHash string          `json:"state_hash,omitempty"`
	TickCount int             `json:"tick_count,omitempty"`
	Ranked    []RankedPlayer  `json:"ranked,omitempty"`
	Summary   json.RawMessage `json:"summary,omitempty"`
}

// RelaySim implements a game-agnostic, host-authoritative relay Simulation.
// Peers send opaque "intent" payloads unicast to the host; the host broadcasts
// "state", "snapshot", and "event" payloads to peers through the Room's DeltaRing
// for reconnect catch-up. On host disconnect, the room pauses for HostGraceTimeout
// before aborting cleanly without settling.
type RelaySim struct {
	hostID             string
	hostConnected      bool
	hostGraceTimeout   time.Duration
	maxDuration        time.Duration
	createdAt          time.Time
	hostDisconnectedAt time.Time
	paused             bool
	finished           bool
	finishReason       string

	seq            uint64
	peers          map[string]bool
	allowedPlayers map[string]bool
	lastSnapshot   json.RawMessage
	result         *RelayResultPayload
	resultRaw      json.RawMessage
}

func NewRelaySim(cfg RoomConfig) *RelaySim {
	hostID := strings.TrimSpace(cfg.HostID)
	if hostID == "" && len(cfg.Players) > 0 {
		hostID = strings.TrimSpace(cfg.Players[0])
	}
	grace := cfg.HostGraceTimeout
	if grace <= 0 {
		grace = DefaultRelayHostGrace
	}
	maxDur := cfg.MaxDuration
	if maxDur <= 0 {
		maxDur = DefaultRelayMaxDuration
	}
	allowed := make(map[string]bool, len(cfg.Players)+1)
	if hostID != "" {
		allowed[hostID] = true
	}
	for _, pid := range cfg.Players {
		if pid = strings.TrimSpace(pid); pid != "" {
			allowed[pid] = true
		}
	}
	return &RelaySim{
		hostID:           hostID,
		hostGraceTimeout: grace,
		maxDuration:      maxDur,
		createdAt:        time.Now(),
		peers:            make(map[string]bool),
		allowedPlayers:   allowed,
	}
}

func (s *RelaySim) Mode() string  { return ModeRelayV1 }
func (s *RelaySim) Tick() int     { return int(s.seq) }
func (s *RelaySim) MaxTicks() int { return 0 }

func (s *RelaySim) OnJoin(playerID, _ string, _ time.Time) []Outbound {
	if trimmed := strings.TrimSpace(playerID); trimmed != "" {
		s.allowedPlayers[trimmed] = true
	}
	if playerID == s.hostID {
		wasPaused := s.paused
		s.hostConnected = true
		s.paused = false
		s.hostDisconnectedAt = time.Time{}
		if wasPaused {
			return []Outbound{
				{
					Target:          TargetBroadcastExcept,
					ExcludePlayerID: s.hostID,
					Frame: ServerFrame{
						Type:   "relay_resumed",
						Reason: "host_reconnected",
					},
				},
			}
		}
		return []Outbound{
			{
				Target:          TargetBroadcastExcept,
				ExcludePlayerID: s.hostID,
				Frame: ServerFrame{
					Type:     "peer_joined",
					PlayerID: playerID,
					Role:     RoleHost,
				},
			},
		}
	}

	s.peers[playerID] = true
	out := []Outbound{
		{
			Target:          TargetBroadcastExcept,
			ExcludePlayerID: playerID,
			Frame: ServerFrame{
				Type:     "peer_joined",
				PlayerID: playerID,
				Role:     RolePeer,
			},
		},
	}
	if s.paused {
		out = append(out, Outbound{
			Target:     TargetPlayer,
			ToPlayerID: playerID,
			Frame: ServerFrame{
				Type:   "relay_paused",
				Reason: "host_disconnected",
			},
		})
	}
	return out
}

func (s *RelaySim) OnLeave(playerID string, now time.Time) []Outbound {
	if playerID == s.hostID {
		s.hostConnected = false
		if !s.finished {
			s.paused = true
			s.hostDisconnectedAt = now
			return []Outbound{
				{
					Target:          TargetBroadcastExcept,
					ExcludePlayerID: s.hostID,
					Frame: ServerFrame{
						Type:   "relay_paused",
						Reason: "host_disconnected",
					},
				},
			}
		}
		return nil
	}
	delete(s.peers, playerID)
	return []Outbound{
		{
			Target:          TargetBroadcastExcept,
			ExcludePlayerID: playerID,
			Frame: ServerFrame{
				Type:     "peer_left",
				PlayerID: playerID,
				Role:     RolePeer,
			},
		},
	}
}

func (s *RelaySim) PopulateWelcome(frame *ServerFrame, playerID, _ string, needSnapshot bool) {
	frame.Seq = s.seq
	if frame.Role == "" {
		if playerID == s.hostID {
			frame.Role = RoleHost
		} else {
			frame.Role = RolePeer
		}
	}
	if needSnapshot && playerID != s.hostID && len(s.lastSnapshot) > 0 {
		frame.Payload = cloneRawJSON(s.lastSnapshot)
	}
}

func (s *RelaySim) OnInput(playerID, _ string, frame ClientFrame, _ time.Time) []Outbound {
	if s.finished {
		return nil
	}
	kind := strings.TrimSpace(frame.Kind)
	if kind == "" && frame.Type != "relay" {
		kind = strings.TrimSpace(frame.Type)
	}
	isHost := playerID == s.hostID

	switch kind {
	case "intent":
		if isHost || s.paused || !s.hostConnected {
			return nil
		}
		return []Outbound{
			{
				Target:     TargetPlayer,
				ToPlayerID: s.hostID,
				Frame: ServerFrame{
					Type:    "relay",
					Kind:    "intent",
					From:    playerID,
					Seq:     frame.Seq,
					Payload: cloneRawJSON(frame.Payload),
				},
			},
		}

	case "state", "snapshot":
		if !isHost {
			return []Outbound{
				{
					Target:     TargetPlayer,
					ToPlayerID: playerID,
					Frame:      ServerFrame{Type: "error", Error: "host_only_message"},
				},
			}
		}
		s.seq++
		payload := cloneRawJSON(frame.Payload)
		if len(payload) > 0 {
			s.lastSnapshot = payload
		}
		isKF := kind == "snapshot"
		delta := TickDeltaView{
			Seq:      s.seq,
			Keyframe: isKF,
			Kind:     kind,
			From:     playerID,
			Payload:  payload,
		}
		return []Outbound{
			{
				Target:          TargetBroadcastExcept,
				ExcludePlayerID: s.hostID,
				Delta:           &delta,
				Frame: ServerFrame{
					Type:     "relay",
					Kind:     kind,
					From:     playerID,
					Seq:      s.seq,
					Keyframe: isKF,
					Payload:  payload,
				},
			},
		}

	case "event":
		if !isHost {
			return []Outbound{
				{
					Target:     TargetPlayer,
					ToPlayerID: playerID,
					Frame:      ServerFrame{Type: "error", Error: "host_only_message"},
				},
			}
		}
		s.seq++
		payload := cloneRawJSON(frame.Payload)
		delta := TickDeltaView{
			Seq:     s.seq,
			Kind:    "event",
			From:    playerID,
			Payload: payload,
		}
		return []Outbound{
			{
				Target:          TargetBroadcastExcept,
				ExcludePlayerID: s.hostID,
				Delta:           &delta,
				Frame: ServerFrame{
					Type:    "relay",
					Kind:    "event",
					From:    playerID,
					Seq:     s.seq,
					Payload: payload,
				},
			},
		}

	case "result":
		if !isHost {
			return []Outbound{
				{
					Target:     TargetPlayer,
					ToPlayerID: playerID,
					Frame:      ServerFrame{Type: "error", Error: "host_only_message"},
				},
			}
		}
		parsed, err := parseAndValidateRelayResult(frame.Payload, s.allowedPlayers)
		if err != nil {
			return []Outbound{
				{
					Target:     TargetPlayer,
					ToPlayerID: playerID,
					Frame:      ServerFrame{Type: "error", Error: "invalid_result_payload"},
				},
			}
		}
		s.result = parsed
		s.resultRaw = cloneRawJSON(frame.Payload)
		s.finished = true
		s.finishReason = "completed"
		return nil

	default:
		return nil
	}
}

func (s *RelaySim) Step(now time.Time) []Outbound {
	if s.finished {
		return nil
	}
	if s.paused && !s.hostConnected && !s.hostDisconnectedAt.IsZero() && now.Sub(s.hostDisconnectedAt) >= s.hostGraceTimeout {
		s.finished = true
		s.finishReason = "host_timeout"
	} else if s.maxDuration > 0 && now.Sub(s.createdAt) >= s.maxDuration {
		s.finished = true
		s.finishReason = "room_timeout"
	}
	return nil
}

func (s *RelaySim) Finished() bool {
	return s.finished
}

func (s *RelaySim) Finish(cfg RoomConfig) (ServerFrame, SettlementRequest, bool) {
	if s.result != nil {
		roster := make([]string, 0, len(s.allowedPlayers))
		for pid := range s.allowedPlayers {
			roster = append(roster, pid)
		}
		sort.Strings(roster)
		finalFrame := ServerFrame{
			Type:      "match_over",
			RoomID:    cfg.RoomID,
			MatchID:   cfg.MatchID,
			Seq:       s.seq,
			WinnerID:  s.result.WinnerID,
			StateHash: s.result.StateHash,
			TickCount: s.result.TickCount,
			Reason:    "completed",
			Payload:   cloneRawJSON(s.resultRaw),
			ServerTS:  time.Now().UnixMilli(),
		}
		settlement := SettlementRequest{
			Mode:         ModeRelayV1,
			MatchID:      cfg.MatchID,
			GameID:       cfg.GameID,
			RoomID:       cfg.RoomID,
			InstanceID:   cfg.InstanceID,
			Roster:       roster,
			BoardID:      cfg.BoardID,
			Season:       cfg.Season,
			RewardItem:   cfg.RewardItem,
			WinnerReward: cfg.WinnerReward,
			Seed:         cfg.Seed,
			TickCount:    s.result.TickCount,
			WinnerID:     s.result.WinnerID,
			StateHash:    s.result.StateHash,
			Ranked:       append([]RankedPlayer(nil), s.result.Ranked...),
		}
		return finalFrame, settlement, true
	}
	reason := s.finishReason
	if reason == "" {
		reason = "aborted"
	}
	return ServerFrame{
		Type:     "match_over",
		RoomID:   cfg.RoomID,
		MatchID:  cfg.MatchID,
		Seq:      s.seq,
		Reason:   reason,
		ServerTS: time.Now().UnixMilli(),
	}, SettlementRequest{}, false
}

func parseAndValidateRelayResult(raw json.RawMessage, allowedPlayers map[string]bool) (*RelayResultPayload, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty_result_payload")
	}
	var p RelayResultPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	p.WinnerID = strings.TrimSpace(p.WinnerID)
	results := make([]gamebackend.RealtimePlayerResult, len(p.Ranked))
	for i := range p.Ranked {
		p.Ranked[i].PlayerID = strings.TrimSpace(p.Ranked[i].PlayerID)
		results[i] = gamebackend.RealtimePlayerResult{
			PlayerID: p.Ranked[i].PlayerID,
			Score:    p.Ranked[i].Score,
			Rank:     p.Ranked[i].Rank,
		}
	}
	if err := gamebackend.ValidateRelayResults(p.WinnerID, p.TickCount, p.StateHash, results, allowedPlayers); err != nil {
		return nil, err
	}
	return &p, nil
}

func cloneRawJSON(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make(json.RawMessage, len(src))
	copy(dst, src)
	return dst
}

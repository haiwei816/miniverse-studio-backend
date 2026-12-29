package realtime

import "time"

const (
	ModeArenaV1 = "arena-v1"
	ModeRelayV1 = "relay-v1"

	RoleHost = "host"
	RolePeer = "peer"
)

// OutboundTarget specifies which connected clients should receive an Outbound frame.
type OutboundTarget uint8

const (
	TargetBroadcast OutboundTarget = iota
	TargetPlayer
	TargetBroadcastExcept
)

// Outbound describes a frame produced by a Simulation to be dispatched by the Room Actor.
type Outbound struct {
	Target          OutboundTarget
	ToPlayerID      string
	ExcludePlayerID string
	Frame           ServerFrame
	Delta           *TickDeltaView
}

// Simulation encapsulates the game-specific state machine hosted inside a Room Actor.
// All methods are called exclusively from the Room's single runLoop goroutine.
type Simulation interface {
	Mode() string
	Tick() int
	MaxTicks() int
	OnJoin(playerID, role string, now time.Time) []Outbound
	OnLeave(playerID string, now time.Time) []Outbound
	PopulateWelcome(frame *ServerFrame, playerID, role string, needSnapshot bool)
	OnInput(playerID, role string, frame ClientFrame, now time.Time) []Outbound
	Step(now time.Time) []Outbound
	Finished() bool
	Finish(cfg RoomConfig) (finalFrame ServerFrame, settlement SettlementRequest, shouldSettle bool)
}

// ArenaSim adapts ArenaState to the Simulation interface for server-authoritative 20Hz matches.
type ArenaSim struct {
	state   *ArenaState
	players []string
}

func NewArenaSim(seed uint32, players []string, maxTicks int) *ArenaSim {
	return &ArenaSim{
		state:   NewArenaState(seed, players, maxTicks),
		players: append([]string(nil), players...),
	}
}

func (a *ArenaSim) Mode() string  { return ModeArenaV1 }
func (a *ArenaSim) Tick() int     { return a.state.Tick }
func (a *ArenaSim) MaxTicks() int { return a.state.MaxTicks }

func (a *ArenaSim) OnJoin(playerID, _ string, _ time.Time) []Outbound {
	a.state.SetConnected(playerID, true)
	return nil
}

func (a *ArenaSim) OnLeave(playerID string, _ time.Time) []Outbound {
	a.state.SetConnected(playerID, false)
	return nil
}

func (a *ArenaSim) PopulateWelcome(frame *ServerFrame, _, _ string, needSnapshot bool) {
	frame.Seq = uint64(a.state.Tick)
	if needSnapshot {
		frame.Players = append([]PlayerState(nil), a.state.Players...)
		frame.Orbs = append([]OrbState(nil), a.state.Orbs...)
	}
}

func (a *ArenaSim) OnInput(playerID, _ string, frame ClientFrame, _ time.Time) []Outbound {
	a.state.QueueInput(playerID, PlayerInputCmd{
		DX:   frame.DX,
		DY:   frame.DY,
		Dash: frame.Dash,
		Seq:  frame.Seq,
	})
	return nil
}

func (a *ArenaSim) Step(now time.Time) []Outbound {
	delta := a.state.StepTick()
	return []Outbound{
		{
			Target: TargetBroadcast,
			Delta:  &delta,
			Frame: ServerFrame{
				Type:        "tick_delta",
				Seq:         delta.Seq,
				Keyframe:    delta.Keyframe,
				Players:     delta.Players,
				Orbs:        delta.Orbs,
				OrbsAdded:   delta.OrbsAdded,
				OrbsRemoved: delta.OrbsRemoved,
				ServerTS:    now.UnixMilli(),
			},
		},
	}
}

func (a *ArenaSim) Finished() bool {
	return a.state.Finished()
}

func (a *ArenaSim) Finish(cfg RoomConfig) (ServerFrame, SettlementRequest, bool) {
	hashHex := a.state.StateHashHex()
	if !a.state.Finished() {
		return ServerFrame{
			Type:      "match_over",
			RoomID:    cfg.RoomID,
			MatchID:   cfg.MatchID,
			Seq:       uint64(a.state.Tick),
			Players:   append([]PlayerState(nil), a.state.Players...),
			StateHash: hashHex,
			TickCount: a.state.Tick,
			Reason:    "aborted",
			ServerTS:  time.Now().UnixMilli(),
		}, SettlementRequest{}, false
	}
	winnerID, ranked := a.state.Results()
	finalFrame := ServerFrame{
		Type:      "match_over",
		RoomID:    cfg.RoomID,
		MatchID:   cfg.MatchID,
		Seq:       uint64(a.state.Tick),
		Players:   append([]PlayerState(nil), a.state.Players...),
		WinnerID:  winnerID,
		StateHash: hashHex,
		TickCount: a.state.Tick,
		Reason:    "completed",
		ServerTS:  time.Now().UnixMilli(),
	}
	settlement := SettlementRequest{
		Mode:             ModeArenaV1,
		MatchID:          cfg.MatchID,
		GameID:           cfg.GameID,
		RoomID:           cfg.RoomID,
		InstanceID:       cfg.InstanceID,
		Roster:           append([]string(nil), a.players...),
		BoardID:          cfg.BoardID,
		Season:           cfg.Season,
		RewardItem:       cfg.RewardItem,
		WinnerReward:     cfg.WinnerReward,
		Seed:             a.state.Seed,
		TickCount:        a.state.Tick,
		WinnerID:         winnerID,
		StateHash:        hashHex,
		StateHashUint64:  a.state.StateHash,
		SuspiciousInputs: a.state.SuspiciousInputs,
		ActionLog:        a.state.ActionLog(),
		Ranked:           ranked,
	}
	return finalFrame, settlement, true
}

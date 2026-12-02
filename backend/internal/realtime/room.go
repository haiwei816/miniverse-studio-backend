package realtime

import (
	"context"
	"log/slog"
	"miniverse/backend/internal/telemetry"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultTickInterval = 50 * time.Millisecond // 20Hz authoritative tick
	DisconnectGrace     = 30 * time.Second
)

type RoomConfig struct {
	RoomID       string
	MatchID      string
	GameID       string
	InstanceID   string
	BoardID      string
	Season       string
	RewardItem   string
	WinnerReward int64
	Seed         uint32
	MaxTicks     int
	TickInterval time.Duration
	Players      []string
	Settler      Settler
	Telemetry    *telemetry.Recorder
	OnClosed     func(roomID string)
}

type attachReq struct {
	conn    *ClientConn
	lastSeq uint64
	replyCh chan attachResp
}

type attachResp struct {
	err error
}

type inputEnvelope struct {
	playerID string
	frame    ClientFrame
}

// Room runs a single-goroutine lock-free Actor owning ArenaState, DeltaRing, and attached ClientConns.
//
// Concurrency invariants:
//   - ArenaState and DeltaRing are mutated exclusively inside runLoop().
//   - External callers communicate via bounded channels (attachCh, detachCh, inputCh, drainCh)
//     and exit cleanly when stopCh/doneCh closes.
type Room struct {
	cfg      RoomConfig
	arena    *ArenaState
	ring     *DeltaRing
	clients  map[string]*ClientConn
	offline  map[string]int64
	tickDur  time.Duration
	attachCh chan attachReq
	detachCh chan *ClientConn
	inputCh  chan inputEnvelope
	drainCh  chan struct{}
	stopOnce    sync.Once
	stopCh      chan struct{}
	doneCh      chan struct{}
	tickMS      []int64
	currentTick atomic.Int64
}

func NewRoom(cfg RoomConfig) *Room {
	tickDur := cfg.TickInterval
	if tickDur <= 0 {
		tickDur = DefaultTickInterval
	}
	r := &Room{
		cfg:      cfg,
		arena:    NewArenaState(cfg.Seed, cfg.Players, cfg.MaxTicks),
		ring:     NewDeltaRing(128),
		clients:  make(map[string]*ClientConn, len(cfg.Players)),
		offline:  make(map[string]int64),
		tickDur:  tickDur,
		attachCh: make(chan attachReq, 8),
		detachCh: make(chan *ClientConn, 16),
		inputCh:  make(chan inputEnvelope, 256),
		drainCh:  make(chan struct{}),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	if cfg.Telemetry != nil {
		cfg.Telemetry.AddRoomsActive(1)
	}
	go r.runLoop()
	return r
}

func (r *Room) Attach(conn *ClientConn, lastSeq uint64) error {
	reply := make(chan attachResp, 1)
	select {
	case <-r.doneCh:
		return context.Canceled
	case r.attachCh <- attachReq{conn: conn, lastSeq: lastSeq, replyCh: reply}:
	}
	select {
	case <-r.doneCh:
		return context.Canceled
	case res := <-reply:
		return res.err
	}
}

func (r *Room) Detach(conn *ClientConn) {
	select {
	case <-r.doneCh:
	case r.detachCh <- conn:
	}
}

func (r *Room) EnqueueInput(playerID string, frame ClientFrame) {
	select {
	case <-r.doneCh:
	case r.inputCh <- inputEnvelope{playerID: playerID, frame: frame}:
	default:
	}
}

func (r *Room) Stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
	})
	<-r.doneCh
}

func (r *Room) Wait() { <-r.doneCh }

func (r *Room) StatusSnapshot() map[string]any {
	return map[string]any{
		"room_id":     r.cfg.RoomID,
		"match_id":    r.cfg.MatchID,
		"game_id":     r.cfg.GameID,
		"instance_id": r.cfg.InstanceID,
		"players":     len(r.cfg.Players),
		"tick":        r.currentTick.Load(),
		"max_ticks":   r.arena.MaxTicks,
	}
}

func (r *Room) runLoop() {
	defer r.cleanupOnExit()

	// Anchor tick schedule to epoch so drift from GC or serialization never accumulates.
	epoch := time.Now()
	nextTick := epoch.Add(r.tickDur)
	timer := time.NewTimer(r.tickDur)
	defer timer.Stop()

	for {
		select {
		case <-r.stopCh:
			r.finishAndSettle()
			return
		case req := <-r.attachCh:
			req.replyCh <- attachResp{err: r.handleAttach(req.conn, req.lastSeq)}
		case c := <-r.detachCh:
			r.handleDetach(c)
		case env := <-r.inputCh:
			if env.frame.Type == "ping" {
				if c := r.clients[env.playerID]; c != nil {
					c.TrySend(ServerFrame{Type: "pong", ClientTS: env.frame.ClientT, ServerTS: time.Now().UnixMilli()})
				}
				continue
			}
			r.arena.QueueInput(env.playerID, PlayerInputCmd{DX: env.frame.DX, DY: env.frame.DY, Dash: env.frame.Dash})
		case <-timer.C:
			r.stepAndBroadcast()
			if r.arena.Finished() {
				r.finishAndSettle()
				return
			}
			nextTick = nextTick.Add(r.tickDur)
			delay := time.Until(nextTick)
			if delay < 0 {
				// Catch up without negative timer sleep if a GC pause exceeded one tick interval.
				delay = time.Millisecond
				nextTick = time.Now().Add(delay)
			}
			timer.Reset(delay)
		}
	}
}

func (r *Room) handleAttach(c *ClientConn, lastSeq uint64) error {
	if old, ok := r.clients[c.PlayerID]; ok && old != nil && old != c {
		old.Close("replaced_by_reconnect")
	}
	delete(r.offline, c.PlayerID)
	r.clients[c.PlayerID] = c
	r.arena.SetConnected(c.PlayerID, true)

	seq := uint64(r.arena.Tick)
	mode := "fresh"
	var missed []TickDeltaView
	var snapPlayers []PlayerState
	var snapOrbs []OrbState

	if lastSeq > 0 {
		if frames, ok := r.ring.CatchUp(lastSeq); ok {
			mode = "delta_catchup"
			missed = frames
		} else {
			mode = "snapshot_fallback"
			snapPlayers = append([]PlayerState(nil), r.arena.Players...)
			snapOrbs = append([]OrbState(nil), r.arena.Orbs...)
		}
		if r.cfg.Telemetry != nil {
			r.cfg.Telemetry.RecordRoomReconnect()
		}
	} else {
		snapPlayers = append([]PlayerState(nil), r.arena.Players...)
		snapOrbs = append([]OrbState(nil), r.arena.Orbs...)
	}

	c.TrySend(ServerFrame{
		Type:         "welcome",
		RoomID:       r.cfg.RoomID,
		MatchID:      r.cfg.MatchID,
		PlayerID:     c.PlayerID,
		Seq:          seq,
		RecoveryMode: mode,
		MissedFrames: missed,
		Players:      snapPlayers,
		Orbs:         snapOrbs,
		ServerTS:     time.Now().UnixMilli(),
	})
	return nil
}

func (r *Room) handleDetach(c *ClientConn) {
	if cur, ok := r.clients[c.PlayerID]; ok && cur == c {
		delete(r.clients, c.PlayerID)
		r.arena.SetConnected(c.PlayerID, false)
		r.offline[c.PlayerID] = time.Now().Add(DisconnectGrace).Unix()
	}
}

func (r *Room) stepAndBroadcast() {
	t0 := time.Now()
	delta := r.arena.StepTick()
	r.currentTick.Store(int64(r.arena.Tick))
	r.ring.Push(delta)

	frame := ServerFrame{
		Type:     "tick_delta",
		RoomID:   r.cfg.RoomID,
		Seq:      delta.Seq,
		Players:  delta.Players,
		Orbs:     delta.Orbs,
		ServerTS: time.Now().UnixMilli(),
	}
	for _, c := range r.clients {
		c.TrySend(frame)
	}
	r.tickMS = append(r.tickMS, time.Since(t0).Milliseconds())
	if len(r.tickMS) >= 20 && r.cfg.Telemetry != nil {
		sorted := append([]int64(nil), r.tickMS...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		idx := min(len(sorted)-1, int(float64(len(sorted)-1)*0.99))
		r.cfg.Telemetry.RecordRoomTickP99(sorted[idx])
		r.tickMS = r.tickMS[:0]
	}
}

func (r *Room) finishAndSettle() {
	winnerID, ranked := r.arena.Results()
	hashHex := r.arena.StateHashHex()
	finalFrame := ServerFrame{
		Type:      "match_over",
		RoomID:    r.cfg.RoomID,
		MatchID:   r.cfg.MatchID,
		Seq:       uint64(r.arena.Tick),
		Players:   append([]PlayerState(nil), r.arena.Players...),
		WinnerID:  winnerID,
		StateHash: hashHex,
		TickCount: r.arena.Tick,
		ServerTS:  time.Now().UnixMilli(),
	}
	for _, c := range r.clients {
		c.TrySend(finalFrame)
	}
	if r.cfg.Settler != nil {
		req := SettlementRequest{
			MatchID:          r.cfg.MatchID,
			GameID:           r.cfg.GameID,
			RoomID:           r.cfg.RoomID,
			InstanceID:       r.cfg.InstanceID,
			BoardID:          r.cfg.BoardID,
			Season:           r.cfg.Season,
			RewardItem:       r.cfg.RewardItem,
			WinnerReward:     r.cfg.WinnerReward,
			Seed:             r.arena.Seed,
			TickCount:        r.arena.Tick,
			WinnerID:         winnerID,
			StateHash:        hashHex,
			StateHashUint64:  r.arena.StateHash,
			SuspiciousInputs: r.arena.SuspiciousInputs,
			ActionLog:        r.arena.ActionLog(),
			Ranked:           ranked,
		}
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = r.cfg.Settler.Settle(ctx, req)
			cancel()
			if err == nil {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		if err != nil {
			slog.Error("realtime match settlement failed",
				"match_id", r.cfg.MatchID,
				"room_id", r.cfg.RoomID,
				"game_id", r.cfg.GameID,
				"err", err,
			)
			if r.cfg.Telemetry != nil {
				r.cfg.Telemetry.RecordEvent(telemetry.Event{
					GameID:     r.cfg.GameID,
					Category:   "realtime_settle",
					Method:     "INTERNAL",
					Path:       "/internal/realtime/settle",
					StatusCode: 500,
					ErrorCode:  "realtime_settle_failed",
					Detail: map[string]any{
						"match_id": r.cfg.MatchID,
						"room_id":  r.cfg.RoomID,
						"error":    err.Error(),
					},
				})
			}
		}
	}
}

func (r *Room) cleanupOnExit() {
	for _, c := range r.clients {
		c.GracefulClose()
	}
	clear(r.clients)
	if r.cfg.Telemetry != nil {
		r.cfg.Telemetry.AddRoomsActive(-1)
	}
	close(r.doneCh)
	if r.cfg.OnClosed != nil {
		r.cfg.OnClosed(r.cfg.RoomID)
	}
}

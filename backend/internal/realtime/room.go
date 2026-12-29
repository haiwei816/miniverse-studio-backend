package realtime

import (
	"context"
	"encoding/json"
	"miniverse/backend/internal/telemetry"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultTickInterval = 50 * time.Millisecond // 20Hz authoritative tick
)

type RoomConfig struct {
	RoomID           string
	MatchID          string
	GameID           string
	InstanceID       string
	Mode             string
	HostID           string
	HostGraceTimeout time.Duration
	MaxDuration      time.Duration
	BoardID          string
	Season           string
	RewardItem       string
	WinnerReward     int64
	Seed             uint32
	MaxTicks         int
	TickInterval     time.Duration
	Players          []string
	Sim              Simulation
	Dispatcher       *SettlementDispatcher
	Telemetry        *telemetry.Recorder
	OnClosed         func(roomID string)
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
	role     string
	frame    ClientFrame
}

// Room runs a single-goroutine lock-free Actor owning a Simulation, DeltaRing, and attached ClientConns.
//
// Concurrency invariants:
//   - Simulation and DeltaRing are mutated exclusively inside runLoop().
//   - External callers communicate via bounded channels (attachCh, detachCh, inputCh, drainCh)
//     and exit cleanly when stopCh/doneCh closes.
type Room struct {
	cfg         RoomConfig
	sim         Simulation
	maxTicks    int
	ring        *DeltaRing
	clients     map[string]*ClientConn
	tickDur     time.Duration
	attachCh    chan attachReq
	detachCh    chan *ClientConn
	inputCh     chan inputEnvelope
	drainCh     chan struct{}
	stopOnce    sync.Once
	stopCh      chan struct{}
	doneCh      chan struct{}
	currentTick atomic.Int64
}

func NewRoom(cfg RoomConfig) *Room {
	tickDur := cfg.TickInterval
	if tickDur <= 0 {
		tickDur = DefaultTickInterval
	}
	var sim Simulation
	switch {
	case cfg.Sim != nil:
		sim = cfg.Sim
	case cfg.Mode == ModeRelayV1:
		sim = NewRelaySim(cfg)
	default:
		sim = NewArenaSim(cfg.Seed, cfg.Players, cfg.MaxTicks)
	}
	r := &Room{
		cfg:      cfg,
		sim:      sim,
		maxTicks: sim.MaxTicks(),
		ring:     NewDeltaRing(128),
		clients:  make(map[string]*ClientConn, len(cfg.Players)),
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
	r.EnqueueInputWithRole(playerID, "", frame)
}

func (r *Room) EnqueueInputWithRole(playerID, role string, frame ClientFrame) {
	select {
	case <-r.doneCh:
	case r.inputCh <- inputEnvelope{playerID: playerID, role: role, frame: frame}:
	default:
		if r.cfg.Telemetry != nil {
			r.cfg.Telemetry.RecordRoomInputDrop()
		}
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
		"mode":        r.sim.Mode(),
		"instance_id": r.cfg.InstanceID,
		"players":     len(r.cfg.Players),
		"tick":        r.currentTick.Load(),
		"max_ticks":   r.maxTicks,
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
			r.abortOnStop()
			return
		case req := <-r.attachCh:
			req.replyCh <- attachResp{err: r.handleAttach(req.conn, req.lastSeq)}
		case c := <-r.detachCh:
			r.handleDetach(c)
			if r.sim.Finished() {
				r.finishAndSettle()
				return
			}
		case env := <-r.inputCh:
			if env.frame.Type == "ping" {
				if c := r.clients[env.playerID]; c != nil {
					c.TrySend(ServerFrame{Type: "pong", ClientTS: env.frame.ClientT, ServerTS: time.Now().UnixMilli()})
				}
				continue
			}
			r.dispatchOutbound(r.sim.OnInput(env.playerID, env.role, env.frame, time.Now()))
			if r.sim.Finished() {
				r.finishAndSettle()
				return
			}
		case <-timer.C:
			r.stepAndBroadcast()
			if r.sim.Finished() {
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
	now := time.Now()
	if old, ok := r.clients[c.PlayerID]; ok && old != nil && old != c {
		old.Close("replaced_by_reconnect")
	}
	r.clients[c.PlayerID] = c
	postJoin := r.sim.OnJoin(c.PlayerID, c.Role, now)

	mode := "fresh"
	var missed []TickDeltaView
	needSnapshot := false

	if lastSeq > 0 {
		if frames, ok := r.ring.CatchUp(lastSeq); ok {
			mode = "delta_catchup"
			missed = frames
		} else {
			mode = "snapshot_fallback"
			needSnapshot = true
		}
		if r.cfg.Telemetry != nil {
			r.cfg.Telemetry.RecordRoomReconnect()
		}
	} else {
		needSnapshot = true
	}

	welcome := ServerFrame{
		Type:         "welcome",
		RoomID:       r.cfg.RoomID,
		MatchID:      r.cfg.MatchID,
		PlayerID:     c.PlayerID,
		Role:         c.Role,
		Mode:         r.sim.Mode(),
		RecoveryMode: mode,
		MissedFrames: missed,
		ServerTS:     now.UnixMilli(),
	}
	r.sim.PopulateWelcome(&welcome, c.PlayerID, c.Role, needSnapshot)
	c.TrySend(welcome)
	r.dispatchOutbound(postJoin)
	return nil
}

func (r *Room) handleDetach(c *ClientConn) {
	if cur, ok := r.clients[c.PlayerID]; ok && cur == c {
		delete(r.clients, c.PlayerID)
		r.dispatchOutbound(r.sim.OnLeave(c.PlayerID, time.Now()))
	}
}

func (r *Room) dispatchOutbound(items []Outbound) {
	for _, item := range items {
		if item.Delta != nil {
			r.ring.Push(*item.Delta)
		}
		frame := item.Frame
		if frame.RoomID == "" {
			frame.RoomID = r.cfg.RoomID
		}
		if frame.ServerTS == 0 {
			frame.ServerTS = time.Now().UnixMilli()
		}
		switch item.Target {
		case TargetBroadcast:
			if raw, err := json.Marshal(frame); err == nil {
				for _, c := range r.clients {
					c.TrySendRaw(raw)
				}
			}
		case TargetBroadcastExcept:
			if raw, err := json.Marshal(frame); err == nil {
				for pid, c := range r.clients {
					if pid == item.ExcludePlayerID {
						continue
					}
					c.TrySendRaw(raw)
				}
			}
		case TargetPlayer:
			if c := r.clients[item.ToPlayerID]; c != nil {
				c.TrySend(frame)
			}
		}
	}
}

func (r *Room) stepAndBroadcast() {
	t0 := time.Now()
	items := r.sim.Step(t0)
	r.currentTick.Store(int64(r.sim.Tick()))
	r.dispatchOutbound(items)
	if r.cfg.Telemetry != nil {
		r.cfg.Telemetry.RecordRoomTickUS(time.Since(t0).Microseconds())
	}
}

func (r *Room) abortOnStop() {
	if r.sim.Finished() {
		r.finishAndSettle()
		return
	}
	finalFrame, _, _ := r.sim.Finish(r.cfg)
	if finalFrame.RoomID == "" {
		finalFrame.RoomID = r.cfg.RoomID
	}
	if finalFrame.MatchID == "" {
		finalFrame.MatchID = r.cfg.MatchID
	}
	if finalFrame.Reason == "" || finalFrame.Reason == "completed" {
		finalFrame.Reason = "aborted"
	}
	if finalFrame.ServerTS == 0 {
		finalFrame.ServerTS = time.Now().UnixMilli()
	}
	if raw, err := json.Marshal(finalFrame); err == nil {
		for _, c := range r.clients {
			c.TrySendRaw(raw)
		}
	}
}

func (r *Room) finishAndSettle() {
	finalFrame, settlement, shouldSettle := r.sim.Finish(r.cfg)
	if finalFrame.RoomID == "" {
		finalFrame.RoomID = r.cfg.RoomID
	}
	if finalFrame.MatchID == "" {
		finalFrame.MatchID = r.cfg.MatchID
	}
	if finalFrame.ServerTS == 0 {
		finalFrame.ServerTS = time.Now().UnixMilli()
	}
	if raw, err := json.Marshal(finalFrame); err == nil {
		for _, c := range r.clients {
			c.TrySendRaw(raw)
		}
	}
	if shouldSettle && r.cfg.Dispatcher != nil {
		r.cfg.Dispatcher.Submit(settlement)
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
	if r.cfg.OnClosed != nil {
		r.cfg.OnClosed(r.cfg.RoomID)
	}
	close(r.doneCh)
}

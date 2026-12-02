package realtime

import (
	"fmt"
	"sort"
)

const (
	ArenaSize        int32 = 1000
	NormalMaxStep    int32 = 10
	DashMaxStep      int32 = 25
	DashCooldownTick       = 20
	PickupRadiusSq   int32 = 30 * 30
	MaxActiveOrbs          = 5
	DefaultMaxTicks        = 200
)

type PlayerState struct {
	PlayerID      string `json:"player_id"`
	X             int32  `json:"x"`
	Y             int32  `json:"y"`
	Score         int64  `json:"score"`
	DashReadyTick int    `json:"dash_ready_tick"`
	Connected     bool   `json:"connected"`
}

type OrbState struct {
	ID    uint32 `json:"id"`
	X     int32  `json:"x"`
	Y     int32  `json:"y"`
	Value int32  `json:"value"`
}

type TickDeltaView struct {
	Seq     uint64        `json:"seq"`
	Tick    int           `json:"tick"`
	Players []PlayerState `json:"players"`
	Orbs    []OrbState    `json:"orbs"`
}

type PlayerInputCmd struct {
	DX   int32
	DY   int32
	Dash bool
}

// XorShift32 matches rulecore/rng.hpp bit-for-bit for deterministic replay auditing.
func XorShift32(state *uint32) uint32 {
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

func fnv1aHash32(h uint64, v uint32) uint64 {
	for i := 0; i < 4; i++ {
		h ^= uint64((v >> (i * 8)) & 0xff)
		h *= 1099511628211
	}
	return h
}

func packInputAction(dx, dy int32, dash bool) uint32 {
	ux := uint32(uint8(int8(dx)))
	uy := uint32(uint8(int8(dy))) << 8
	var d uint32
	if dash {
		d = 1 << 16
	}
	return ux | uy | d
}

// ArenaState owns authoritative 20Hz simulation state inside a single Room Actor goroutine.
type ArenaState struct {
	Seed             uint32
	RNG              uint32
	Tick             int
	MaxTicks         int
	NextOrbID        uint32
	Players          []PlayerState
	playerIdx        map[string]int
	pendingInputs    map[string]PlayerInputCmd
	Orbs             []OrbState
	StateHash        uint64
	SuspiciousInputs int
	actionLog        []uint32
}

func NewArenaState(seed uint32, playerIDs []string, maxTicks int) *ArenaState {
	if seed == 0 {
		seed = 12345
	}
	if maxTicks <= 0 {
		maxTicks = DefaultMaxTicks
	}
	spawns := [4][2]int32{{150, 150}, {850, 850}, {150, 850}, {850, 150}}
	players := make([]PlayerState, len(playerIDs))
	idxMap := make(map[string]int, len(playerIDs))
	for i, pid := range playerIDs {
		sp := spawns[i%len(spawns)]
		players[i] = PlayerState{PlayerID: pid, X: sp[0], Y: sp[1], Connected: true}
		idxMap[pid] = i
	}
	h := fnv1aHash32(14695981039346656037, seed)
	h = fnv1aHash32(h, uint32(len(players)))
	st := &ArenaState{
		Seed:          seed,
		RNG:           seed,
		MaxTicks:      maxTicks,
		NextOrbID:     1,
		Players:       players,
		playerIdx:     idxMap,
		pendingInputs: make(map[string]PlayerInputCmd, len(players)),
		StateHash:     h,
		actionLog:     []uint32{uint32(len(players))},
	}
	return st
}

func (a *ArenaState) QueueInput(playerID string, cmd PlayerInputCmd) {
	if _, ok := a.playerIdx[playerID]; ok {
		a.pendingInputs[playerID] = cmd
	}
}

func (a *ArenaState) SetConnected(playerID string, connected bool) {
	if idx, ok := a.playerIdx[playerID]; ok {
		a.Players[idx].Connected = connected
	}
}

func (a *ArenaState) StepTick() TickDeltaView {
	if a.Tick%10 == 0 && len(a.Orbs) < MaxActiveOrbs {
		ox := int32(50 + XorShift32(&a.RNG)%901)
		oy := int32(50 + XorShift32(&a.RNG)%901)
		oval := int32(10 + (XorShift32(&a.RNG)%3)*5)
		a.Orbs = append(a.Orbs, OrbState{ID: a.NextOrbID, X: ox, Y: oy, Value: oval})
		a.NextOrbID++
	}

	for i := range a.Players {
		p := &a.Players[i]
		cmd := a.pendingInputs[p.PlayerID]
		dx, dy, dashApplied := a.validateAndClampInput(p, cmd)
		p.X = clampRange(p.X+dx, 0, ArenaSize)
		p.Y = clampRange(p.Y+dy, 0, ArenaSize)
		a.actionLog = append(a.actionLog, packInputAction(dx, dy, dashApplied))
	}
	clear(a.pendingInputs)

	a.resolveOrbPickups()
	a.updateStateHash()
	a.Tick++
	return a.DeltaView(uint64(a.Tick))
}

func (a *ArenaState) validateAndClampInput(p *PlayerState, cmd PlayerInputCmd) (dx, dy int32, dashApplied bool) {
	limit := NormalMaxStep
	if cmd.Dash {
		if p.Connected && a.Tick >= p.DashReadyTick {
			limit = DashMaxStep
			p.DashReadyTick = a.Tick + DashCooldownTick
			dashApplied = true
		} else {
			a.SuspiciousInputs++
		}
	}
	if cmd.DX < -limit || cmd.DX > limit || cmd.DY < -limit || cmd.DY > limit {
		a.SuspiciousInputs++
	}
	return clampRange(cmd.DX, -limit, limit), clampRange(cmd.DY, -limit, limit), dashApplied
}

func (a *ArenaState) resolveOrbPickups() {
	for i := range a.Players {
		p := &a.Players[i]
		for j := 0; j < len(a.Orbs); {
			dx := p.X - a.Orbs[j].X
			dy := p.Y - a.Orbs[j].Y
			if dx*dx+dy*dy <= PickupRadiusSq {
				p.Score += int64(a.Orbs[j].Value)
				a.Orbs = append(a.Orbs[:j], a.Orbs[j+1:]...)
				continue
			}
			j++
		}
	}
}

func (a *ArenaState) updateStateHash() {
	for _, p := range a.Players {
		a.StateHash = fnv1aHash32(a.StateHash, uint32(p.X))
		a.StateHash = fnv1aHash32(a.StateHash, uint32(p.Y))
		a.StateHash = fnv1aHash32(a.StateHash, uint32(p.Score))
	}
	a.StateHash = fnv1aHash32(a.StateHash, a.RNG)
}

func (a *ArenaState) Finished() bool { return a.Tick >= a.MaxTicks }

func (a *ArenaState) DeltaView(seq uint64) TickDeltaView {
	players := make([]PlayerState, len(a.Players))
	copy(players, a.Players)
	orbs := make([]OrbState, len(a.Orbs))
	copy(orbs, a.Orbs)
	return TickDeltaView{Seq: seq, Tick: a.Tick, Players: players, Orbs: orbs}
}

func (a *ArenaState) ActionLog() []uint32 {
	out := make([]uint32, len(a.actionLog))
	copy(out, a.actionLog)
	return out
}

func (a *ArenaState) StateHashHex() string {
	return fmt.Sprintf("%016x", a.StateHash)
}

type RankedPlayer struct {
	PlayerID string `json:"player_id"`
	Score    int64  `json:"score"`
	Rank     int    `json:"rank"`
}

func (a *ArenaState) Results() (winnerID string, ranked []RankedPlayer) {
	ranked = make([]RankedPlayer, len(a.Players))
	for i, p := range a.Players {
		ranked[i] = RankedPlayer{PlayerID: p.PlayerID, Score: p.Score}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].Score > ranked[j].Score
	})
	for i := range ranked {
		ranked[i].Rank = i + 1
	}
	if len(ranked) > 0 {
		winnerID = ranked[0].PlayerID
	}
	return winnerID, ranked
}

func clampRange(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

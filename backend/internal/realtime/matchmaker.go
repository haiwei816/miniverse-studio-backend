package realtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/telemetry"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type MatchmakerConfig struct {
	Registry     *Registry
	Settler      Settler
	Telemetry    *telemetry.Recorder
	TicketSecret []byte
	Redis        *redis.Client
	TickInterval time.Duration
}

type MatchRequest struct {
	GameID       string `json:"-"`
	PlayerID     string `json:"-"`
	Mode         string `json:"mode,omitempty"`
	MinPlayers   int    `json:"min_players,omitempty"`
	MaxPlayers   int    `json:"max_players,omitempty"`
	MaxTicks     int    `json:"max_ticks,omitempty"`
	Seed         uint32 `json:"seed,omitempty"`
	BoardID      string `json:"board_id,omitempty"`
	Season       string `json:"season,omitempty"`
	RewardItem   string `json:"reward_item,omitempty"`
	WinnerReward int64  `json:"winner_reward,omitempty"`
}

type CreateRoomRequest struct {
	GameID       string   `json:"-"`
	CreatorID    string   `json:"-"`
	Players      []string `json:"players,omitempty"`
	MaxTicks     int      `json:"max_ticks,omitempty"`
	Seed         uint32   `json:"seed,omitempty"`
	BoardID      string   `json:"board_id,omitempty"`
	Season       string   `json:"season,omitempty"`
	RewardItem   string   `json:"reward_item,omitempty"`
	WinnerReward int64    `json:"winner_reward,omitempty"`
}

type MatchTicketResponse struct {
	Status        string   `json:"status"`
	QueueID       string   `json:"queue_id,omitempty"`
	QueuedCount   int      `json:"queued_count,omitempty"`
	RequiredCount int      `json:"required_count,omitempty"`
	RoomID        string   `json:"room_id,omitempty"`
	MatchID       string   `json:"match_id,omitempty"`
	InstanceID    string   `json:"instance_id,omitempty"`
	WSPath        string   `json:"ws_path,omitempty"`
	Ticket        string   `json:"ticket,omitempty"`
	Players       []string `json:"players,omitempty"`
	Seed          uint32   `json:"seed,omitempty"`
	MaxTicks      int      `json:"max_ticks,omitempty"`
}

const (
	queueTTL       = 2 * time.Minute
	assignmentTTL  = 2 * time.Minute
	maxAssignments = 4096
)

type queueGroup struct {
	queueID   string
	req       MatchRequest
	players   []string
	createdAt time.Time
}

type assignmentEntry struct {
	gameID    string
	createdAt time.Time
	tickets   map[string]MatchTicketResponse
}

type roomRoster struct {
	gameID   string
	matchID  string
	players  map[string]bool
	roster   []string
	seed     uint32
	maxTicks int
}

// Matchmaker forms 2-4 player matches and issues HMAC-signed RoomTickets for local Room actors.
type Matchmaker struct {
	cfg         MatchmakerConfig
	mu          sync.Mutex
	queues      map[string]*queueGroup
	assignments map[string]assignmentEntry
	rosters     map[string]*roomRoster
	nowFn       func() time.Time
}

func NewMatchmaker(cfg MatchmakerConfig) *Matchmaker {
	return &Matchmaker{
		cfg:         cfg,
		queues:      make(map[string]*queueGroup),
		assignments: make(map[string]assignmentEntry),
		rosters:     make(map[string]*roomRoster),
		nowFn:       time.Now,
	}
}

func (m *Matchmaker) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *Matchmaker) sweepExpiredLocked(now time.Time) {
	for k, grp := range m.queues {
		if now.Sub(grp.createdAt) > queueTTL {
			delete(m.queues, k)
		}
	}
	for qid, entry := range m.assignments {
		if now.Sub(entry.createdAt) > assignmentTTL {
			delete(m.assignments, qid)
		}
	}
	for len(m.assignments) >= maxAssignments {
		var oldestID string
		var oldestT time.Time
		for qid, entry := range m.assignments {
			if oldestID == "" || entry.createdAt.Before(oldestT) {
				oldestID = qid
				oldestT = entry.createdAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(m.assignments, oldestID)
	}
}

func (m *Matchmaker) EnqueueMatch(ctx context.Context, req MatchRequest) (MatchTicketResponse, error) {
	req = normalizeMatchReq(req)
	qKey := req.GameID + ":" + req.Mode
	now := m.now()

	m.mu.Lock()
	m.sweepExpiredLocked(now)
	grp := m.queues[qKey]
	if grp == nil {
		grp = &queueGroup{queueID: newID("mq"), req: req, createdAt: now}
		m.queues[qKey] = grp
	}
	if !containsStr(grp.players, req.PlayerID) {
		grp.players = append(grp.players, req.PlayerID)
	}
	if len(grp.players) < grp.req.MinPlayers {
		resp := MatchTicketResponse{
			Status:        "queued",
			QueueID:       grp.queueID,
			QueuedCount:   len(grp.players),
			RequiredCount: grp.req.MinPlayers,
		}
		m.mu.Unlock()
		return resp, nil
	}

	delete(m.queues, qKey)
	players := append([]string(nil), grp.players...)
	m.mu.Unlock()

	tickets, err := m.launchRoom(ctx, grp.queueID, grp.req, players)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	m.mu.Lock()
	m.sweepExpiredLocked(m.now())
	m.assignments[grp.queueID] = assignmentEntry{
		gameID:    req.GameID,
		createdAt: m.now(),
		tickets:   tickets,
	}
	m.mu.Unlock()
	return tickets[req.PlayerID], nil
}

func (m *Matchmaker) QueueStatus(gameID, queueID, playerID string) (MatchTicketResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepExpiredLocked(m.now())

	if entry, ok := m.assignments[queueID]; ok && entry.gameID == gameID {
		if tkt, found := entry.tickets[playerID]; found {
			return tkt, nil
		}
		return MatchTicketResponse{}, errors.New("player_not_in_match")
	}
	for _, grp := range m.queues {
		if grp.queueID == queueID && grp.req.GameID == gameID {
			if !containsStr(grp.players, playerID) {
				return MatchTicketResponse{}, errors.New("player_not_in_queue")
			}
			return MatchTicketResponse{
				Status:        "queued",
				QueueID:       grp.queueID,
				QueuedCount:   len(grp.players),
				RequiredCount: grp.req.MinPlayers,
			}, nil
		}
	}
	return MatchTicketResponse{}, errors.New("queue_not_found")
}

func (m *Matchmaker) CreateRoom(ctx context.Context, req CreateRoomRequest) (MatchTicketResponse, error) {
	m.mu.Lock()
	m.sweepExpiredLocked(m.now())
	m.mu.Unlock()
	roster := normalizeRoster(req.CreatorID, req.Players)
	mr := normalizeMatchReq(MatchRequest{
		GameID:       req.GameID,
		PlayerID:     req.CreatorID,
		Mode:         "arena-v1",
		MinPlayers:   len(roster),
		MaxPlayers:   len(roster),
		MaxTicks:     req.MaxTicks,
		Seed:         req.Seed,
		BoardID:      req.BoardID,
		Season:       req.Season,
		RewardItem:   req.RewardItem,
		WinnerReward: req.WinnerReward,
	})
	tickets, err := m.launchRoom(ctx, "", mr, roster)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	return tickets[req.CreatorID], nil
}

func (m *Matchmaker) JoinRoom(gameID, roomID, playerID string) (MatchTicketResponse, error) {
	m.mu.Lock()
	meta, ok := m.rosters[roomID]
	m.mu.Unlock()
	if !ok || meta.gameID != gameID {
		return MatchTicketResponse{}, errors.New("room_not_found")
	}
	if !meta.players[playerID] {
		return MatchTicketResponse{}, errors.New("player_not_in_room_roster")
	}
	if _, alive := m.cfg.Registry.GetRoom(roomID); !alive {
		return MatchTicketResponse{}, errors.New("room_closed")
	}
	return m.signPlayerTicket(gameID, roomID, meta.matchID, "", playerID, meta.roster, meta.seed, meta.maxTicks)
}

func (m *Matchmaker) launchRoom(ctx context.Context, queueID string, req MatchRequest, players []string) (map[string]MatchTicketResponse, error) {
	if m.cfg.Registry.State() == StateDraining || m.cfg.Registry.State() == StateShutdown {
		return nil, ErrInstanceDraining
	}
	roomID := newID("rm")
	matchID := newID("mt")
	seed := req.Seed
	if seed == 0 {
		seed = randomSeed()
	}
	maxTicks := req.MaxTicks
	if maxTicks <= 0 {
		maxTicks = DefaultMaxTicks
	}

	rmCfg := RoomConfig{
		RoomID:       roomID,
		MatchID:      matchID,
		GameID:       req.GameID,
		InstanceID:   m.cfg.Registry.InstanceID(),
		BoardID:      req.BoardID,
		Season:       req.Season,
		RewardItem:   req.RewardItem,
		WinnerReward: req.WinnerReward,
		Seed:         seed,
		MaxTicks:     maxTicks,
		TickInterval: m.cfg.TickInterval,
		Players:      players,
		Settler:      m.cfg.Settler,
		Telemetry:    m.cfg.Telemetry,
		OnClosed: func(id string) {
			m.cfg.Registry.UnregisterRoom(id)
			m.mu.Lock()
			delete(m.rosters, id)
			m.mu.Unlock()
		},
	}

	// Register reservation check before launching goroutine, or stop on race with drain.
	rm := NewRoom(rmCfg)
	if err := m.cfg.Registry.RegisterRoom(rm); err != nil {
		rm.Stop()
		return nil, err
	}

	allowed := make(map[string]bool, len(players))
	for _, p := range players {
		allowed[p] = true
	}
	m.mu.Lock()
	m.rosters[roomID] = &roomRoster{
		gameID:   req.GameID,
		matchID:  matchID,
		players:  allowed,
		roster:   players,
		seed:     seed,
		maxTicks: maxTicks,
	}
	m.mu.Unlock()
	m.recordRoomRedis(ctx, req.GameID, roomID, matchID, players)

	out := make(map[string]MatchTicketResponse, len(players))
	for _, pid := range players {
		tkt, err := m.signPlayerTicket(req.GameID, roomID, matchID, queueID, pid, players, seed, maxTicks)
		if err != nil {
			rm.Stop()
			return nil, err
		}
		out[pid] = tkt
	}
	return out, nil
}

func (m *Matchmaker) signPlayerTicket(gameID, roomID, matchID, queueID, playerID string, roster []string, seed uint32, maxTicks int) (MatchTicketResponse, error) {
	rawTicket, err := SignTicket(m.cfg.TicketSecret, RoomTicket{
		RoomID:     roomID,
		MatchID:    matchID,
		GameID:     gameID,
		PlayerID:   playerID,
		InstanceID: m.cfg.Registry.InstanceID(),
		ExpiresAt:  time.Now().Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		return MatchTicketResponse{}, err
	}
	return MatchTicketResponse{
		Status:        "matched",
		QueueID:       queueID,
		RoomID:        roomID,
		MatchID:       matchID,
		InstanceID:    m.cfg.Registry.InstanceID(),
		WSPath:        "/v1/realtime/ws",
		Ticket:        rawTicket,
		Players:       roster,
		Seed:          seed,
		MaxTicks:      maxTicks,
		QueuedCount:   len(roster),
		RequiredCount: len(roster),
	}, nil
}

func (m *Matchmaker) recordRoomRedis(ctx context.Context, gameID, roomID, matchID string, players []string) {
	if m.cfg.Redis == nil {
		return
	}
	raw, err := json.Marshal(map[string]any{
		"room_id":     roomID,
		"match_id":    matchID,
		"game_id":     gameID,
		"instance_id": m.cfg.Registry.InstanceID(),
		"players":     players,
		"created_at":  time.Now().Unix(),
	})
	if err != nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_ = m.cfg.Redis.Set(rCtx, "mv:rt:room:"+roomID, string(raw), 5*time.Minute).Err()
}

func normalizeMatchReq(req MatchRequest) MatchRequest {
	if req.Mode == "" {
		req.Mode = "arena-v1"
	}
	if req.MinPlayers <= 0 {
		req.MinPlayers = 2
	}
	if req.MinPlayers > 4 {
		req.MinPlayers = 4
	}
	if req.MaxPlayers < req.MinPlayers || req.MaxPlayers > 4 {
		req.MaxPlayers = 4
	}
	if req.MaxTicks <= 0 || req.MaxTicks > 2400 {
		if req.MaxTicks <= 0 {
			req.MaxTicks = DefaultMaxTicks
		} else {
			req.MaxTicks = 2400
		}
	}
	if req.BoardID == "" {
		req.BoardID = "arena"
	}
	if req.Season == "" {
		req.Season = "live"
	}
	if req.RewardItem == "" {
		if req.GameID == "card-game" {
			req.RewardItem = "gem"
		} else {
			req.RewardItem = "wood"
		}
	}
	if req.WinnerReward <= 0 {
		req.WinnerReward = 1
	}
	return req
}

func normalizeRoster(creator string, players []string) []string {
	seen := map[string]bool{}
	var out []string
	if creator != "" {
		seen[creator] = true
		out = append(out, creator)
	}
	for _, p := range players {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) >= 4 {
			break
		}
	}
	return out
}

func containsStr(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func randomSeed() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
	if v == 0 {
		return 12345
	}
	return v
}

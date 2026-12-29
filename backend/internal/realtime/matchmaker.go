package realtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	ErrNoRemoteRoomServer  = errors.New("no_available_roomserver")
	ErrUnsupportedRoomMode = errors.New("unsupported_room_mode")
	ErrRoomFull            = errors.New("room_full")
	ErrEmptyRoomRoster     = errors.New("empty_room_roster")
	ErrRoomNotFound        = errors.New("room_not_found")
	ErrRoomClosed          = errors.New("room_closed")
	ErrPlayerNotInRoster   = errors.New("player_not_in_room_roster")
	ErrQueueNotFound       = errors.New("queue_not_found")
	ErrPlayerNotInQueue    = errors.New("player_not_in_queue")
	ErrPlayerNotInMatch    = errors.New("player_not_in_match")
)

type MatchmakerConfig struct {
	Registry       *Registry
	Dispatcher     *SettlementDispatcher
	Telemetry      *telemetry.Recorder
	TicketSecret   []byte
	InternalSecret string
	Allocation     string // local | remote | auto
	HTTPClient     *http.Client
	Redis          *redis.Client
	TickInterval   time.Duration
	Sandbox        bool
}

type MatchRequest struct {
	GameID           string        `json:"-"`
	PlayerID         string        `json:"-"`
	Mode             string        `json:"mode,omitempty"`
	MinPlayers       int           `json:"min_players,omitempty"`
	MaxPlayers       int           `json:"max_players,omitempty"`
	MaxTicks         int           `json:"max_ticks,omitempty"`
	Seed             uint32        `json:"seed,omitempty"`
	HostID           string        `json:"-"`
	HostGraceTimeout time.Duration `json:"-"`
	BoardID          string        `json:"-"`
	Season           string        `json:"-"`
	RewardItem       string        `json:"-"`
	WinnerReward     int64         `json:"-"`
}

type CreateRoomRequest struct {
	GameID           string        `json:"-"`
	CreatorID        string        `json:"-"`
	RoomID           string        `json:"room_id,omitempty"`
	MatchID          string        `json:"match_id,omitempty"`
	Mode             string        `json:"mode,omitempty"`
	HostID           string        `json:"host_id,omitempty"`
	MaxPlayers       int           `json:"max_players,omitempty"`
	Players          []string      `json:"players,omitempty"`
	MaxTicks         int           `json:"max_ticks,omitempty"`
	Seed             uint32        `json:"seed,omitempty"`
	HostGraceTimeout time.Duration `json:"-"`
	BoardID          string        `json:"-"`
	Season           string        `json:"-"`
	RewardItem       string        `json:"-"`
	WinnerReward     int64         `json:"-"`
}

type MatchTicketResponse struct {
	Status        string   `json:"status"`
	QueueID       string   `json:"queue_id,omitempty"`
	QueuedCount   int      `json:"queued_count,omitempty"`
	RequiredCount int      `json:"required_count,omitempty"`
	RoomID        string   `json:"room_id,omitempty"`
	MatchID       string   `json:"match_id,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	Role          string   `json:"role,omitempty"`
	InstanceID    string   `json:"instance_id,omitempty"`
	WSPath        string   `json:"ws_path,omitempty"`
	WSURL         string   `json:"ws_url,omitempty"`
	Ticket        string   `json:"ticket,omitempty"`
	Players       []string `json:"players,omitempty"`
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
	room        *Room
	gameID      string
	matchID     string
	mode        string
	hostID      string
	maxPlayers  int
	instanceID  string
	publicWSURL string
	players     map[string]bool
	roster      []string
	seed        uint32
	maxTicks    int
}

func matchQueueKey(gameID, mode string, minPlayers, maxPlayers int) string {
	if maxPlayers > 0 {
		return fmt.Sprintf("%s:%s:%d:%d", gameID, mode, minPlayers, maxPlayers)
	}
	if minPlayers > 0 {
		return fmt.Sprintf("%s:%s:%d", gameID, mode, minPlayers)
	}
	return gameID + ":" + mode
}

// Matchmaker forms 2-4 player matches and issues HMAC-signed RoomTickets for local Room actors.
type Matchmaker struct {
	cfg         MatchmakerConfig
	store       *redisMatchQueueStore
	mu          sync.Mutex
	queues      map[string]*queueGroup
	assignments map[string]assignmentEntry
	rosters     map[string]*roomRoster
	nowFn       func() time.Time
}

func NewMatchmaker(cfg MatchmakerConfig) *Matchmaker {
	return &Matchmaker{
		cfg:         cfg,
		store:       newRedisMatchQueueStore(cfg.Redis),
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
	mode, err := normalizeRoomMode(req.Mode)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	req.Mode = mode
	req = normalizeMatchReq(req, m.cfg.Sandbox)
	qKey := matchQueueKey(req.GameID, req.Mode, req.MinPlayers, req.MaxPlayers)
	now := m.now()

	if m.store != nil {
		outcome, err := m.store.Enqueue(ctx, qKey, req, newID("mq"), now)
		if err != nil {
			return MatchTicketResponse{}, err
		}
		if !outcome.Matched {
			if err := m.store.SaveQueuePointer(ctx, outcome.QueueID, req.GameID, req.Mode, outcome.RequiredCount, req.MaxPlayers); err != nil {
				return MatchTicketResponse{}, err
			}
			return MatchTicketResponse{
				Status:        "queued",
				QueueID:       outcome.QueueID,
				QueuedCount:   outcome.QueuedCount,
				RequiredCount: outcome.RequiredCount,
			}, nil
		}
		if outcome.NextQueueID != "" {
			if err := m.store.SaveQueuePointer(ctx, outcome.NextQueueID, req.GameID, req.Mode, outcome.Req.MinPlayers, outcome.Req.MaxPlayers); err != nil {
				_ = m.store.Rollback(ctx, qKey, outcome.QueueID, outcome.Req, outcome.Players, now)
				return MatchTicketResponse{}, err
			}
		}
		tickets, err := m.launchRoom(ctx, outcome.QueueID, outcome.Req, outcome.Players)
		if err != nil {
			_ = m.store.Rollback(ctx, qKey, outcome.QueueID, outcome.Req, outcome.Players, now)
			return MatchTicketResponse{}, err
		}
		if err := m.store.SaveAssignment(ctx, qKey, outcome.QueueID, req.GameID, m.now(), tickets); err != nil {
			m.cleanupLaunchedTickets(ctx, tickets)
			_ = m.store.Rollback(ctx, qKey, outcome.QueueID, outcome.Req, outcome.Players, now)
			return MatchTicketResponse{}, err
		}
		if tkt, ok := tickets[req.PlayerID]; ok {
			return tkt, nil
		}
		return m.QueueStatusContext(ctx, req.GameID, outcome.QueueID, req.PlayerID)
	}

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
	savedGrp := *grp
	m.mu.Unlock()

	tickets, err := m.launchRoom(ctx, grp.queueID, grp.req, players)
	if err != nil {
		m.mu.Lock()
		if cur, exists := m.queues[qKey]; !exists || cur == nil {
			restored := savedGrp
			restored.players = players
			m.queues[qKey] = &restored
		} else {
			merged := make([]string, 0, len(players)+len(cur.players))
			seen := make(map[string]struct{}, len(players)+len(cur.players))
			for _, pid := range players {
				if _, dup := seen[pid]; !dup {
					seen[pid] = struct{}{}
					merged = append(merged, pid)
				}
			}
			for _, pid := range cur.players {
				if _, dup := seen[pid]; !dup {
					seen[pid] = struct{}{}
					merged = append(merged, pid)
				}
			}
			cur.players = merged
		}
		m.mu.Unlock()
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
	return m.QueueStatusContext(context.Background(), gameID, queueID, playerID)
}

func (m *Matchmaker) QueueStatusContext(ctx context.Context, gameID, queueID, playerID string) (MatchTicketResponse, error) {
	if m.store != nil {
		return m.store.QueueStatus(ctx, gameID, queueID, playerID, m.now())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepExpiredLocked(m.now())

	if entry, ok := m.assignments[queueID]; ok && entry.gameID == gameID {
		if tkt, found := entry.tickets[playerID]; found {
			return tkt, nil
		}
		return MatchTicketResponse{}, ErrPlayerNotInMatch
	}
	for _, grp := range m.queues {
		if grp.queueID == queueID && grp.req.GameID == gameID {
			if !containsStr(grp.players, playerID) {
				return MatchTicketResponse{}, ErrPlayerNotInQueue
			}
			return MatchTicketResponse{
				Status:        "queued",
				QueueID:       grp.queueID,
				QueuedCount:   len(grp.players),
				RequiredCount: grp.req.MinPlayers,
			}, nil
		}
	}
	return MatchTicketResponse{}, ErrQueueNotFound
}

func (m *Matchmaker) CreateRoom(ctx context.Context, req CreateRoomRequest) (MatchTicketResponse, error) {
	req.RoomID = ""
	req.MatchID = ""
	mode, err := normalizeRoomMode(req.Mode)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	if !m.cfg.Sandbox {
		req.Players = nil
	}
	m.mu.Lock()
	m.sweepExpiredLocked(m.now())
	m.mu.Unlock()
	roster := normalizeRoster(req.CreatorID, req.Players)
	if len(roster) == 0 {
		return MatchTicketResponse{}, ErrEmptyRoomRoster
	}
	minPlayers := len(roster)
	maxPlayers := len(roster)
	hostID := ""
	if mode == ModeRelayV1 {
		hostID = req.CreatorID
		maxPlayers = req.MaxPlayers
		if maxPlayers <= 0 {
			maxPlayers = 4
		} else if maxPlayers > 4 {
			maxPlayers = 4
		}
		if maxPlayers < len(roster) {
			maxPlayers = len(roster)
		}
	}
	mr := normalizeMatchReq(MatchRequest{
		GameID:           req.GameID,
		PlayerID:         req.CreatorID,
		Mode:             mode,
		MinPlayers:       minPlayers,
		MaxPlayers:       maxPlayers,
		MaxTicks:         req.MaxTicks,
		Seed:             req.Seed,
		HostID:           hostID,
		HostGraceTimeout: req.HostGraceTimeout,
	}, m.cfg.Sandbox)
	tickets, err := m.launchRoom(ctx, "", mr, roster)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	return tickets[req.CreatorID], nil
}

// CreateInternalRoom allocates a local room using pre-assigned IDs from the API allocator.
func (m *Matchmaker) CreateInternalRoom(ctx context.Context, req CreateRoomRequest) (MatchTicketResponse, error) {
	mode, err := normalizeRoomMode(req.Mode)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	roster := normalizeRoster(req.CreatorID, req.Players)
	if len(roster) == 0 {
		return MatchTicketResponse{}, ErrEmptyRoomRoster
	}
	minPlayers := len(roster)
	maxPlayers := len(roster)
	hostID := strings.TrimSpace(req.HostID)
	if mode == ModeRelayV1 {
		if hostID == "" && len(roster) > 0 {
			hostID = roster[0]
		}
		maxPlayers = req.MaxPlayers
		if maxPlayers <= 0 {
			maxPlayers = 4
		} else if maxPlayers > 4 {
			maxPlayers = 4
		}
		if maxPlayers < len(roster) {
			maxPlayers = len(roster)
		}
	}
	mr := normalizeMatchReq(MatchRequest{
		GameID:           req.GameID,
		PlayerID:         req.CreatorID,
		Mode:             mode,
		MinPlayers:       minPlayers,
		MaxPlayers:       maxPlayers,
		MaxTicks:         req.MaxTicks,
		Seed:             req.Seed,
		HostID:           hostID,
		HostGraceTimeout: req.HostGraceTimeout,
	}, true)
	tickets, err := m.launchRoomWithIDs(ctx, "", req.RoomID, req.MatchID, mr, roster, true)
	if err != nil {
		return MatchTicketResponse{}, err
	}
	return tickets[roster[0]], nil
}

func (m *Matchmaker) JoinRoom(gameID, roomID, playerID string) (MatchTicketResponse, error) {
	return m.JoinRoomContext(context.Background(), gameID, roomID, playerID)
}

func (m *Matchmaker) JoinRoomContext(ctx context.Context, gameID, roomID, playerID string) (MatchTicketResponse, error) {
	if m.store != nil {
		remoteMeta, found, err := m.store.GetRoster(ctx, roomID)
		if err != nil {
			return MatchTicketResponse{}, err
		}
		if !found || remoteMeta == nil || remoteMeta.gameID != gameID {
			return MatchTicketResponse{}, ErrRoomNotFound
		}
		if err := m.ensureRoomAlive(ctx, gameID, roomID, remoteMeta.instanceID); err != nil {
			return MatchTicketResponse{}, err
		}
		updated, err := m.store.JoinRoster(ctx, roomID, gameID, playerID)
		if err != nil {
			return MatchTicketResponse{}, err
		}
		m.mu.Lock()
		if existing, exists := m.rosters[roomID]; exists && existing != nil && existing.room != nil {
			updated.room = existing.room
		}
		m.rosters[roomID] = cloneRoomRoster(updated)
		m.mu.Unlock()

		mode := updated.mode
		if mode == "" {
			mode = ModeArenaV1
		}
		instID := updated.instanceID
		if instID == "" {
			instID = m.cfg.Registry.InstanceID()
		}
		role := roleForPlayer(mode, updated.hostID, playerID)
		return m.signPlayerTicket(gameID, roomID, updated.matchID, "", playerID, updated.roster, updated.maxTicks, instID, updated.publicWSURL, mode, role)
	}

	m.mu.Lock()
	meta, ok := m.rosters[roomID]
	if !ok || meta == nil || meta.gameID != gameID {
		m.mu.Unlock()
		return MatchTicketResponse{}, ErrRoomNotFound
	}
	instID := meta.instanceID
	m.mu.Unlock()

	if err := m.ensureRoomAlive(ctx, gameID, roomID, instID); err != nil {
		return MatchTicketResponse{}, err
	}

	m.mu.Lock()
	meta, ok = m.rosters[roomID]
	if !ok || meta == nil || meta.gameID != gameID {
		m.mu.Unlock()
		return MatchTicketResponse{}, ErrRoomNotFound
	}
	mode := meta.mode
	if mode == "" {
		mode = ModeArenaV1
	}
	hostID := meta.hostID
	if !meta.players[playerID] {
		if mode != ModeRelayV1 {
			m.mu.Unlock()
			return MatchTicketResponse{}, ErrPlayerNotInRoster
		}
		maxP := meta.maxPlayers
		if maxP <= 0 {
			maxP = 4
		}
		if len(meta.roster) >= maxP {
			m.mu.Unlock()
			return MatchTicketResponse{}, ErrRoomFull
		}
		meta.players[playerID] = true
		meta.roster = append(meta.roster, playerID)
	}
	matchID := meta.matchID
	instID = meta.instanceID
	if instID == "" {
		instID = m.cfg.Registry.InstanceID()
	}
	publicWSURL := meta.publicWSURL
	maxTicks := meta.maxTicks
	rosterCopy := append([]string(nil), meta.roster...)
	m.mu.Unlock()

	role := roleForPlayer(mode, hostID, playerID)
	return m.signPlayerTicket(gameID, roomID, matchID, "", playerID, rosterCopy, maxTicks, instID, publicWSURL, mode, role)
}

func (m *Matchmaker) ensureRoomAlive(ctx context.Context, gameID, roomID, instID string) error {
	selfID := m.cfg.Registry.InstanceID()
	if instID == "" || instID == selfID {
		rm, alive := m.cfg.Registry.GetRoom(roomID)
		if !alive || (gameID != "" && rm.cfg.GameID != gameID) {
			return ErrRoomClosed
		}
		return nil
	}
	inst, ok := m.cfg.Registry.GetInstance(ctx, instID)
	if !ok || inst.State == StateShutdown {
		return ErrRoomClosed
	}
	if strings.TrimSpace(inst.InternalURL) != "" {
		alive, checked := m.checkRemoteRoomAlive(ctx, inst.InternalURL, gameID, roomID)
		if checked && !alive {
			return ErrRoomClosed
		}
	}
	return nil
}

func (m *Matchmaker) checkRemoteRoomAlive(ctx context.Context, internalURL, gameID, roomID string) (alive bool, checked bool) {
	rCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	endpoint := strings.TrimRight(internalURL, "/") + "/internal/realtime/rooms/" + roomID
	if gameID != "" {
		endpoint += "?game_id=" + gameID
	}
	req, err := http.NewRequestWithContext(rCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, false
	}
	if m.cfg.InternalSecret != "" {
		req.Header.Set("X-Internal-Secret", m.cfg.InternalSecret)
	}
	client := m.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, true
	}
	if resp.StatusCode == http.StatusOK {
		return true, true
	}
	return false, false
}

func (m *Matchmaker) cleanupLaunchedTickets(ctx context.Context, tickets map[string]MatchTicketResponse) {
	var roomID, instID string
	for _, t := range tickets {
		roomID = t.RoomID
		instID = t.InstanceID
		break
	}
	if roomID == "" {
		return
	}
	m.cleanupRoomByID(ctx, roomID, instID)
}

func (m *Matchmaker) cleanupRoomByID(ctx context.Context, roomID, instID string) {
	if roomID == "" {
		return
	}
	if instID == "" || instID == m.cfg.Registry.InstanceID() {
		if rm, ok := m.cfg.Registry.GetRoom(roomID); ok {
			rm.Stop()
		}
	} else if inst, ok := m.cfg.Registry.GetInstance(ctx, instID); ok && strings.TrimSpace(inst.InternalURL) != "" {
		m.stopRemoteRoom(ctx, inst.InternalURL, roomID)
	}
	m.mu.Lock()
	delete(m.rosters, roomID)
	m.mu.Unlock()
	if m.store != nil {
		m.store.DeleteRoster(roomID)
	}
	m.deleteRoomRedis(roomID)
}

func (m *Matchmaker) stopRemoteRoom(ctx context.Context, internalURL, roomID string) {
	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rCtx, http.MethodDelete, strings.TrimRight(internalURL, "/")+"/internal/realtime/rooms/"+roomID, nil)
	if err != nil {
		return
	}
	if m.cfg.InternalSecret != "" {
		req.Header.Set("X-Internal-Secret", m.cfg.InternalSecret)
	}
	client := m.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

func (m *Matchmaker) launchRoom(ctx context.Context, queueID string, req MatchRequest, players []string) (map[string]MatchTicketResponse, error) {
	return m.launchRoomWithIDs(ctx, queueID, "", "", req, players, false)
}

func (m *Matchmaker) launchRoomWithIDs(ctx context.Context, queueID, roomID, matchID string, req MatchRequest, players []string, forceLocal bool) (map[string]MatchTicketResponse, error) {
	if m.cfg.Registry.State() == StateDraining || m.cfg.Registry.State() == StateShutdown {
		return nil, ErrInstanceDraining
	}
	if strings.TrimSpace(roomID) == "" {
		roomID = newID("rm")
	}
	if strings.TrimSpace(matchID) == "" {
		matchID = newID("mt")
	}
	seed := req.Seed
	if seed == 0 {
		seed = randomSeed()
	}
	mode := req.Mode
	if mode == "" {
		mode = ModeArenaV1
	}
	hostID := req.HostID
	maxPlayers := req.MaxPlayers
	if mode == ModeRelayV1 {
		if hostID == "" && len(players) > 0 {
			hostID = players[0]
		}
		if maxPlayers <= 0 {
			maxPlayers = 4
		} else if maxPlayers > 4 {
			maxPlayers = 4
		}
		if maxPlayers < len(players) {
			maxPlayers = len(players)
		}
	}
	maxTicks := req.MaxTicks
	if mode == ModeRelayV1 {
		maxTicks = 0
	} else {
		if maxTicks <= 0 {
			maxTicks = DefaultMaxTicks
		}
		if maxTicks < MinArenaTicks {
			maxTicks = MinArenaTicks
		} else if maxTicks > MaxArenaTicks {
			maxTicks = MaxArenaTicks
		}
	}

	if !forceLocal {
		allocMode := strings.ToLower(strings.TrimSpace(m.cfg.Allocation))
		if allocMode == "remote" || allocMode == "auto" {
			target, ok := PickInstance(ctx, m.cfg.Registry, m.cfg.Registry.InstanceID())
			if ok {
				tickets, err := m.allocateRemote(ctx, queueID, req, players, target, roomID, matchID, seed, maxTicks, hostID, maxPlayers)
				if err == nil {
					return tickets, nil
				}
				if allocMode == "remote" {
					return nil, fmt.Errorf("%w: %v", ErrNoRemoteRoomServer, err)
				}
			} else if allocMode == "remote" {
				return nil, ErrNoRemoteRoomServer
			}
		}
	}

	var rm *Room
	rmCfg := RoomConfig{
		RoomID:           roomID,
		MatchID:          matchID,
		GameID:           req.GameID,
		InstanceID:       m.cfg.Registry.InstanceID(),
		Mode:             mode,
		HostID:           hostID,
		HostGraceTimeout: req.HostGraceTimeout,
		BoardID:          req.BoardID,
		Season:           req.Season,
		RewardItem:       req.RewardItem,
		WinnerReward:     req.WinnerReward,
		Seed:             seed,
		MaxTicks:         maxTicks,
		TickInterval:     m.cfg.TickInterval,
		Players:          players,
		Dispatcher:       m.cfg.Dispatcher,
		Telemetry:        m.cfg.Telemetry,
		OnClosed: func(id string) {
			if !m.cfg.Registry.UnregisterRoomIfMatch(id, rm) {
				return
			}
			m.mu.Lock()
			if cur, exists := m.rosters[id]; exists && (cur == nil || cur.room == nil || cur.room == rm) {
				delete(m.rosters, id)
			}
			m.mu.Unlock()
			if m.store != nil {
				m.store.DeleteRoster(id)
			}
			m.deleteRoomRedis(id)
		},
	}

	// Register reservation check before launching goroutine, or stop on race with drain.
	rm = NewRoom(rmCfg)
	if err := m.cfg.Registry.RegisterRoom(rm); err != nil {
		rm.Stop()
		return nil, err
	}

	allowed := make(map[string]bool, len(players))
	for _, p := range players {
		allowed[p] = true
	}
	publicWSURL := m.cfg.Registry.PublicWSURL()
	m.mu.Lock()
	rosterMeta := &roomRoster{
		room:        rm,
		gameID:      req.GameID,
		matchID:     matchID,
		mode:        mode,
		hostID:      hostID,
		maxPlayers:  maxPlayers,
		instanceID:  m.cfg.Registry.InstanceID(),
		publicWSURL: publicWSURL,
		players:     allowed,
		roster:      players,
		seed:        seed,
		maxTicks:    maxTicks,
	}
	m.rosters[roomID] = rosterMeta
	rosterSave := cloneRoomRoster(rosterMeta)
	m.mu.Unlock()
	if m.store != nil {
		if err := m.store.SaveRoster(ctx, roomID, rosterSave); err != nil {
			rm.Stop()
			return nil, err
		}
	}
	m.recordRoomRedis(ctx, req.GameID, roomID, matchID, players, m.cfg.Registry.InstanceID())

	out := make(map[string]MatchTicketResponse, len(players))
	for _, pid := range players {
		role := roleForPlayer(mode, hostID, pid)
		tkt, err := m.signPlayerTicket(req.GameID, roomID, matchID, queueID, pid, players, maxTicks, m.cfg.Registry.InstanceID(), publicWSURL, mode, role)
		if err != nil {
			rm.Stop()
			return nil, err
		}
		out[pid] = tkt
	}
	return out, nil
}

func (m *Matchmaker) allocateRemote(ctx context.Context, queueID string, req MatchRequest, players []string, target InstanceInfo, roomID, matchID string, seed uint32, maxTicks int, hostID string, maxPlayers int) (map[string]MatchTicketResponse, error) {
	mode := req.Mode
	if mode == "" {
		mode = ModeArenaV1
	}
	payload, err := json.Marshal(CreateRoomRequest{
		RoomID:     roomID,
		MatchID:    matchID,
		Mode:       mode,
		HostID:     hostID,
		MaxPlayers: maxPlayers,
		Players:    players,
		MaxTicks:   maxTicks,
		Seed:       seed,
	})
	if err != nil {
		return nil, err
	}
	rCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(rCtx, http.MethodPost, strings.TrimRight(target.InternalURL, "/")+"/internal/realtime/rooms?game_id="+req.GameID, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if m.cfg.InternalSecret != "" {
		httpReq.Header.Set("X-Internal-Secret", m.cfg.InternalSecret)
	}
	client := m.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("remote_room_create_status_%d", resp.StatusCode)
	}

	allowed := make(map[string]bool, len(players))
	for _, p := range players {
		allowed[p] = true
	}
	m.mu.Lock()
	rosterMeta := &roomRoster{
		gameID:      req.GameID,
		matchID:     matchID,
		mode:        mode,
		hostID:      hostID,
		maxPlayers:  maxPlayers,
		instanceID:  target.InstanceID,
		publicWSURL: target.PublicWSURL,
		players:     allowed,
		roster:      players,
		seed:        seed,
		maxTicks:    maxTicks,
	}
	m.rosters[roomID] = rosterMeta
	rosterSave := cloneRoomRoster(rosterMeta)
	m.mu.Unlock()
	if m.store != nil {
		if err := m.store.SaveRoster(ctx, roomID, rosterSave); err != nil {
			m.cleanupRoomByID(ctx, roomID, target.InstanceID)
			return nil, err
		}
	}
	m.recordRoomRedis(ctx, req.GameID, roomID, matchID, players, target.InstanceID)

	out := make(map[string]MatchTicketResponse, len(players))
	for _, pid := range players {
		role := roleForPlayer(mode, hostID, pid)
		tkt, err := m.signPlayerTicket(req.GameID, roomID, matchID, queueID, pid, players, maxTicks, target.InstanceID, target.PublicWSURL, mode, role)
		if err != nil {
			m.cleanupRoomByID(ctx, roomID, target.InstanceID)
			return nil, err
		}
		out[pid] = tkt
	}
	return out, nil
}

func (m *Matchmaker) signPlayerTicket(gameID, roomID, matchID, queueID, playerID string, roster []string, maxTicks int, instanceID, wsURL, mode, role string) (MatchTicketResponse, error) {
	if mode == "" {
		mode = ModeArenaV1
	}
	ticketTTL := 15 * time.Minute
	if mode == ModeRelayV1 {
		ticketTTL = 35 * time.Minute
	}
	rawTicket, err := SignTicket(m.cfg.TicketSecret, RoomTicket{
		RoomID:     roomID,
		MatchID:    matchID,
		GameID:     gameID,
		PlayerID:   playerID,
		InstanceID: instanceID,
		Mode:       mode,
		Role:       role,
		ExpiresAt:  time.Now().Add(ticketTTL).Unix(),
	})
	if err != nil {
		return MatchTicketResponse{}, err
	}
	return MatchTicketResponse{
		Status:        "matched",
		QueueID:       queueID,
		RoomID:        roomID,
		MatchID:       matchID,
		Mode:          mode,
		Role:          role,
		InstanceID:    instanceID,
		WSPath:        "/v1/realtime/ws",
		WSURL:         wsURL,
		Ticket:        rawTicket,
		Players:       roster,
		MaxTicks:      maxTicks,
		QueuedCount:   len(roster),
		RequiredCount: len(roster),
	}, nil
}

func (m *Matchmaker) recordRoomRedis(ctx context.Context, gameID, roomID, matchID string, players []string, instanceID string) {
	if m.cfg.Redis == nil {
		return
	}
	raw, err := json.Marshal(map[string]any{
		"room_id":     roomID,
		"match_id":    matchID,
		"game_id":     gameID,
		"instance_id": instanceID,
		"players":     players,
		"created_at":  time.Now().Unix(),
	})
	if err != nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_ = m.cfg.Redis.Set(rCtx, "mv:rt:room:"+roomID, string(raw), rosterRedisTTL).Err()
}

func (m *Matchmaker) deleteRoomRedis(roomID string) {
	if m.cfg.Redis == nil || roomID == "" {
		return
	}
	rCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = m.cfg.Redis.Del(rCtx, "mv:rt:room:"+roomID).Err()
}

func normalizeRoomMode(raw string) (string, error) {
	mode := strings.TrimSpace(raw)
	if mode == "" {
		return ModeArenaV1, nil
	}
	if mode == ModeArenaV1 || mode == ModeRelayV1 {
		return mode, nil
	}
	return "", ErrUnsupportedRoomMode
}

func roleForPlayer(mode, hostID, playerID string) string {
	if mode != ModeRelayV1 {
		return ""
	}
	if hostID != "" && playerID == hostID {
		return RoleHost
	}
	return RolePeer
}

func cloneRoomRoster(src *roomRoster) *roomRoster {
	if src == nil {
		return nil
	}
	players := make(map[string]bool, len(src.players))
	for k, v := range src.players {
		players[k] = v
	}
	roster := make([]string, len(src.roster))
	copy(roster, src.roster)
	return &roomRoster{
		room:        src.room,
		gameID:      src.gameID,
		matchID:     src.matchID,
		mode:        src.mode,
		hostID:      src.hostID,
		maxPlayers:  src.maxPlayers,
		instanceID:  src.instanceID,
		publicWSURL: src.publicWSURL,
		players:     players,
		roster:      roster,
		seed:        src.seed,
		maxTicks:    src.maxTicks,
	}
}

func normalizeMatchReq(req MatchRequest, sandbox bool) MatchRequest {
	if req.Mode == "" {
		req.Mode = ModeArenaV1
	}
	if req.Mode == ModeRelayV1 {
		if req.MinPlayers <= 0 {
			req.MinPlayers = 1
		}
		if req.MaxPlayers <= 0 || req.MaxPlayers > 4 {
			req.MaxPlayers = 4
		}
		req.MaxTicks = 0
		if !sandbox {
			req.Seed = 0
		}
		policy := DefaultRewardPolicy(req.GameID)
		req.BoardID = policy.BoardID
		req.Season = policy.Season
		req.RewardItem = policy.RewardItem
		req.WinnerReward = policy.WinnerReward
		return req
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
	if !sandbox {
		req.Seed = 0
		req.MaxTicks = DefaultMaxTicks
	} else {
		if req.MaxTicks <= 0 {
			req.MaxTicks = DefaultMaxTicks
		} else if req.MaxTicks < MinArenaTicks {
			req.MaxTicks = MinArenaTicks
		} else if req.MaxTicks > MaxArenaTicks {
			req.MaxTicks = MaxArenaTicks
		}
	}
	policy := DefaultRewardPolicy(req.GameID)
	req.BoardID = policy.BoardID
	req.Season = policy.Season
	req.RewardItem = policy.RewardItem
	req.WinnerReward = policy.WinnerReward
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

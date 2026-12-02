package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/telemetry"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type InstanceState string

const (
	StateReady    InstanceState = "Ready"
	StateRunning  InstanceState = "Running"
	StateDraining InstanceState = "Draining"
	StateShutdown InstanceState = "Shutdown"

	heartbeatInterval = 5 * time.Second
	heartbeatTTL      = 15 * time.Second
)

var ErrInstanceDraining = errors.New("instance_draining")

type InstanceInfo struct {
	InstanceID  string        `json:"instance_id"`
	State       InstanceState `json:"state"`
	ActiveRooms int           `json:"active_rooms"`
	InternalURL string        `json:"internal_url,omitempty"`
	PublicWSURL string        `json:"public_ws_url,omitempty"`
	UpdatedAt   int64         `json:"updated_at"`
}

// Registry tracks active Room actors on this node and manages graceful drain lifecycle.
//
// Concurrency invariants:
//   - mu guards state and the rooms map; never held while waiting on channel/ticker I/O.
//   - drainedCh is closed once when state is Draining/Shutdown and len(rooms) reaches 0.
type Registry struct {
	mu          sync.RWMutex
	instanceID  string
	internalURL string
	publicWSURL string
	state       InstanceState
	rooms       map[string]*Room
	redis       *redis.Client
	tel         *telemetry.Recorder
	stopHBOnce  sync.Once
	stopHBCh    chan struct{}
	hbDoneCh    chan struct{}
	drainedOnce sync.Once
	drainedCh   chan struct{}
	drainWG     sync.WaitGroup
}

// SetEndpoints configures advertised internal HTTP and public WebSocket URLs and refreshes heartbeat.
func (r *Registry) SetEndpoints(internalURL, publicWSURL string) {
	r.mu.Lock()
	r.internalURL = strings.TrimRight(strings.TrimSpace(internalURL), "/")
	r.publicWSURL = strings.TrimSpace(publicWSURL)
	r.mu.Unlock()
	r.writeHeartbeat(context.Background())
}

// ListInstances returns all known instances from Redis heartbeats (or self when Redis is unset).
func (r *Registry) ListInstances(ctx context.Context) []InstanceInfo {
	r.mu.RLock()
	st := r.state
	rooms := len(r.rooms)
	r.mu.RUnlock()
	return r.listInstances(ctx, st, rooms)
}

// GetInstance returns metadata for instanceID from local state or Redis heartbeat.
func (r *Registry) GetInstance(ctx context.Context, instanceID string) (InstanceInfo, bool) {
	target := strings.TrimSpace(instanceID)
	if target == "" || target == r.instanceID {
		r.mu.RLock()
		info := InstanceInfo{
			InstanceID:  r.instanceID,
			State:       r.state,
			ActiveRooms: len(r.rooms),
			InternalURL: r.internalURL,
			PublicWSURL: r.publicWSURL,
			UpdatedAt:   time.Now().Unix(),
		}
		r.mu.RUnlock()
		return info, true
	}
	if r.redis == nil {
		return InstanceInfo{}, false
	}
	rCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	raw, err := r.redis.Get(rCtx, "mv:rt:inst:"+target).Result()
	if err != nil {
		return InstanceInfo{}, false
	}
	var info InstanceInfo
	if json.Unmarshal([]byte(raw), &info) != nil || info.InstanceID == "" {
		return InstanceInfo{}, false
	}
	return info, true
}

func NewRegistry(instanceID string, rdb *redis.Client, tel *telemetry.Recorder) *Registry {
	if instanceID == "" {
		instanceID = "rt-local-1"
	}
	reg := &Registry{
		instanceID: instanceID,
		state:      StateRunning,
		rooms:      make(map[string]*Room),
		redis:      rdb,
		tel:        tel,
		stopHBCh:   make(chan struct{}),
		hbDoneCh:   make(chan struct{}),
		drainedCh:  make(chan struct{}),
	}
	reg.writeHeartbeat(context.Background())
	go reg.heartbeatLoop()
	return reg
}

func (r *Registry) InstanceID() string { return r.instanceID }

func (r *Registry) State() InstanceState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state
}

func (r *Registry) ActiveRoomCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.rooms)
}

func (r *Registry) RegisterRoom(room *Room) error {
	r.mu.Lock()
	if r.state == StateDraining || r.state == StateShutdown {
		r.mu.Unlock()
		return ErrInstanceDraining
	}
	r.rooms[room.cfg.RoomID] = room
	r.mu.Unlock()
	return nil
}

func (r *Registry) UnregisterRoom(roomID string) {
	r.mu.Lock()
	delete(r.rooms, roomID)
	emptyDraining := (r.state == StateDraining || r.state == StateShutdown) && len(r.rooms) == 0
	r.mu.Unlock()
	if emptyDraining {
		r.signalDrained()
	}
}

func (r *Registry) GetRoom(roomID string) (*Room, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rm, ok := r.rooms[roomID]
	return rm, ok
}

func (r *Registry) BeginDrain(ctx context.Context) error {
	r.mu.Lock()
	if r.state != StateShutdown {
		r.state = StateDraining
	}
	empty := len(r.rooms) == 0
	r.mu.Unlock()

	r.writeHeartbeat(ctx)
	if empty {
		r.signalDrained()
	}

	select {
	case <-r.drainedCh:
	case <-ctx.Done():
		r.forceStopRemaining()
		r.setState(StateShutdown)
		return ctx.Err()
	}
	r.setState(StateShutdown)
	return nil
}

// StartDrain transitions the node into Draining synchronously and waits asynchronously for rooms to finish.
func (r *Registry) StartDrain(timeout time.Duration) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	r.mu.Lock()
	if r.state != StateShutdown {
		r.state = StateDraining
	}
	empty := len(r.rooms) == 0
	r.mu.Unlock()

	r.writeHeartbeat(context.Background())
	if empty {
		r.signalDrained()
		r.setState(StateShutdown)
		return
	}
	r.drainWG.Add(1)
	go func() {
		defer r.drainWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_ = r.BeginDrain(ctx)
	}()
}

// Resume returns a Draining or Shutdown node back to Running so it can accept new rooms again.
func (r *Registry) Resume() {
	r.drainWG.Wait()
	r.mu.Lock()
	r.state = StateRunning
	r.drainedCh = make(chan struct{})
	r.drainedOnce = sync.Once{}
	r.mu.Unlock()
	r.writeHeartbeat(context.Background())
}

func (r *Registry) Close() {
	r.stopHBOnce.Do(func() {
		close(r.stopHBCh)
	})
	<-r.hbDoneCh
	r.forceStopRemaining()
	r.setState(StateShutdown)
	r.signalDrained()
	r.drainWG.Wait()
}

func (r *Registry) Snapshot(ctx context.Context, gameID string) map[string]any {
	r.mu.RLock()
	state := r.state
	totalLocal := len(r.rooms)
	localRooms := make([]map[string]any, 0, totalLocal)
	for _, rm := range r.rooms {
		if gameID != "" && rm.cfg.GameID != gameID {
			continue
		}
		localRooms = append(localRooms, rm.StatusSnapshot())
	}
	r.mu.RUnlock()

	sort.Slice(localRooms, func(i, j int) bool {
		return localRooms[i]["room_id"].(string) < localRooms[j]["room_id"].(string)
	})
	instances := r.listInstances(ctx, state, totalLocal)
	var metrics telemetry.Snapshot
	if r.tel != nil {
		metrics = r.tel.Snapshot(nil, 0, "")
	}
	return map[string]any{
		"instance_id": r.instanceID,
		"state":       string(state),
		"instances":   instances,
		"rooms":       localRooms,
		"metrics": map[string]any{
			"ws_connections_active":  metrics.WSConnectionsActive,
			"rooms_active":           metrics.RoomsActive,
			"room_tick_p50_us":       metrics.RoomTickP50US,
			"room_tick_p99_us":       metrics.RoomTickP99US,
			"room_tick_max_us":       metrics.RoomTickMaxUS,
			"room_input_drops_total": metrics.RoomInputDrops,
			"room_slow_drops_total":  metrics.RoomSlowClientDrops,
			"room_reconnects_total":  metrics.RoomReconnectsTotal,
			"matches_settled_total":  metrics.MatchesSettledTotal,
			"goroutines":             metrics.Goroutines,
			"process_sys_bytes":      metrics.ProcessSysBytes,
		},
	}
}

func (r *Registry) signalDrained() {
	r.drainedOnce.Do(func() { close(r.drainedCh) })
}

func (r *Registry) setState(st InstanceState) {
	r.mu.Lock()
	r.state = st
	r.mu.Unlock()
	r.writeHeartbeat(context.Background())
}

func (r *Registry) forceStopRemaining() {
	r.mu.RLock()
	rooms := make([]*Room, 0, len(r.rooms))
	for _, rm := range r.rooms {
		rooms = append(rooms, rm)
	}
	r.mu.RUnlock()
	for _, rm := range rooms {
		rm.Stop()
	}
}

func (r *Registry) heartbeatLoop() {
	defer close(r.hbDoneCh)
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopHBCh:
			return
		case <-ticker.C:
			r.writeHeartbeat(context.Background())
		}
	}
}

func (r *Registry) writeHeartbeat(ctx context.Context) {
	if r.redis == nil {
		return
	}
	r.mu.RLock()
	info := InstanceInfo{
		InstanceID:  r.instanceID,
		State:       r.state,
		ActiveRooms: len(r.rooms),
		InternalURL: r.internalURL,
		PublicWSURL: r.publicWSURL,
		UpdatedAt:   time.Now().Unix(),
	}
	r.mu.RUnlock()
	raw, err := json.Marshal(info)
	if err != nil {
		return
	}
	hbCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = r.redis.Set(hbCtx, "mv:rt:inst:"+r.instanceID, string(raw), heartbeatTTL).Err()
}

func (r *Registry) listInstances(ctx context.Context, localState InstanceState, localRooms int) []InstanceInfo {
	if r.redis == nil {
		return []InstanceInfo{{
			InstanceID:  r.instanceID,
			State:       localState,
			ActiveRooms: localRooms,
			UpdatedAt:   time.Now().Unix(),
		}}
	}
	scanCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var keys []string
	seen := make(map[string]struct{})
	var cursor uint64
	for {
		batch, next, err := r.redis.Scan(scanCtx, cursor, "mv:rt:inst:*", 50).Result()
		if err != nil {
			keys = nil
			break
		}
		for _, k := range batch {
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				keys = append(keys, k)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if len(keys) == 0 {
		return []InstanceInfo{{
			InstanceID:  r.instanceID,
			State:       localState,
			ActiveRooms: localRooms,
			UpdatedAt:   time.Now().Unix(),
		}}
	}
	vals, err := r.redis.MGet(scanCtx, keys...).Result()
	if err != nil {
		return nil
	}
	out := make([]InstanceInfo, 0, len(vals))
	for _, v := range vals {
		s, ok := v.(string)
		if !ok {
			continue
		}
		var info InstanceInfo
		if json.Unmarshal([]byte(s), &info) == nil {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out
}

package realtime

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/telemetry"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
)

type ServiceConfig struct {
	GameBackend     *gamebackend.Service
	Settler         Settler
	Telemetry       *telemetry.Recorder
	Redis           *redis.Client
	InstanceID      string
	InternalURL     string
	PublicWSURL     string
	Allocation      string
	TicketSecret    []byte
	InternalSecret  string
	TickInterval    time.Duration
	Sandbox         bool
	MetricsBearer   string
	MaxDrainTimeout time.Duration
}

// Service coordinates real-time room registry, matchmaking, WS gateway, and AI Ops inspection.
type Service struct {
	cfg        ServiceConfig
	registry   *Registry
	dispatcher *SettlementDispatcher
	matchmaker *Matchmaker
	upgrader   websocket.Upgrader
}

func New(cfg ServiceConfig) *Service {
	if len(cfg.TicketSecret) == 0 && cfg.Sandbox {
		cfg.TicketSecret = []byte("miniverse-sandbox-rt-secret-do-not-use-in-prod")
	}
	if cfg.Settler == nil && cfg.GameBackend != nil {
		cfg.Settler = &DirectSettler{GameBackend: cfg.GameBackend}
	}
	if cfg.Telemetry == nil && cfg.GameBackend != nil {
		cfg.Telemetry = cfg.GameBackend.TelemetryRecorder()
	}
	if cfg.Redis == nil && cfg.GameBackend != nil && cfg.GameBackend.Redis != nil {
		cfg.Redis = cfg.GameBackend.Redis.Raw()
	}
	if cfg.MaxDrainTimeout <= 0 {
		cfg.MaxDrainTimeout = 10 * time.Second
	}

	reg := NewRegistry(cfg.InstanceID, cfg.Redis, cfg.Telemetry)
	if cfg.InternalURL != "" || cfg.PublicWSURL != "" {
		reg.SetEndpoints(cfg.InternalURL, cfg.PublicWSURL)
	}
	disp := NewSettlementDispatcher(DispatcherConfig{
		Settler:   cfg.Settler,
		Redis:     cfg.Redis,
		Telemetry: cfg.Telemetry,
	})
	mm := NewMatchmaker(MatchmakerConfig{
		Registry:       reg,
		Dispatcher:     disp,
		Telemetry:      cfg.Telemetry,
		TicketSecret:   cfg.TicketSecret,
		InternalSecret: cfg.InternalSecret,
		Allocation:     cfg.Allocation,
		Redis:          cfg.Redis,
		TickInterval:   cfg.TickInterval,
		Sandbox:        cfg.Sandbox,
	})
	return &Service{
		cfg:        cfg,
		registry:   reg,
		dispatcher: disp,
		matchmaker: mm,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(r *http.Request) bool { return checkWSOrigin(r, cfg.Sandbox) },
		},
	}
}

func checkWSOrigin(r *http.Request, sandbox bool) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if sandbox {
		host := u.Hostname()
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return true
		}
		if strings.EqualFold(host, "localhost") {
			return true
		}
	}
	return false
}

func (s *Service) Registry() *Registry { return s.registry }

func (s *Service) Dispatcher() *SettlementDispatcher { return s.dispatcher }

func (s *Service) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = s.dispatcher.Flush(ctx)
	cancel()
	s.registry.Close()
	s.dispatcher.Close()
}

func (s *Service) BeginDrain(ctx context.Context) error {
	if err := s.registry.BeginDrain(ctx); err != nil {
		return err
	}
	return s.dispatcher.Flush(ctx)
}

// InspectRealtime satisfies aiops.RealtimePort.
func (s *Service) InspectRealtime(ctx context.Context, gameID string) map[string]any {
	return s.registry.Snapshot(ctx, gameID)
}

// RequestInstanceDrain satisfies aiops.RealtimePort.
func (s *Service) RequestInstanceDrain(ctx context.Context, instanceID, reason string) error {
	target := strings.TrimSpace(instanceID)
	if target == "" || target == s.registry.InstanceID() {
		s.registry.StartDrain(s.cfg.MaxDrainTimeout)
		return nil
	}
	inst, ok := s.registry.GetInstance(ctx, target)
	if !ok || strings.TrimSpace(inst.InternalURL) == "" {
		return gamebackend.Bad(404, "realtime_instance_not_found")
	}
	dCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(dCtx, http.MethodPost, strings.TrimRight(inst.InternalURL, "/")+"/internal/realtime/drain", nil)
	if err != nil {
		return gamebackend.Bad(502, "remote_drain_failed")
	}
	if s.cfg.InternalSecret != "" {
		req.Header.Set("X-Internal-Secret", s.cfg.InternalSecret)
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return gamebackend.Bad(502, "remote_drain_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return gamebackend.Bad(502, "remote_drain_failed")
	}
	_ = reason
	return nil
}

// MountAPIRoutes registers player, GM, internal, and WebSocket endpoints on the main API mux.
func (s *Service) MountAPIRoutes(m *http.ServeMux) {
	if s.cfg.GameBackend == nil {
		return
	}
	gb := s.cfg.GameBackend
	gb.Handle(m, "POST /v1/games/{game}/realtime/matchmake", s.handleMatchmake)
	gb.Handle(m, "GET /v1/games/{game}/realtime/matchmake/{queue}", s.handleQueueStatus)
	gb.Handle(m, "POST /v1/games/{game}/realtime/rooms", s.handleCreateRoom)
	gb.Handle(m, "POST /v1/games/{game}/realtime/rooms/{room}/join", s.handleJoinRoom)
	gb.Handle(m, "GET /gm/games/{game}/realtime/overview", s.handleGMOverview)
	gb.Handle(m, "POST /gm/games/{game}/realtime/resume", s.handleGMResume)
	m.HandleFunc("GET /v1/realtime/ws", s.handleWS)
	m.HandleFunc("POST /internal/realtime/settle", s.handleInternalSettle)
	m.HandleFunc("POST /internal/realtime/drain", s.handleInternalDrain)
}

// MountRoomServerRoutes registers endpoints for a standalone cmd/roomserver node.
func (s *Service) MountRoomServerRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /v1/realtime/ws", s.handleWS)
	m.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "ok",
			"instance_id": s.registry.InstanceID(),
			"state":       string(s.registry.State()),
		})
	})
	m.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		st := s.registry.State()
		code := http.StatusOK
		if st == StateDraining || st == StateShutdown {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]any{"state": string(st), "rooms": s.registry.ActiveRoomCount()})
	})
	m.HandleFunc("POST /internal/realtime/rooms", s.handleRoomServerCreate)
	m.HandleFunc("POST /internal/realtime/drain", s.handleInternalDrain)
	m.HandleFunc("GET /internal/realtime/overview", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorizeInternal(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized_internal"})
			return
		}
		writeJSON(w, http.StatusOK, s.registry.Snapshot(r.Context(), r.URL.Query().Get("game_id")))
	})
}

func (s *Service) handleMatchmake(r *http.Request) (any, error) {
	gameID, playerID, err := s.cfg.GameBackend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	var req MatchRequest
	if r.ContentLength != 0 {
		if err := gamebackend.DecodeJSON(r, &req); err != nil {
			return nil, err
		}
	}
	req.GameID = gameID
	req.PlayerID = playerID
	resp, err := s.matchmaker.EnqueueMatch(r.Context(), req)
	if errors.Is(err, ErrInstanceDraining) {
		return nil, gamebackend.Bad(503, "realtime_instance_draining")
	}
	if errors.Is(err, ErrNoRemoteRoomServer) {
		return nil, gamebackend.Bad(503, "no_available_roomserver")
	}
	return resp, err
}

func (s *Service) handleQueueStatus(r *http.Request) (any, error) {
	gameID, playerID, err := s.cfg.GameBackend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	resp, err := s.matchmaker.QueueStatus(gameID, r.PathValue("queue"), playerID)
	if err != nil {
		return nil, gamebackend.Bad(404, err.Error())
	}
	return resp, nil
}

func (s *Service) handleCreateRoom(r *http.Request) (any, error) {
	gameID, playerID, err := s.cfg.GameBackend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	var req CreateRoomRequest
	if r.ContentLength != 0 {
		if err := gamebackend.DecodeJSON(r, &req); err != nil {
			return nil, err
		}
	}
	req.GameID = gameID
	req.CreatorID = playerID
	resp, err := s.matchmaker.CreateRoom(r.Context(), req)
	if errors.Is(err, ErrInstanceDraining) {
		return nil, gamebackend.Bad(503, "realtime_instance_draining")
	}
	if errors.Is(err, ErrNoRemoteRoomServer) {
		return nil, gamebackend.Bad(503, "no_available_roomserver")
	}
	return resp, err
}

func (s *Service) handleJoinRoom(r *http.Request) (any, error) {
	gameID, playerID, err := s.cfg.GameBackend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	resp, err := s.matchmaker.JoinRoom(gameID, r.PathValue("room"), playerID)
	if err != nil {
		return nil, gamebackend.Bad(404, err.Error())
	}
	return resp, nil
}

func (s *Service) handleGMOverview(r *http.Request) (any, error) {
	a, err := s.cfg.GameBackend.AuthorizeGM(r, "read")
	if err != nil {
		return nil, err
	}
	gameID := r.PathValue("game")
	if _, err := s.cfg.GameBackend.AuthorizeGMGame(r.Context(), a, gameID, "read"); err != nil {
		return nil, err
	}
	return s.registry.Snapshot(r.Context(), gameID), nil
}

func (s *Service) handleGMResume(r *http.Request) (any, error) {
	a, err := s.cfg.GameBackend.AuthorizeGM(r, "write")
	if err != nil {
		return nil, err
	}
	gameID := r.PathValue("game")
	if _, err := s.cfg.GameBackend.AuthorizeGMGame(r.Context(), a, gameID, "write"); err != nil {
		return nil, err
	}
	s.registry.Resume()
	return map[string]any{
		"status":      "resumed",
		"instance_id": s.registry.InstanceID(),
		"state":       string(s.registry.State()),
	}, nil
}

func (s *Service) handleRoomServerCreate(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeInternal(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized_internal"})
		return
	}
	var req CreateRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	req.GameID = strings.TrimSpace(r.URL.Query().Get("game_id"))
	if req.GameID == "" {
		req.GameID = "sky-island"
	}
	resp, err := s.matchmaker.CreateInternalRoom(r.Context(), req)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrInstanceDraining) {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleInternalSettle(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeInternal(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized_internal"})
		return
	}
	if s.cfg.GameBackend == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gamebackend_unavailable"})
		return
	}
	var in gamebackend.RealtimeMatchSettlement
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	dup, err := s.cfg.GameBackend.SettleRealtimeMatch(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "settled", "duplicate": dup})
}

func (s *Service) handleInternalDrain(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeInternal(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized_internal"})
		return
	}
	s.registry.StartDrain(s.cfg.MaxDrainTimeout)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":      "draining",
		"instance_id": s.registry.InstanceID(),
	})
}

func (s *Service) handleWS(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GameBackend != nil && !s.cfg.GameBackend.AllowRequest(s.cfg.GameBackend.ClientIP(r), time.Now()) {
		if s.cfg.Telemetry != nil {
			s.cfg.Telemetry.RecordRateLimit()
		}
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	var tktToken string
	var lastSeq uint64
	if s.cfg.Sandbox {
		tktToken = strings.TrimSpace(r.URL.Query().Get("ticket"))
		lastSeq, _ = strconv.ParseUint(strings.TrimSpace(r.URL.Query().Get("last_seq")), 10, 64)
	}
	if tktToken == "" {
		tktToken, lastSeq, err = readHelloFrame(ws)
		if err != nil {
			_ = ws.WriteJSON(ServerFrame{Type: "error", Error: err.Error()})
			_ = ws.Close()
			return
		}
	}

	tkt, err := VerifyTicket(s.cfg.TicketSecret, tktToken, time.Now())
	if err != nil {
		_ = ws.WriteJSON(ServerFrame{Type: "error", Error: err.Error()})
		_ = ws.Close()
		return
	}
	rm, ok := s.registry.GetRoom(tkt.RoomID)
	if !ok || rm.cfg.GameID != tkt.GameID {
		_ = ws.WriteJSON(ServerFrame{Type: "error", Error: "room_not_found"})
		_ = ws.Close()
		return
	}

	var conn *ClientConn
	conn = NewClientConn(
		tkt.PlayerID,
		ws,
		s.cfg.Telemetry,
		func(frame ClientFrame) { rm.EnqueueInput(tkt.PlayerID, frame) },
		func(c *ClientConn) { rm.Detach(c) },
	)
	if err := rm.Attach(conn, lastSeq); err != nil {
		conn.Close("attach_failed")
	}
}

func readHelloFrame(ws *websocket.Conn) (string, uint64, error) {
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := ws.ReadMessage()
	if err != nil {
		return "", 0, errors.New("missing_hello_frame")
	}
	var hello ClientFrame
	if json.Unmarshal(data, &hello) != nil || hello.Ticket == "" {
		return "", 0, errors.New("invalid_hello_ticket")
	}
	_ = ws.SetReadDeadline(time.Time{})
	return hello.Ticket, hello.LastSeq, nil
}

func (s *Service) authorizeInternal(r *http.Request) bool {
	if s.cfg.InternalSecret == "" {
		return s.cfg.Sandbox
	}
	got := r.Header.Get("X-Internal-Secret")
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.InternalSecret)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

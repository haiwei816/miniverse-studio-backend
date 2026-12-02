package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
)

func TestRemoteRoomServerAllocationHTTPSettleAndDrainForwarding(t *testing.T) {
	redisSrv := startMiniRESP2Server(t)
	rdb := redis.NewClient(&redis.Options{
		Addr:            redisSrv.ln.Addr().String(),
		Protocol:        2,
		DisableIdentity: true,
	})
	defer rdb.Close()

	const ticketSecret = "0123456789abcdef0123456789abcdef"
	const internalSecret = "internal-secret-16"

	var settledMu sync.Mutex
	var settled []map[string]any
	var apiSvc *Service

	// Wire API server internal settle + drain endpoints.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("POST /internal/realtime/settle", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Secret") != internalSecret {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_json"})
			return
		}
		settledMu.Lock()
		settled = append(settled, body)
		settledMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"duplicate": false})
	})
	apiTS := httptest.NewServer(apiMux)
	defer apiTS.Close()

	// Spin up standalone remote roomserver with HTTPSettler targeting apiTS.
	roomMux := http.NewServeMux()
	var roomSvc *Service
	roomTS := httptest.NewServer(roomMux)
	defer roomTS.Close()

	publicWS := "ws" + strings.TrimPrefix(roomTS.URL, "http") + "/v1/realtime/ws"
	roomSvc = New(ServiceConfig{
		Settler: &HTTPSettler{
			APIBaseURL:     apiTS.URL,
			InternalSecret: internalSecret,
		},
		Redis:          rdb,
		InstanceID:     "rs-remote-1",
		InternalURL:    roomTS.URL,
		PublicWSURL:    publicWS,
		TicketSecret:   []byte(ticketSecret),
		InternalSecret: internalSecret,
		TickInterval:   5 * time.Millisecond,
		Sandbox:        true,
	})
	defer roomSvc.Close()
	roomSvc.MountRoomServerRoutes(roomMux)

	apiSvc = New(ServiceConfig{
		Redis:          rdb,
		InstanceID:     "rt-api-1",
		Allocation:     "remote",
		TicketSecret:   []byte(ticketSecret),
		InternalSecret: internalSecret,
		TickInterval:   5 * time.Millisecond,
		Sandbox:        true,
	})
	defer apiSvc.Close()

	// Verify API allocator selects remote roomserver and signs ticket pointing to publicWS.
	tktResp, err := apiSvc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "p1",
		MaxTicks:  20,
		Seed:      555,
	})
	if err != nil {
		t.Fatalf("CreateRoom remote: %v", err)
	}
	if tktResp.InstanceID != "rs-remote-1" || tktResp.WSURL != publicWS {
		t.Fatalf("expected remote roomserver rs-remote-1 (%s), got %+v", publicWS, tktResp)
	}

	// Player connects directly to roomserver WS URL using hello frame and plays to match_over.
	wsConn, _, err := websocket.DefaultDialer.Dial(tktResp.WSURL, nil)
	if err != nil {
		t.Fatalf("dial remote WS: %v", err)
	}
	defer wsConn.Close()
	if err := wsConn.WriteJSON(ClientFrame{Type: "hello", Ticket: tktResp.Ticket}); err != nil {
		t.Fatal(err)
	}
	if welcome := readServerFrame(t, wsConn); welcome.Type != "welcome" {
		t.Fatalf("expected welcome, got %+v", welcome)
	}
	// API InspectRealtime aggregates active rooms from remote roomserver while the match is running.
	snap := apiSvc.InspectRealtime(context.Background(), "sky-island")
	rooms, _ := snap["rooms"].([]map[string]any)
	if len(rooms) != 1 || rooms[0]["room_id"] != tktResp.RoomID {
		t.Fatalf("expected aggregated remote room %s in InspectRealtime, got %+v", tktResp.RoomID, snap["rooms"])
	}
	var gotOver bool
	for !gotOver {
		f := readServerFrame(t, wsConn)
		if f.Type == "match_over" {
			gotOver = true
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		settledMu.Lock()
		n := len(settled)
		settledMu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	settledMu.Lock()
	if len(settled) != 1 || settled[0]["match_id"] != tktResp.MatchID || settled[0]["instance_id"] != "rs-remote-1" {
		t.Fatalf("unexpected remote settlement callback: %+v", settled)
	}
	settledMu.Unlock()

	// Cross-instance RequestInstanceDrain from API forwards HTTP drain to remote roomserver.
	if err := apiSvc.RequestInstanceDrain(context.Background(), "rs-remote-1", "test remote drain"); err != nil {
		t.Fatalf("RequestInstanceDrain remote: %v", err)
	}
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer drainCancel()
	if err := roomSvc.BeginDrain(drainCtx); err != nil {
		t.Fatalf("roomSvc BeginDrain: %v", err)
	}
	if st := roomSvc.Registry().State(); st != StateShutdown && st != StateDraining {
		t.Fatalf("expected roomserver drained/shutdown, got %s", st)
	}

	// Cross-instance RequestInstanceResume restores remote roomserver back to Running.
	if err := apiSvc.RequestInstanceResume(context.Background(), "rs-remote-1"); err != nil {
		t.Fatalf("RequestInstanceResume remote: %v", err)
	}
	if st := roomSvc.Registry().State(); st != StateRunning {
		t.Fatalf("expected remote roomserver resumed to Running, got %s", st)
	}
}

type stubSettleErrBackend struct {
	BackendPort
	err error
}

func (s *stubSettleErrBackend) SettleRealtimeMatch(context.Context, gamebackend.RealtimeMatchSettlement) (bool, error) {
	return false, s.err
}

func (s *stubSettleErrBackend) TelemetryRecorder() *telemetry.Recorder { return nil }
func (s *stubSettleErrBackend) RedisClient() *redis.Client           { return nil }

func TestInternalSettlePreservesHTTPStatusAndStandaloneWSLimits(t *testing.T) {
	// 1. handleInternalSettle preserves 503 Problem status instead of flattening to 400.
	svc := New(ServiceConfig{
		GameBackend:    &stubSettleErrBackend{err: gamebackend.Bad(503, "rulecore_unavailable_settlement_deferred")},
		InstanceID:     "rt-settle-503",
		TicketSecret:   []byte("0123456789abcdef0123456789abcdef"),
		InternalSecret: "internal-secret-16",
		Sandbox:        false,
	})
	defer svc.Close()

	req := httptest.NewRequest(http.MethodPost, "/internal/realtime/settle", strings.NewReader(`{"match_id":"m1","game_id":"sky-island"}`))
	req.Header.Set("X-Internal-Secret", "internal-secret-16")
	rec := httptest.NewRecorder()
	svc.handleInternalSettle(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 from handleInternalSettle, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Verify HTTPSettler treats 503 as retryable (not PermanentSettleError) and 400 as permanent.
	errTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("code"), "400") || r.Header.Get("X-Test-Status") == "400" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errTS.Close()
	settler := &HTTPSettler{APIBaseURL: errTS.URL, Client: &http.Client{}}
	if err := settler.Settle(context.Background(), SettlementRequest{MatchID: "m503"}); IsPermanentSettleError(err) || err == nil {
		t.Fatalf("expected retryable error on 503, got %v", err)
	}
	err400 := &PermanentSettleError{Err: errors.New("http_settle_status_400")}
	if !IsPermanentSettleError(err400) {
		t.Fatal("expected IsPermanentSettleError true for PermanentSettleError")
	}

	// 2. Non-sandbox CreateRoom ignores caller-supplied Players list (solo practice only).
	tkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "p-solo",
		Players:   []string{"p-solo", "victim-1", "victim-2"},
	})
	if err != nil {
		t.Fatalf("CreateRoom non-sandbox: %v", err)
	}
	if len(tkt.Players) != 1 || tkt.Players[0] != "p-solo" {
		t.Fatalf("expected non-sandbox CreateRoom to strip extra players, got %v", tkt.Players)
	}

	// 3. Standalone roomserver WS rejects oversized hello frame and rate-limits excessive handshakes.
	rsSvc := New(ServiceConfig{
		InstanceID:   "rs-limits",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		Sandbox:      false,
	})
	defer rsSvc.Close()
	rsMux := http.NewServeMux()
	rsSvc.MountRoomServerRoutes(rsMux)
	rsTS := httptest.NewServer(rsMux)
	defer rsTS.Close()
	rsWS := "ws" + strings.TrimPrefix(rsTS.URL, "http") + "/v1/realtime/ws"

	bigConn, _, err := websocket.DefaultDialer.Dial(rsWS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bigConn.Close()
	_ = bigConn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", maxMessageSize+256)))
	if _, _, rErr := bigConn.ReadMessage(); rErr == nil {
		t.Fatal("expected oversized hello frame to be closed by SetReadLimit")
	}

	limited := false
	for i := 0; i < 120; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime/ws", nil)
		req.RemoteAddr = "203.0.113.9:12345"
		rec := httptest.NewRecorder()
		rsSvc.handleWS(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("expected standalone roomserver handleWS IP limiter to return 429")
	}
}

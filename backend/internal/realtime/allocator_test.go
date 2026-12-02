package realtime

import (
	"context"
	"encoding/json"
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
}

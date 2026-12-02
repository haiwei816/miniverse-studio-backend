package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, goleak.IgnoreTopFunction("time.Sleep"))
}

type fakeSettler struct {
	mu   sync.Mutex
	reqs []SettlementRequest
	ch   chan SettlementRequest
}

func newFakeSettler() *fakeSettler {
	return &fakeSettler{ch: make(chan SettlementRequest, 8)}
}

func (f *fakeSettler) Settle(_ context.Context, req SettlementRequest) error {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	select {
	case f.ch <- req:
	default:
	}
	return nil
}

func TestArenaStateDeterministicSpeedClampAndDash(t *testing.T) {
	a1 := NewArenaState(12345, []string{"p1", "p2"}, 12)
	a2 := NewArenaState(12345, []string{"p1", "p2"}, 12)

	for tick := 0; tick < 12; tick++ {
		if tick == 0 {
			// p1 attempts speed-hack DX=500 without dash; must clamp to NormalMaxStep (10).
			a1.QueueInput("p1", PlayerInputCmd{DX: 500, DY: -300, Dash: false})
			a2.QueueInput("p1", PlayerInputCmd{DX: 500, DY: -300, Dash: false})
		} else if tick == 1 {
			// p1 activates legal dash -> DashMaxStep (25) allowed once per 20 ticks.
			a1.QueueInput("p1", PlayerInputCmd{DX: 25, DY: 0, Dash: true})
			a2.QueueInput("p1", PlayerInputCmd{DX: 25, DY: 0, Dash: true})
		} else if tick == 2 {
			// p1 tries dash again on cooldown -> rejected & counted as suspicious, clamped to 10.
			a1.QueueInput("p1", PlayerInputCmd{DX: 25, DY: 0, Dash: true})
			a2.QueueInput("p1", PlayerInputCmd{DX: 25, DY: 0, Dash: true})
		}
		a1.StepTick()
		a2.StepTick()
	}

	if a1.StateHash != a2.StateHash {
		t.Fatalf("state hash mismatch: %x vs %x", a1.StateHash, a2.StateHash)
	}
	if a1.SuspiciousInputs != 3 { // tick 0 (speed), tick 2 (cooldown + speed)
		t.Fatalf("expected 3 suspicious input flags, got %d", a1.SuspiciousInputs)
	}
	// Spawn x=150 + tick0(10) + tick1(25) + tick2(10) = 195; y=150 + tick0(-10) = 140
	if a1.Players[0].X != 195 || a1.Players[0].Y != 140 {
		t.Fatalf("unexpected p1 position (%d,%d), want (195,140)", a1.Players[0].X, a1.Players[0].Y)
	}
	const wantGolden uint64 = 3442991113727572787
	if a1.StateHash != wantGolden {
		t.Fatalf("arena-v1 golden hash mismatch: got %d, want %d", a1.StateHash, wantGolden)
	}
}

func TestWSDeltaCatchupAndSnapshotFallback(t *testing.T) {
	tel := telemetry.New()
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		Telemetry:    tel,
		InstanceID:   "rt-test-1",
		TicketSecret: []byte("test-secret-32-bytes-long-abcdef"),
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "p1",
		Players:   []string{"p1", "p2"},
		MaxTicks:  40,
		Seed:      777,
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	// Connect p1, read initial welcome + 3 deltas, disconnect at seq S.
	c1, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+resp.Ticket, nil)
	if err != nil {
		t.Fatalf("dial p1: %v", err)
	}
	firstWelcome := readServerFrame(t, c1)
	if firstWelcome.Type != "welcome" || firstWelcome.RecoveryMode != "fresh" {
		t.Fatalf("unexpected initial welcome: %+v", firstWelcome)
	}
	var lastSeq uint64
	for i := 0; i < 4; i++ {
		f := readServerFrame(t, c1)
		if f.Type == "tick_delta" {
			lastSeq = f.Seq
		}
	}
	_ = c1.Close()

	// Wait a few ticks (~120ms = ~6 ticks) so missed frames stay inside DeltaRing(128).
	time.Sleep(120 * time.Millisecond)

	c1Re, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("redial p1: %v", err)
	}
	defer c1Re.Close()
	if err := c1Re.WriteJSON(ClientFrame{Type: "hello", Ticket: resp.Ticket, LastSeq: lastSeq}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	reWelcome := readServerFrame(t, c1Re)
	if reWelcome.Type != "welcome" || reWelcome.RecoveryMode != "delta_catchup" {
		t.Fatalf("expected delta_catchup, got mode=%q frame=%+v", reWelcome.RecoveryMode, reWelcome)
	}
	if len(reWelcome.MissedFrames) == 0 || reWelcome.MissedFrames[0].Seq != lastSeq+1 {
		t.Fatalf("expected missed frames starting at %d, got %+v", lastSeq+1, reWelcome.MissedFrames)
	}

	// Test snapshot_fallback directly on DeltaRing overflow when client asks for an ancient seq.
	rm, _ := svc.registry.GetRoom(resp.RoomID)
	rm.ring = NewDeltaRing(2)
	rm.ring.Push(TickDeltaView{Seq: 100})
	rm.ring.Push(TickDeltaView{Seq: 101})
	if _, ok := rm.ring.CatchUp(5); ok {
		t.Fatal("expected CatchUp miss on truncated ring")
	}

	// Wait for match settlement cleanly so no room goroutine leaks.
	select {
	case req := <-settler.ch:
		if req.MatchID != resp.MatchID || req.TickCount != 40 {
			t.Fatalf("unexpected settlement: %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for match settlement")
	}
	rm.Wait()
	_ = c1Re.Close()
	time.Sleep(30 * time.Millisecond)
}

func TestSlowConsumerDroppedWithoutBlockingHealthyClient(t *testing.T) {
	tel := telemetry.New()
	settler := newFakeSettler()
	disp := NewSettlementDispatcher(DispatcherConfig{Settler: settler, Telemetry: tel, InMemBaseBackoff: 5 * time.Millisecond})
	defer disp.Close()
	var closed atomic.Int32
	rm := NewRoom(RoomConfig{
		RoomID:       "rm_slow",
		MatchID:      "mt_slow",
		GameID:       "sky-island",
		InstanceID:   "rt-1",
		Seed:         42,
		MaxTicks:     90, // > sendQueueCap (64) so unread client overflows
		TickInterval: 2 * time.Millisecond,
		Players:      []string{"fast", "slow"},
		Dispatcher:   disp,
		Telemetry:    tel,
		OnClosed:     func(string) { closed.Store(1) },
	})

	// Spin up an echo-less WS server solely to obtain valid *websocket.Conn pairs.
	conns := make(chan *websocket.Conn, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := up.Upgrade(w, r, nil)
		if err == nil {
			conns <- ws
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	cliFast, _, _ := websocket.DefaultDialer.Dial(wsURL, nil)
	srvFast := <-conns
	cliSlow, _, _ := websocket.DefaultDialer.Dial(wsURL, nil)
	srvSlow := <-conns
	defer cliFast.Close()
	defer cliSlow.Close()

	fastConn := NewClientConn("fast", srvFast, tel, nil, func(c *ClientConn) { rm.Detach(c) })
	// Simulate a peer whose writePump is blocked in a stalled TCP WriteMessage:
	// sendCh (cap=1) fills on welcome, so the very next tick triggers slow-consumer drop.
	slowConn := &ClientConn{
		PlayerID: "slow",
		ws:       srvSlow,
		sendCh:   make(chan []byte, 1),
		closedCh: make(chan struct{}),
		drainCh:  make(chan struct{}),
		onClose:  func(c *ClientConn) { rm.Detach(c) },
		tel:      tel,
	}
	tel.AddWSConnections(1)
	if err := rm.Attach(fastConn, 0); err != nil {
		t.Fatalf("attach fast: %v", err)
	}
	if err := rm.Attach(slowConn, 0); err != nil {
		t.Fatalf("attach slow: %v", err)
	}

	gotMatchOver := false
	_ = cliFast.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := cliFast.ReadMessage()
		if err != nil {
			break
		}
		var f ServerFrame
		if json.Unmarshal(data, &f) == nil && f.Type == "match_over" {
			gotMatchOver = true
			break
		}
	}
	if !gotMatchOver {
		t.Fatal("fast client did not receive match_over")
	}

	rm.Wait()
	fastConn.Wait()
	slowConn.Wait()

	snap := tel.Snapshot(nil, 0, "")
	if snap.RoomSlowClientDrops < 1 {
		t.Fatalf("expected slow client drop >= 1, got %d", snap.RoomSlowClientDrops)
	}
	if closed.Load() != 1 {
		t.Fatal("expected OnClosed callback to fire")
	}
}

func TestBeginDrainRejectsNewRoomsAndWaitsForRunning(t *testing.T) {
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		InstanceID:   "rt-drain",
		TicketSecret: []byte("test-secret-32-bytes-long-abcdef"),
		TickInterval: 10 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	resp, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "p1",
		MaxTicks:  15,
		Seed:      99,
	})
	if err != nil {
		t.Fatalf("CreateRoom before drain: %v", err)
	}

	drainDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		drainDone <- svc.BeginDrain(ctx)
	}()

	// Poll briefly until StateDraining is visible, then confirm new allocations fail cleanly.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && svc.Registry().State() != StateDraining {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{GameID: "sky-island", CreatorID: "p2"}); err != ErrInstanceDraining {
		t.Fatalf("expected ErrInstanceDraining during drain, got %v", err)
	}

	if err := <-drainDone; err != nil {
		t.Fatalf("BeginDrain returned error: %v", err)
	}
	if svc.Registry().State() != StateShutdown {
		t.Fatalf("expected StateShutdown, got %s", svc.Registry().State())
	}
	select {
	case req := <-settler.ch:
		if req.MatchID != resp.MatchID {
			t.Fatalf("settled wrong match: %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("expected running room to settle before BeginDrain completed")
	}
}

type failingSettler struct{}

func (failingSettler) Settle(context.Context, SettlementRequest) error {
	return errors.New("db_connection_lost")
}

func TestMatchmakerSweepsExpiredQueuesAndAssignments(t *testing.T) {
	reg := NewRegistry("rt-sweep", nil, nil)
	defer reg.Close()

	clock := time.Unix(1_700_000_000, 0)
	mm := NewMatchmaker(MatchmakerConfig{
		Registry:     reg,
		TicketSecret: []byte("sweep-secret-1234567890abcdef"),
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	mm.nowFn = func() time.Time { return clock }

	// Player 1 queues and stays unmatched -> becomes stale after queueTTL.
	r1, err := mm.EnqueueMatch(context.Background(), MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "stale-p1",
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r1.Status != "queued" {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}

	// Advance clock past queueTTL; next QueueStatus/CreateRoom sweeps stale queue.
	clock = clock.Add(queueTTL + time.Second)
	if _, err := mm.QueueStatus("sky-island", r1.QueueID, "stale-p1"); err == nil {
		t.Fatal("expected stale queue to be evicted after queueTTL")
	}

	// Create and settle a matched queue, then confirm assignment entry also expires.
	_, _ = mm.EnqueueMatch(context.Background(), MatchRequest{GameID: "sky-island", PlayerID: "p-a", MinPlayers: 2, MaxTicks: 20})
	matched, err := mm.EnqueueMatch(context.Background(), MatchRequest{GameID: "sky-island", PlayerID: "p-b", MinPlayers: 2, MaxTicks: 20})
	if err != nil || matched.Status != "matched" {
		t.Fatalf("expected match, got %+v err=%v", matched, err)
	}
	if rm, ok := reg.GetRoom(matched.RoomID); ok {
		rm.Wait()
	}

	clock = clock.Add(assignmentTTL + time.Second)
	if _, err := mm.QueueStatus("sky-island", matched.QueueID, "p-a"); err == nil {
		t.Fatal("expected matched assignment to be evicted after assignmentTTL")
	}
}

func TestWSOriginValidationAndSettleFailureTelemetry(t *testing.T) {
	sameOrigin := httptest.NewRequest(http.MethodGet, "http://play.miniverse.local/v1/realtime/ws", nil)
	sameOrigin.Host = "play.miniverse.local"
	sameOrigin.Header.Set("Origin", "https://play.miniverse.local")
	if !checkWSOrigin(sameOrigin, false) {
		t.Fatal("same-host origin should be allowed in production")
	}

	evilOrigin := httptest.NewRequest(http.MethodGet, "http://play.miniverse.local/v1/realtime/ws", nil)
	evilOrigin.Host = "play.miniverse.local"
	evilOrigin.Header.Set("Origin", "https://evil.example")
	if checkWSOrigin(evilOrigin, false) {
		t.Fatal("cross-origin WS request must be rejected outside sandbox")
	}

	loopbackOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/v1/realtime/ws", nil)
	loopbackOrigin.Host = "127.0.0.1:18080"
	loopbackOrigin.Header.Set("Origin", "http://localhost:18082")
	if !checkWSOrigin(loopbackOrigin, true) {
		t.Fatal("sandbox should allow local loopback cross-port web UI origins")
	}

	emptyOrigin := httptest.NewRequest(http.MethodGet, "http://play.miniverse.local/v1/realtime/ws", nil)
	emptyOrigin.Host = "play.miniverse.local"
	if !checkWSOrigin(emptyOrigin, false) {
		t.Fatal("non-browser client without Origin header should be allowed")
	}

	tel := telemetry.New()
	disp := NewSettlementDispatcher(DispatcherConfig{
		Settler:          failingSettler{},
		Telemetry:        tel,
		InMemBaseBackoff: 5 * time.Millisecond,
	})
	defer disp.Close()
	rm := NewRoom(RoomConfig{
		RoomID:       "rm_fail_settle",
		MatchID:      "mt_fail_settle",
		GameID:       "sky-island",
		InstanceID:   "rt-test",
		Seed:         11,
		MaxTicks:     3,
		TickInterval: 5 * time.Millisecond,
		Players:      []string{"p1"},
		Dispatcher:   disp,
		Telemetry:    tel,
	})
	rm.Wait()
	_ = disp.Flush(context.Background())

	events := tel.RecentEvents("sky-island", "", "", "realtime_settle_failed", 10)
	if len(events) == 0 || events[0].ErrorCode != "realtime_settle_failed" {
		t.Fatalf("expected realtime_settle_failed event in telemetry, got %+v", events)
	}
}

func readServerFrame(t *testing.T, ws *websocket.Conn) ServerFrame {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	var f ServerFrame
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("Unmarshal frame %s: %v", string(data), err)
	}
	return f
}

func TestCreateRoomIgnoresTamperedRewardsAndQueryTicketOutsideSandbox(t *testing.T) {
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		InstanceID:   "rt-prod-sec",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		TickInterval: 5 * time.Millisecond,
		Sandbox:      false,
	})
	defer svc.Close()

	// Verify JSON decoding cannot inject reward_item / winner_reward / board_id / season,
	// and non-sandbox ignores seed/max_ticks overrides.
	body := `{"players":["p1"],"reward_item":"diamond","winner_reward":999999,"board_id":"hacked","season":"s99","seed":42,"max_ticks":99999}`
	var req CreateRoomRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("Unmarshal CreateRoomRequest: %v", err)
	}
	req.GameID = "sky-island"
	req.CreatorID = "p1"
	resp, err := svc.matchmaker.CreateRoom(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if resp.MaxTicks != DefaultMaxTicks {
		t.Fatalf("expected non-sandbox max_ticks=%d, got %d", DefaultMaxTicks, resp.MaxTicks)
	}
	rm, ok := svc.registry.GetRoom(resp.RoomID)
	if !ok {
		t.Fatal("expected room registered")
	}
	if rm.cfg.RewardItem != "wood" || rm.cfg.WinnerReward != 1 || rm.cfg.BoardID != "arena" || rm.cfg.Season != "live" {
		t.Fatalf("expected server-authoritative reward policy, got item=%q amount=%d board=%q season=%q",
			rm.cfg.RewardItem, rm.cfg.WinnerReward, rm.cfg.BoardID, rm.cfg.Season)
	}
	if rm.cfg.Seed == 42 {
		t.Fatalf("expected non-sandbox seed override ignored, got seed=%d", rm.cfg.Seed)
	}

	// Outside sandbox, ?ticket= query auth must be ignored and WS must require hello frame.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	cQuery, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+resp.Ticket, nil)
	if err != nil {
		t.Fatalf("dial with query ticket: %v", err)
	}
	// Close write side or wait briefly? Closing after dial without hello isn't readable unless we wait for readHelloFrame,
	// or send a dummy non-ticket hello frame and verify server rejects with invalid_hello_ticket.
	_ = cQuery.WriteJSON(ClientFrame{Type: "ping"})
	errFrame := readServerFrame(t, cQuery)
	_ = cQuery.Close()
	if errFrame.Type != "error" || errFrame.Error != "invalid_hello_ticket" {
		t.Fatalf("expected invalid_hello_ticket when query ticket ignored outside sandbox, got %+v", errFrame)
	}

	// Connecting with a proper hello frame succeeds.
	cHello, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial hello: %v", err)
	}
	if err := cHello.WriteJSON(ClientFrame{Type: "hello", Ticket: resp.Ticket}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	welcome := readServerFrame(t, cHello)
	_ = cHello.Close()
	if welcome.Type != "welcome" {
		t.Fatalf("expected welcome after hello frame, got %+v", welcome)
	}

	rm.Stop()
	rm.Wait()
}

func TestPerConnInputLimiterDisconnectsFlooderWithoutBlockingHealthyPeer(t *testing.T) {
	tel := telemetry.New()
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		Telemetry:    tel,
		InstanceID:   "rt-flood",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	resp, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "flooder",
		Players:   []string{"flooder", "healthy"},
		MaxTicks:  40,
		Seed:      1234,
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	healthyTicket, err := svc.matchmaker.JoinRoom("sky-island", resp.RoomID, "healthy")
	if err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	cFlood, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cFlood.Close()
	_ = cFlood.WriteJSON(ClientFrame{Type: "hello", Ticket: resp.Ticket})
	_ = readServerFrame(t, cFlood)

	cHealthy, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cHealthy.Close()
	_ = cHealthy.WriteJSON(ClientFrame{Type: "hello", Ticket: healthyTicket.Ticket})
	_ = readServerFrame(t, cHealthy)

	// Flood 500 rapid input frames on flooder -> rate limiter drops >200 and closes socket.
	for i := 1; i <= 500; i++ {
		if err := cFlood.WriteJSON(ClientFrame{Type: "input", Seq: uint64(i), DX: 10, DY: 0}); err != nil {
			break
		}
	}
	_ = cHealthy.WriteJSON(ClientFrame{Type: "input", Seq: 1, DX: 10, DY: -10})

	// Wait for healthy client to observe movement and flood drop telemetry to increment.
	deadline := time.Now().Add(2 * time.Second)
	moved := false
	for time.Now().Before(deadline) {
		f := readServerFrame(t, cHealthy)
		if f.Type == "tick_delta" {
			for _, p := range f.Players {
				if p.PlayerID == "healthy" && (p.X != 850 || p.Y != 850) {
					moved = true
				}
			}
		}
		if moved && tel.Snapshot(nil, 0, "").RoomInputDrops >= 200 {
			break
		}
	}
	if !moved {
		t.Fatal("expected healthy peer input to apply during peer flood")
	}
	if drops := tel.Snapshot(nil, 0, "").RoomInputDrops; drops < 200 {
		t.Fatalf("expected >=200 input drops from flooder, got %d", drops)
	}

	if rm, ok := svc.registry.GetRoom(resp.RoomID); ok {
		rm.Stop()
		rm.Wait()
	}
}

func TestArenaIncrementalDeltaFoldingMatchesFullSnapshot(t *testing.T) {
	a := NewArenaState(202612, []string{"p1", "p2"}, 45)
	foldedPlayers := make(map[string]PlayerState, len(a.Players))
	for _, p := range a.Players {
		foldedPlayers[p.PlayerID] = p
	}
	foldedOrbs := make(map[uint32]OrbState)

	for tick := 1; tick <= 45; tick++ {
		a.QueueInput("p1", PlayerInputCmd{DX: 10, DY: 5, Dash: tick == 1, Seq: uint64(tick)})
		a.QueueInput("p2", PlayerInputCmd{DX: -10, DY: 0, Seq: uint64(tick)})
		delta := a.StepTick()

		if tick == 1 || tick%20 == 0 {
			if !delta.Keyframe {
				t.Fatalf("tick %d expected Keyframe=true", tick)
			}
			clear(foldedPlayers)
			for _, p := range delta.Players {
				foldedPlayers[p.PlayerID] = p
			}
			clear(foldedOrbs)
			for _, o := range delta.Orbs {
				foldedOrbs[o.ID] = o
			}
		} else {
			if delta.Keyframe {
				t.Fatalf("tick %d expected Keyframe=false", tick)
			}
			for _, p := range delta.Players {
				foldedPlayers[p.PlayerID] = p
			}
			// Must apply added before removed so same-tick spawn+pickup doesn't leave ghosts.
			for _, o := range delta.OrbsAdded {
				foldedOrbs[o.ID] = o
			}
			for _, id := range delta.OrbsRemoved {
				delete(foldedOrbs, id)
			}
		}

		snap := a.DeltaView(uint64(tick))
		if len(foldedPlayers) != len(snap.Players) || len(foldedOrbs) != len(snap.Orbs) {
			t.Fatalf("tick %d size mismatch players=%d/%d orbs=%d/%d",
				tick, len(foldedPlayers), len(snap.Players), len(foldedOrbs), len(snap.Orbs))
		}
		for _, wantP := range snap.Players {
			if gotP := foldedPlayers[wantP.PlayerID]; gotP != wantP {
				t.Fatalf("tick %d player mismatch got=%+v want=%+v", tick, gotP, wantP)
			}
		}
		for _, wantO := range snap.Orbs {
			if gotO := foldedOrbs[wantO.ID]; gotO != wantO {
				t.Fatalf("tick %d orb mismatch got=%+v want=%+v", tick, gotO, wantO)
			}
		}
	}
}

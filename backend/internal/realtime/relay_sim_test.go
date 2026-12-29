package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialRelayClient(t *testing.T, wsURL, ticket string, lastSeq uint64) (*websocket.Conn, ServerFrame) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	if err := ws.WriteJSON(ClientFrame{Type: "hello", Ticket: ticket, LastSeq: lastSeq}); err != nil {
		_ = ws.Close()
		t.Fatalf("send hello: %v", err)
	}
	welcome := readServerFrame(t, ws)
	if welcome.Type != "welcome" {
		_ = ws.Close()
		t.Fatalf("expected welcome, got %+v", welcome)
	}
	return ws, welcome
}

func readUntilFrame(t *testing.T, ws *websocket.Conn, match func(ServerFrame) bool) ServerFrame {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f := readServerFrame(t, ws)
		if match(f) {
			return f
		}
	}
	t.Fatal("timeout waiting for matching server frame")
	return ServerFrame{}
}

func assertNoFrameBeforePong(t *testing.T, ws *websocket.Conn, bad func(ServerFrame) bool) {
	t.Helper()
	ts := time.Now().UnixMilli()
	if err := ws.WriteJSON(ClientFrame{Type: "ping", ClientT: ts}); err != nil {
		t.Fatalf("send ping barrier: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f := readServerFrame(t, ws)
		if bad(f) {
			t.Fatalf("unexpected frame received before pong: %+v", f)
		}
		if f.Type == "pong" && f.ClientTS == ts {
			return
		}
	}
	t.Fatal("timeout waiting for pong barrier")
}

func TestRelaySimRoutingAndAuthorization(t *testing.T) {
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		InstanceID:   "rt-relay-routing",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	hostTkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:     "world-of-brew",
		CreatorID:  "host",
		Mode:       ModeRelayV1,
		MaxPlayers: 3,
	})
	if err != nil {
		t.Fatalf("CreateRoom relay: %v", err)
	}
	if hostTkt.Mode != ModeRelayV1 || hostTkt.Role != RoleHost {
		t.Fatalf("unexpected host ticket metadata: %+v", hostTkt)
	}
	p1Tkt, err := svc.matchmaker.JoinRoom("world-of-brew", hostTkt.RoomID, "p1")
	if err != nil {
		t.Fatalf("JoinRoom p1: %v", err)
	}
	p2Tkt, err := svc.matchmaker.JoinRoom("world-of-brew", hostTkt.RoomID, "p2")
	if err != nil {
		t.Fatalf("JoinRoom p2: %v", err)
	}

	cHost, wHost := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
	defer cHost.Close()
	if wHost.Mode != ModeRelayV1 || wHost.Role != RoleHost {
		t.Fatalf("unexpected host welcome: %+v", wHost)
	}
	cP1, wP1 := dialRelayClient(t, wsURL, p1Tkt.Ticket, 0)
	defer cP1.Close()
	if wP1.Mode != ModeRelayV1 || wP1.Role != RolePeer {
		t.Fatalf("unexpected p1 welcome: %+v", wP1)
	}
	cP2, _ := dialRelayClient(t, wsURL, p2Tkt.Ticket, 0)
	defer cP2.Close()

	// 1. Peer intent reaches host only, never other peers.
	intentPayload := json.RawMessage(`{"mx":1,"my":0,"fire":true}`)
	if err := cP1.WriteJSON(ClientFrame{Type: "relay", Kind: "intent", Seq: 7, Payload: intentPayload}); err != nil {
		t.Fatal(err)
	}
	gotIntent := readUntilFrame(t, cHost, func(f ServerFrame) bool {
		return f.Type == "relay" && f.Kind == "intent"
	})
	if gotIntent.From != "p1" || gotIntent.Seq != 7 || string(gotIntent.Payload) != string(intentPayload) {
		t.Fatalf("unexpected relayed intent: %+v", gotIntent)
	}
	assertNoFrameBeforePong(t, cP2, func(f ServerFrame) bool {
		return f.Type == "relay" && f.Kind == "intent"
	})

	// 2. Host state and event reach peers only, never echoed back to host.
	statePayload := json.RawMessage(`{"tick":1,"players":{"host":[0,0],"p1":[1,2]}}`)
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "state", Payload: statePayload}); err != nil {
		t.Fatal(err)
	}
	s1 := readUntilFrame(t, cP1, func(f ServerFrame) bool { return f.Type == "relay" && f.Kind == "state" })
	s2 := readUntilFrame(t, cP2, func(f ServerFrame) bool { return f.Type == "relay" && f.Kind == "state" })
	if s1.Seq != 1 || s2.Seq != 1 || s1.From != "host" || string(s1.Payload) != string(statePayload) {
		t.Fatalf("unexpected relayed state s1=%+v s2=%+v", s1, s2)
	}
	eventPayload := json.RawMessage(`{"ev":"paint_circle","x":3,"y":4}`)
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "event", Payload: eventPayload}); err != nil {
		t.Fatal(err)
	}
	e1 := readUntilFrame(t, cP1, func(f ServerFrame) bool { return f.Type == "relay" && f.Kind == "event" })
	e2 := readUntilFrame(t, cP2, func(f ServerFrame) bool { return f.Type == "relay" && f.Kind == "event" })
	if e1.Seq != 2 || e2.Seq != 2 || string(e1.Payload) != string(eventPayload) {
		t.Fatalf("unexpected relayed event e1=%+v e2=%+v", e1, e2)
	}
	assertNoFrameBeforePong(t, cHost, func(f ServerFrame) bool {
		return f.Type == "relay" && (f.Kind == "state" || f.Kind == "event")
	})

	// 3. Unauthorized peer attempts to send state/event/result -> rejected with host_only_message.
	for _, kind := range []string{"state", "event", "result"} {
		if err := cP1.WriteJSON(ClientFrame{Type: "relay", Kind: kind, Payload: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
		errFrame := readUntilFrame(t, cP1, func(f ServerFrame) bool { return f.Type == "error" })
		if errFrame.Error != "host_only_message" {
			t.Fatalf("kind %s: expected host_only_message, got %+v", kind, errFrame)
		}
	}

	rm, ok := svc.registry.GetRoom(hostTkt.RoomID)
	if ok {
		rm.Stop()
		rm.Wait()
	}
}

func TestRelaySimHostDisconnectPauseResumeAndTimeoutAbort(t *testing.T) {
	t.Run("pause and resume within grace window", func(t *testing.T) {
		settler := newFakeSettler()
		svc := New(ServiceConfig{
			Settler:      settler,
			InstanceID:   "rt-relay-resume",
			TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
			TickInterval: 15 * time.Millisecond,
			Sandbox:      true,
		})
		defer svc.Close()

		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
		ts := httptest.NewServer(mux)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

		hostTkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
			GameID:           "world-of-brew",
			CreatorID:        "host",
			Mode:             ModeRelayV1,
			MaxPlayers:       2,
			HostGraceTimeout: 500 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		peerTkt, err := svc.matchmaker.JoinRoom("world-of-brew", hostTkt.RoomID, "peer")
		if err != nil {
			t.Fatal(err)
		}

		cHost, _ := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
		cPeer, _ := dialRelayClient(t, wsURL, peerTkt.Ticket, 0)
		defer cPeer.Close()

		// Disconnect host -> peer receives relay_paused.
		_ = cHost.Close()
		paused := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "relay_paused" })
		if paused.Reason != "host_disconnected" {
			t.Fatalf("unexpected paused reason: %+v", paused)
		}

		// Host reconnects within grace window -> peer receives relay_resumed.
		cHostRe, _ := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
		defer cHostRe.Close()
		resumed := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "relay_resumed" })
		if resumed.Reason != "host_reconnected" {
			t.Fatalf("unexpected resumed reason: %+v", resumed)
		}

		// Subsequent relay frames flow normally.
		if err := cHostRe.WriteJSON(ClientFrame{Type: "relay", Kind: "event", Payload: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		ev := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "relay" && f.Kind == "event" })
		if string(ev.Payload) != `{"ok":true}` {
			t.Fatalf("unexpected event after resume: %+v", ev)
		}

		if rm, ok := svc.registry.GetRoom(hostTkt.RoomID); ok {
			rm.Stop()
			rm.Wait()
		}
	})

	t.Run("abort cleanly without settlement after host grace timeout", func(t *testing.T) {
		settler := newFakeSettler()
		svc := New(ServiceConfig{
			Settler:      settler,
			InstanceID:   "rt-relay-timeout",
			TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
			TickInterval: 15 * time.Millisecond,
			Sandbox:      true,
		})
		defer svc.Close()

		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
		ts := httptest.NewServer(mux)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

		hostTkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
			GameID:           "world-of-brew",
			CreatorID:        "host",
			Mode:             ModeRelayV1,
			MaxPlayers:       2,
			HostGraceTimeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		peerTkt, err := svc.matchmaker.JoinRoom("world-of-brew", hostTkt.RoomID, "peer")
		if err != nil {
			t.Fatal(err)
		}
		rm, ok := svc.registry.GetRoom(hostTkt.RoomID)
		if !ok {
			t.Fatal("room not registered")
		}

		cHost, _ := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
		cPeer, _ := dialRelayClient(t, wsURL, peerTkt.Ticket, 0)
		defer cPeer.Close()

		_ = cHost.Close()
		_ = readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "relay_paused" })
		over := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "match_over" })
		if over.Reason != "host_timeout" {
			t.Fatalf("expected match_over reason=host_timeout, got %+v", over)
		}
		rm.Wait()

		select {
		case req := <-settler.ch:
			t.Fatalf("expected no settlement on host timeout abort, got %+v", req)
		case <-time.After(60 * time.Millisecond):
		}
	})
}

func TestRelaySimDeltaCatchupAndSnapshotFallback(t *testing.T) {
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		InstanceID:   "rt-relay-catchup",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	hostTkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:     "world-of-brew",
		CreatorID:  "host",
		Mode:       ModeRelayV1,
		MaxPlayers: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	peerTkt, err := svc.matchmaker.JoinRoom("world-of-brew", hostTkt.RoomID, "peer")
	if err != nil {
		t.Fatal(err)
	}
	rm, _ := svc.registry.GetRoom(hostTkt.RoomID)

	cHost, _ := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
	defer cHost.Close()
	cPeer, _ := dialRelayClient(t, wsURL, peerTkt.Ticket, 0)

	// Receive seq=1 on peer, then disconnect peer.
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "state", Payload: json.RawMessage(`{"s":1}`)}); err != nil {
		t.Fatal(err)
	}
	f1 := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "relay" && f.Seq == 1 })
	if f1.Seq != 1 {
		t.Fatalf("expected seq=1, got %+v", f1)
	}
	_ = cPeer.Close()

	// Emit seq=2 and seq=3 as events while peer is offline.
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "event", Payload: json.RawMessage(`{"ev":2}`)}); err != nil {
		t.Fatal(err)
	}
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "event", Payload: json.RawMessage(`{"ev":3}`)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && rm.currentTick.Load() < 3 {
		// Wait for Room Actor to process both events via inputCh; use StatusSnapshot safely.
		if snap := rm.StatusSnapshot(); snap["tick"].(int64) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Ensure seq=3 has been processed (note: currentTick updates on Step, so sleep briefly to ensure inputCh drained).
	time.Sleep(50 * time.Millisecond)

	cPeerRe, wRe := dialRelayClient(t, wsURL, peerTkt.Ticket, 1)
	if wRe.RecoveryMode != "delta_catchup" {
		_ = cPeerRe.Close()
		t.Fatalf("expected delta_catchup, got %+v", wRe)
	}
	if len(wRe.MissedFrames) != 2 || wRe.MissedFrames[0].Seq != 2 || wRe.MissedFrames[1].Seq != 3 {
		_ = cPeerRe.Close()
		t.Fatalf("expected missed seq 2,3, got %+v", wRe.MissedFrames)
	}
	if wRe.MissedFrames[0].Kind != "event" || string(wRe.MissedFrames[0].Payload) != `{"ev":2}` {
		_ = cPeerRe.Close()
		t.Fatalf("unexpected missed frame 0: %+v", wRe.MissedFrames[0])
	}
	_ = cPeerRe.Close()

	// Overflow DeltaRing(128) with >130 host state frames (pacing gently so per-conn token bucket burst=60 allows all).
	const totalFrames = 135
	var lastPayload string
	for i := 4; i <= totalFrames; i++ {
		lastPayload = fmt.Sprintf(`{"s":%d}`, i)
		if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "state", Payload: json.RawMessage(lastPayload)}); err != nil {
			t.Fatalf("write state %d: %v", i, err)
		}
		if i%30 == 0 {
			time.Sleep(850 * time.Millisecond)
		}
	}
	time.Sleep(100 * time.Millisecond)

	cPeerSnap, wSnap := dialRelayClient(t, wsURL, peerTkt.Ticket, 1)
	defer cPeerSnap.Close()
	if wSnap.RecoveryMode != "snapshot_fallback" {
		t.Fatalf("expected snapshot_fallback, got mode=%q seq=%d", wSnap.RecoveryMode, wSnap.Seq)
	}
	if string(wSnap.Payload) != lastPayload {
		t.Fatalf("expected latest snapshot payload %s, got %s", lastPayload, string(wSnap.Payload))
	}

	rm.Stop()
	rm.Wait()
}

func TestRelaySimOpenJoinFullAndHostResultSettlement(t *testing.T) {
	settler := newFakeSettler()
	svc := New(ServiceConfig{
		Settler:      settler,
		InstanceID:   "rt-relay-settle",
		TicketSecret: []byte("0123456789abcdef0123456789abcdef"),
		TickInterval: 15 * time.Millisecond,
		Sandbox:      true,
	})
	defer svc.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/realtime/ws", svc.handleWS)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime/ws"

	hostTkt, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:     "sky-island",
		CreatorID:  "host",
		Mode:       ModeRelayV1,
		MaxPlayers: 2,
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	peerTkt, err := svc.matchmaker.JoinRoom("sky-island", hostTkt.RoomID, "peer1")
	if err != nil {
		t.Fatalf("JoinRoom peer1: %v", err)
	}
	if peerTkt.Role != RolePeer || peerTkt.Mode != ModeRelayV1 {
		t.Fatalf("unexpected peer ticket: %+v", peerTkt)
	}
	if _, err := svc.matchmaker.JoinRoom("sky-island", hostTkt.RoomID, "peer2"); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("expected ErrRoomFull for 3rd player, got %v", err)
	}

	// Unsupported mode rejected cleanly.
	if _, err := svc.matchmaker.CreateRoom(context.Background(), CreateRoomRequest{
		GameID:    "sky-island",
		CreatorID: "host",
		Mode:      "bogus-v9",
	}); !errors.Is(err, ErrUnsupportedRoomMode) {
		t.Fatalf("expected ErrUnsupportedRoomMode, got %v", err)
	}

	cHost, _ := dialRelayClient(t, wsURL, hostTkt.Ticket, 0)
	defer cHost.Close()
	cPeer, _ := dialRelayClient(t, wsURL, peerTkt.Ticket, 0)
	defer cPeer.Close()

	rm, _ := svc.registry.GetRoom(hostTkt.RoomID)

	resultPayload := json.RawMessage(`{"winner_id":"host","state_hash":"deadbeef","tick_count":120,"ranked":[{"player_id":"host","score":500,"rank":1},{"player_id":"peer1","score":350,"rank":2}]}`)
	if err := cHost.WriteJSON(ClientFrame{Type: "relay", Kind: "result", Payload: resultPayload}); err != nil {
		t.Fatal(err)
	}

	overHost := readUntilFrame(t, cHost, func(f ServerFrame) bool { return f.Type == "match_over" })
	overPeer := readUntilFrame(t, cPeer, func(f ServerFrame) bool { return f.Type == "match_over" })
	if overHost.Reason != "completed" || overPeer.Reason != "completed" || overPeer.WinnerID != "host" {
		t.Fatalf("unexpected match_over host=%+v peer=%+v", overHost, overPeer)
	}
	rm.Wait()

	select {
	case req := <-settler.ch:
		if req.Mode != ModeRelayV1 || req.MatchID != hostTkt.MatchID || req.WinnerID != "host" {
			t.Fatalf("unexpected settlement request: %+v", req)
		}
		if req.RewardItem != "wood" || req.WinnerReward != 1 {
			t.Fatalf("expected server-authoritative reward policy, got item=%q amount=%d", req.RewardItem, req.WinnerReward)
		}
		if len(req.Ranked) != 2 || req.Ranked[0].Score != 500 {
			t.Fatalf("unexpected ranked players: %+v", req.Ranked)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for relay settlement")
	}
}

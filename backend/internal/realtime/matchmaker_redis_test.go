package realtime

import (
	"context"
	"fmt"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newTestRedisClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr:            addr,
		Protocol:        2,
		DisableIdentity: true,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestRedisMatchmakerCrossReplicaEnqueueStatusAndJoin(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdbA := newTestRedisClient(t, srv.ln.Addr().String())
	rdbB := newTestRedisClient(t, srv.ln.Addr().String())

	secret := []byte("0123456789abcdef0123456789abcdef")
	svcA := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbA,
		InstanceID:   "api-replica-a",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcA.Close()

	svcB := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbB,
		InstanceID:   "api-replica-b",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcB.Close()

	ctx := context.Background()
	r1, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "p1",
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil {
		t.Fatalf("p1 enqueue on A: %v", err)
	}
	if r1.Status != "queued" || r1.QueuedCount != 1 || r1.QueueID == "" {
		t.Fatalf("unexpected queued response: %+v", r1)
	}

	// Polling status on replica B sees the shared Redis queue state.
	pollB, err := svcB.matchmaker.QueueStatusContext(ctx, "sky-island", r1.QueueID, "p1")
	if err != nil {
		t.Fatalf("QueueStatus on B before match: %v", err)
	}
	if pollB.Status != "queued" || pollB.QueuedCount != 1 {
		t.Fatalf("unexpected pollB status: %+v", pollB)
	}

	// p2 joins via replica B and completes the match.
	r2, err := svcB.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "p2",
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil {
		t.Fatalf("p2 enqueue on B: %v", err)
	}
	if r2.Status != "matched" || r2.RoomID == "" || len(r2.Players) != 2 {
		t.Fatalf("unexpected matched response for p2: %+v", r2)
	}

	// p1 polls on replica B (or A) and receives its own RoomTicket.
	r1Matched, err := svcB.matchmaker.QueueStatusContext(ctx, "sky-island", r1.QueueID, "p1")
	if err != nil {
		t.Fatalf("QueueStatus after match: %v", err)
	}
	if r1Matched.Status != "matched" || r1Matched.RoomID != r2.RoomID || r1Matched.Ticket == "" || r1Matched.Ticket == r2.Ticket {
		t.Fatalf("unexpected matched status for p1: %+v", r1Matched)
	}

	// Replica A can issue a JoinRoom ticket from Redis roster even though replica B created the room.
	joinA, err := svcA.matchmaker.JoinRoomContext(ctx, "sky-island", r2.RoomID, "p1")
	if err != nil {
		t.Fatalf("cross-replica JoinRoomContext failed: %v", err)
	}
	if joinA.RoomID != r2.RoomID || joinA.InstanceID != "api-replica-b" || joinA.Ticket == "" {
		t.Fatalf("unexpected cross-replica join response: %+v", joinA)
	}
}

func TestRedisMatchmakerConcurrentBurstNoDuplicateOrSplit(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdbA := newTestRedisClient(t, srv.ln.Addr().String())
	rdbB := newTestRedisClient(t, srv.ln.Addr().String())

	secret := []byte("0123456789abcdef0123456789abcdef")
	svcA := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbA,
		InstanceID:   "api-burst-a",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcA.Close()

	svcB := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbB,
		InstanceID:   "api-burst-b",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcB.Close()

	const totalPlayers = 20
	results := make([]MatchTicketResponse, totalPlayers)
	errs := make([]error, totalPlayers)

	var wg sync.WaitGroup
	for i := 0; i < totalPlayers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			svc := svcA
			if idx%2 == 1 {
				svc = svcB
			}
			resp, err := svc.matchmaker.EnqueueMatch(context.Background(), MatchRequest{
				GameID:     "sky-island",
				PlayerID:   fmt.Sprintf("burst-p-%02d", idx),
				MinPlayers: 2,
				MaxTicks:   20,
			})
			results[idx] = resp
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	ctx := context.Background()
	roomCounts := map[string]int{}
	playerSeen := map[string]int{}
	for i := 0; i < totalPlayers; i++ {
		if errs[i] != nil {
			t.Fatalf("player %d enqueue error: %v", i, errs[i])
		}
		res := results[i]
		if res.Status == "queued" {
			var err error
			res, err = svcA.matchmaker.QueueStatusContext(ctx, "sky-island", res.QueueID, fmt.Sprintf("burst-p-%02d", i))
			if err != nil {
				t.Fatalf("player %d QueueStatus error: %v", i, err)
			}
		}
		if res.Status != "matched" || res.RoomID == "" || len(res.Players) != 2 {
			t.Fatalf("player %d expected matched 2-player room, got %+v", i, res)
		}
		roomCounts[res.RoomID]++
		pid := fmt.Sprintf("burst-p-%02d", i)
		playerSeen[pid]++
	}

	if len(roomCounts) != totalPlayers/2 {
		t.Fatalf("expected %d rooms, got %d (%v)", totalPlayers/2, len(roomCounts), roomCounts)
	}
	for roomID, c := range roomCounts {
		if c != 2 {
			t.Fatalf("room %s assigned %d players, want 2", roomID, c)
		}
	}
	if len(playerSeen) != totalPlayers {
		t.Fatalf("expected %d unique players, got %d", totalPlayers, len(playerSeen))
	}
}

func TestRedisMatchmakerRollbackOnLaunchFailure(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdbA := newTestRedisClient(t, srv.ln.Addr().String())
	rdbB := newTestRedisClient(t, srv.ln.Addr().String())

	secret := []byte("0123456789abcdef0123456789abcdef")
	svcA := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbA,
		InstanceID:   "api-rb-a",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcA.Close()

	svcB := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbB,
		InstanceID:   "api-rb-b",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcB.Close()

	ctx := context.Background()
	r1, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "rb-p1",
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r1.Status != "queued" {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}

	// Drain replica B so launchRoom fails after popping; players must be rolled back into Redis.
	svcB.registry.StartDrain(5 * time.Second)
	if _, err := svcB.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "rb-p2",
		MinPlayers: 2,
		MaxTicks:   20,
	}); err == nil {
		t.Fatal("expected launch failure when replica B is draining")
	}

	// A healthy replica (svcA) can now enqueue a 3rd player (or re-enqueue rb-p2) and match with rolled-back rb-p1.
	rRetry, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "sky-island",
		PlayerID:   "rb-p2",
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil {
		t.Fatalf("retry enqueue on healthy replica A: %v", err)
	}
	if rRetry.Status != "matched" || len(rRetry.Players) != 2 {
		t.Fatalf("expected rolled-back match with rb-p1, got %+v", rRetry)
	}
}

func TestRedisMatchmakerLaunchingStatusWindow(t *testing.T) {
	srv := startMiniRESP2Server(t)
	runLaunchingWindowTest(t, srv.ln.Addr().String(), "launch")
}

func runLaunchingWindowTest(t *testing.T, redisAddr, prefix string) {
	t.Helper()
	rdb := newTestRedisClient(t, redisAddr)
	secret := []byte("0123456789abcdef0123456789abcdef")

	inCreate := make(chan struct{})
	releaseCreate := make(chan struct{})
	remoteTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inCreate)
		<-releaseCreate
		writeJSON(w, http.StatusOK, map[string]any{"status": "created"})
	}))
	defer remoteTS.Close()

	// Register a healthy remote roomserver in Redis so PickInstance chooses it.
	regRemote := NewRegistry(prefix+"-rs-1", rdb, telemetry.New())
	regRemote.SetEndpoints(remoteTS.URL, "ws://127.0.0.1:18090/v1/realtime/ws")
	defer regRemote.Close()

	svcA := New(ServiceConfig{
		Settler:        newFakeSettler(),
		Telemetry:      telemetry.New(),
		Redis:          rdb,
		InstanceID:     prefix + "-api-a",
		Allocation:     "remote",
		TicketSecret:   secret,
		InternalSecret: "internal-secret-16",
		TickInterval:   20 * time.Millisecond,
		Sandbox:        true,
	})
	defer svcA.Close()

	ctx := context.Background()
	gameID := prefix + "-sky-island"
	r1, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     gameID,
		PlayerID:   prefix + "-p1",
		Mode:       ModeArenaV1,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r1.Status != "queued" {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}

	matchDone := make(chan MatchTicketResponse, 1)
	matchErr := make(chan error, 1)
	go func() {
		res, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
			GameID:     gameID,
			PlayerID:   prefix + "-p2",
			Mode:       ModeArenaV1,
			MinPlayers: 2,
			MaxTicks:   20,
		})
		matchErr <- err
		matchDone <- res
	}()

	<-inCreate
	// While launchRoom is blocked creating the remote room, p1 polling QueueStatus must see "matching" instead of 404.
	midStatus, err := svcA.matchmaker.QueueStatusContext(ctx, gameID, r1.QueueID, prefix+"-p1")
	if err != nil {
		close(releaseCreate)
		t.Fatalf("expected matching status during launch window, got err=%v", err)
	}
	if midStatus.Status != "matching" {
		close(releaseCreate)
		t.Fatalf("expected status=matching during launch window, got %+v", midStatus)
	}

	close(releaseCreate)
	if err := <-matchErr; err != nil {
		t.Fatalf("EnqueueMatch failed: %v", err)
	}
	<-matchDone

	finalP1, err := svcA.matchmaker.QueueStatusContext(ctx, gameID, r1.QueueID, prefix+"-p1")
	if err != nil || finalP1.Status != "matched" || finalP1.Ticket == "" {
		t.Fatalf("expected final matched ticket for p1, got %+v err=%v", finalP1, err)
	}
}

func TestRedisMatchmakerResidualPlayerAfterRotation(t *testing.T) {
	srv := startMiniRESP2Server(t)
	runResidualPlayerRotationTest(t, srv.ln.Addr().String(), "rot")
}

func runResidualPlayerRotationTest(t *testing.T, redisAddr, prefix string) {
	t.Helper()
	rdb := newTestRedisClient(t, redisAddr)
	secret := []byte("0123456789abcdef0123456789abcdef")

	svcA := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdb,
		InstanceID:   prefix + "-api-a",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcA.Close()

	svcB := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdb,
		InstanceID:   prefix + "-api-b",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcB.Close()

	ctx := context.Background()
	gameID := prefix + "-sky-island"
	mode := ModeArenaV1
	qKey := matchQueueKey(gameID, mode, 2, 4)
	zKey, mKey, _ := mqKeys(qKey)

	// Simulate an unpopped residual state where 2 earlier players (res-1, res-2) and 1 later player (res-3)
	// share oldQID before pop: e.g. res-1 & res-2 queued first with MinPlayers=3, then a MinPlayers=2 request triggers pop of 2 leaving res-3.
	oldQID := "mq_old_" + prefix
	nowMs := time.Now().UnixMilli()
	_ = rdb.HSet(ctx, mKey, "queue_id", oldQID, "min_players", "2", "req", `{"mode":"`+mode+`","min_players":2,"max_players":4}`).Err()
	_ = svcA.matchmaker.store.SaveQueuePointer(ctx, oldQID, gameID, mode, 2, 4)
	// Seed res-1 earlier than res-2 so ZPOPMIN pops res-1 + res-2, leaving res-3 behind.
	_, _ = matchRollbackScript.Run(ctx, rdb, []string{zKey, mKey, "mv:rt:mq:{" + qKey + "}:launching"}, oldQID, "2", `{"mode":"`+mode+`"}`, fmt.Sprintf("%d", nowMs-100), "120000", prefix+"-p1").Result()

	// Enqueue p2 and p3 concurrently/sequentially where p3 arrives with slightly later timestamp; wait: p2 triggers match of p1+p2.
	// To force residual p3 after a 2-player pop, seed p1(t-100) and p3(t+100) directly in ZSET via ZADD-equivalent rollback, then p2 triggers pop of p1+p2? No: p2 has t(now) < t+100!
	_, _ = matchRollbackScript.Run(ctx, rdb, []string{zKey, mKey, "mv:rt:mq:{" + qKey + "}:launching"}, oldQID, "2", `{"mode":"`+mode+`"}`, fmt.Sprintf("%d", nowMs+100), "120000", prefix+"-p3").Result()

	// Note: with 2 players already in ZSET, next EnqueueMatch (p2 at nowMs) makes count=3 >= 2, popping p1(t-100) & p2(t) and leaving p3(t+100) residual!
	r2, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     gameID,
		PlayerID:   prefix + "-p2",
		Mode:       mode,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r2.Status != "matched" {
		t.Fatalf("expected p2 matched, got %+v err=%v", r2, err)
	}

	// Residual p3 polls using oldQID: must NOT get player_not_in_match; must still see queued with rotated queue_id!
	st3, err := svcB.matchmaker.QueueStatusContext(ctx, gameID, oldQID, prefix+"-p3")
	if err != nil {
		t.Fatalf("residual player QueueStatus failed: %v", err)
	}
	if st3.Status != "queued" || st3.QueueID == "" || st3.QueueID == oldQID {
		t.Fatalf("expected residual player queued under rotated queue_id, got %+v", st3)
	}

	// p4 joins -> matches with p3. Polling with EITHER oldQID or rotated st3.QueueID returns p3's matched ticket!
	r4, err := svcB.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     gameID,
		PlayerID:   prefix + "-p4",
		Mode:       mode,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r4.Status != "matched" {
		t.Fatalf("expected p4 matched with p3, got %+v err=%v", r4, err)
	}
	st3Matched, err := svcA.matchmaker.QueueStatusContext(ctx, gameID, oldQID, prefix+"-p3")
	if err != nil || st3Matched.Status != "matched" || st3Matched.RoomID != r4.RoomID || st3Matched.Ticket == "" {
		t.Fatalf("expected p3 matched ticket via oldQID after rotation, got %+v err=%v", st3Matched, err)
	}
}

func TestRedisMatchmakerRealRedisLua(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set; skipping real Redis 7.4 Lua integration test")
	}
	rdb := newTestRedisClient(t, addr)
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("FlushDB failed: %v", err)
	}
	runLaunchingWindowTest(t, addr, "real-launch")
	runResidualPlayerRotationTest(t, addr, "real-rot")
}

func TestRedisMatchmakerBackToBackMatchDoesNotReturnStaleTicket(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdbA := newTestRedisClient(t, srv.ln.Addr().String())
	rdbB := newTestRedisClient(t, srv.ln.Addr().String())

	secret := []byte("0123456789abcdef0123456789abcdef")
	svcA := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbA,
		InstanceID:   "api-b2b-a",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcA.Close()

	svcB := New(ServiceConfig{
		Settler:      newFakeSettler(),
		Telemetry:    telemetry.New(),
		Redis:        rdbB,
		InstanceID:   "api-b2b-b",
		TicketSecret: secret,
		TickInterval: 20 * time.Millisecond,
		Sandbox:      true,
	})
	defer svcB.Close()

	ctx := context.Background()
	r1, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "b2b-sky-island",
		PlayerID:   "b2b-p1",
		Mode:       ModeArenaV1,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r1.Status != "queued" {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}

	r2, err := svcB.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "b2b-sky-island",
		PlayerID:   "b2b-p2",
		Mode:       ModeArenaV1,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r2.Status != "matched" || r2.RoomID == "" {
		t.Fatalf("unexpected r2: %+v err=%v", r2, err)
	}
	room1 := r2.RoomID

	m1, err := svcB.matchmaker.QueueStatusContext(ctx, "b2b-sky-island", r1.QueueID, "b2b-p1")
	if err != nil || m1.Status != "matched" || m1.RoomID != room1 {
		t.Fatalf("expected p1 matched into room1=%s, got %+v err=%v", room1, m1, err)
	}

	// Re-queue p1 immediately within assignmentTTL: must NOT return stale room1 ticket.
	rNext, err := svcA.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "b2b-sky-island",
		PlayerID:   "b2b-p1",
		Mode:       ModeArenaV1,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || rNext.Status != "queued" || rNext.QueueID == "" || rNext.QueueID == r1.QueueID {
		t.Fatalf("expected fresh queued entry for p1 match 2, got %+v err=%v", rNext, err)
	}

	pollNext, err := svcB.matchmaker.QueueStatusContext(ctx, "b2b-sky-island", rNext.QueueID, "b2b-p1")
	if err != nil {
		t.Fatalf("QueueStatus on match 2 failed: %v", err)
	}
	if pollNext.Status != "queued" || pollNext.RoomID != "" {
		t.Fatalf("expected queued status for match 2 without stale room1 ticket, got %+v", pollNext)
	}

	r3, err := svcB.matchmaker.EnqueueMatch(ctx, MatchRequest{
		GameID:     "b2b-sky-island",
		PlayerID:   "b2b-p3",
		Mode:       ModeArenaV1,
		MinPlayers: 2,
		MaxTicks:   20,
	})
	if err != nil || r3.Status != "matched" || r3.RoomID == "" || r3.RoomID == room1 {
		t.Fatalf("expected p3 matched into a new room != %s, got %+v err=%v", room1, r3, err)
	}

	m2, err := svcA.matchmaker.QueueStatusContext(ctx, "b2b-sky-island", rNext.QueueID, "b2b-p1")
	if err != nil || m2.Status != "matched" || m2.RoomID != r3.RoomID || m2.RoomID == room1 {
		t.Fatalf("expected p1 matched into new room=%s (not %s), got %+v err=%v", r3.RoomID, room1, m2, err)
	}
}


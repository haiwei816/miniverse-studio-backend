package gamebackend

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"miniverse/backend/internal/rulepb"
)

type rtSettleMatchRow struct {
	verified *bool
}

type rtSettleBoard struct {
	mode     string
	startsAt int64
	endsAt   int64
	frozen   bool
	settled  bool
}

type rtSettleFixture struct {
	mu      sync.Mutex
	matches map[string]rtSettleMatchRow
	scores  map[string]int64
	grants  []string
	items   map[string]bool
	boards  map[string]rtSettleBoard
}

func newRTSettleFixture() *rtSettleFixture {
	return &rtSettleFixture{
		matches: map[string]rtSettleMatchRow{},
		scores:  map[string]int64{},
		items:   map[string]bool{"sky-island/wood": true},
		boards: map[string]rtSettleBoard{
			"sky-island/arena/live": {mode: "max", startsAt: 1, endsAt: 4102444800, frozen: false, settled: false},
		},
	}
}

func (f *rtSettleFixture) Connect(context.Context) (driver.Conn, error) {
	return &rtSettleConn{f: f}, nil
}
func (*rtSettleFixture) Driver() driver.Driver { return rtSettleDriver{} }

type rtSettleDriver struct{}
type rtSettleConn struct{ f *rtSettleFixture }
type rtSettleTx struct{}
type rtSettleRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func (rtSettleDriver) Open(string) (driver.Conn, error)      { return nil, errors.New("use connector") }
func (*rtSettleConn) Prepare(string) (driver.Stmt, error)     { return nil, errors.New("unsupported") }
func (*rtSettleConn) Close() error                            { return nil }
func (*rtSettleConn) Begin() (driver.Tx, error)               { return rtSettleTx{}, nil }
func (rtSettleTx) Commit() error                              { return nil }
func (rtSettleTx) Rollback() error                            { return nil }
func (r *rtSettleRows) Columns() []string                     { return r.cols }
func (*rtSettleRows) Close() error                            { return nil }
func (r *rtSettleRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

func (c *rtSettleConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	switch {
	case strings.HasPrefix(q, "SELECT 1 FROM realtime_matches"):
		id, _ := args[0].Value.(string)
		if _, ok := c.f.matches[id]; ok {
			return &rtSettleRows{cols: []string{"1"}, values: [][]driver.Value{{int64(1)}}}, nil
		}
		return &rtSettleRows{cols: []string{"1"}}, nil
	case strings.HasPrefix(q, "SELECT mode,starts_at,ends_at,frozen,settled FROM boards"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string) + "/" + args[2].Value.(string)
		b, ok := c.f.boards[k]
		if !ok {
			return &rtSettleRows{cols: []string{"mode", "starts_at", "ends_at", "frozen", "settled"}}, nil
		}
		return &rtSettleRows{
			cols:   []string{"mode", "starts_at", "ends_at", "frozen", "settled"},
			values: [][]driver.Value{{b.mode, b.startsAt, b.endsAt, b.frozen, b.settled}},
		}, nil
	case strings.HasPrefix(q, "SELECT score,reached_at FROM scores"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string) + "/" + args[2].Value.(string) + "/" + args[3].Value.(string)
		v := c.f.scores[k]
		return &rtSettleRows{cols: []string{"score", "reached_at"}, values: [][]driver.Value{{v, int64(123456)}}}, nil
	case strings.HasPrefix(q, "SELECT COUNT(*) FROM items"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string)
		var n int64
		if c.f.items[k] {
			n = 1
		}
		return &rtSettleRows{cols: []string{"c"}, values: [][]driver.Value{{n}}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *rtSettleConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	switch {
	case strings.HasPrefix(q, "INSERT IGNORE INTO realtime_matches"):
		id := args[0].Value.(string)
		if _, exists := c.f.matches[id]; exists {
			return driver.RowsAffected(0), nil
		}
		var verPtr *bool
		if b, ok := args[9].Value.(bool); ok {
			cp := b
			verPtr = &cp
		}
		c.f.matches[id] = rtSettleMatchRow{verified: verPtr}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO scores"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string) + "/" + args[2].Value.(string) + "/" + args[3].Value.(string)
		sc := args[4].Value.(int64)
		cur, exists := c.f.scores[k]
		switch {
		case strings.Contains(q, "LEAST(score,VALUES(score))"):
			if !exists || sc < cur {
				c.f.scores[k] = sc
			}
		case strings.Contains(q, "score+VALUES(score)"):
			next := cur + sc
			if next > 1000000000 {
				next = 1000000000
			}
			c.f.scores[k] = next
		default:
			if !exists || sc > cur {
				c.f.scores[k] = sc
			}
		}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT IGNORE INTO grants"):
		c.f.grants = append(c.f.grants, args[3].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT IGNORE INTO mail"):
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected exec: " + q)
	}
}

type arenaStubRuleCore struct {
	rulepb.UnimplementedRuleCoreServer
	score int64
	hash  uint64
}

func (a arenaStubRuleCore) Replay(_ context.Context, req *rulepb.ReplayRequest) (*rulepb.ReplayResult, error) {
	if len(req.Actions) > 0 && a.hash != 0 && a.score != 0 {
		// Explicit fixed stub override when tests configure golden values.
		return &rulepb.ReplayResult{Valid: true, Score: a.score, StateHash: a.hash, Finished: true, Victory: true}, nil
	}
	valid, _, _, maxScore, hash := replayArenaV1(req.Seed, req.Actions)
	return &rulepb.ReplayResult{Valid: valid, Score: maxScore, StateHash: hash, Finished: true, Victory: maxScore > 0}, nil
}

func makeArenaTestMatch(seed uint32, playerCount, ticks int) (actionLog []uint32, sortedScores []int64, maxScore int64, hash uint64) {
	actionLog = make([]uint32, 1+playerCount*ticks)
	actionLog[0] = uint32(playerCount)
	valid, _, scores, best, h := replayArenaV1(seed, actionLog)
	if !valid {
		panic("failed to build deterministic arena test match")
	}
	return actionLog, scores, best, h
}

func startArenaStubRuleCore(t *testing.T, score int64, hash uint64) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	rulepb.RegisterRuleCoreServer(srv, arenaStubRuleCore{score: score, hash: hash})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func TestSettleRealtimeMatchVerificationAndScoreMonotonicity(t *testing.T) {
	const testSeed uint32 = 12345
	soloLog, _, soloScore, soloHash := makeArenaTestMatch(testSeed, 1, 2)
	twoLog, twoScores, twoMax, twoHash := makeArenaTestMatch(testSeed, 2, 2)

	t.Run("tampered result score rejected with no grant", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		dup, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID:         "mt-tamper-score",
			GameID:          "sky-island",
			RoomID:          "rm-1",
			InstanceID:      "rt-1",
			Seed:            int64(testSeed),
			TickCount:       2,
			WinnerID:        "p1",
			StateHashUint64: soloHash,
			ActionLog:       soloLog,
			Results:         []RealtimePlayerResult{{PlayerID: "p1", Score: 99999, Rank: 1}},
		})
		if err != nil || dup {
			t.Fatalf("expected clean rejection without retryable error, got dup=%v err=%v", dup, err)
		}
		row := f.matches["mt-tamper-score"]
		if row.verified == nil || *row.verified {
			t.Fatalf("expected rulecore_verified=false, got %v", row.verified)
		}
		if len(f.grants) != 0 || f.scores["sky-island/arena/live/p1"] != 0 {
			t.Fatalf("expected no grant or score update, grants=%v scores=%v", f.grants, f.scores)
		}
	})

	t.Run("tampered loser score or rank rejected with no grant", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		// Inflated loser score matching winner (or exceeding replay result).
		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-tamper-loser", GameID: "sky-island", RoomID: "rm-2", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: twoHash,
			ActionLog: twoLog,
			Results: []RealtimePlayerResult{
				{PlayerID: "p1", Score: twoMax, Rank: 1},
				{PlayerID: "p2", Score: twoScores[1] + 50, Rank: 2},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row := f.matches["mt-tamper-loser"]; row.verified == nil || *row.verified {
			t.Fatalf("expected inflated loser score rejected, got %v", row.verified)
		}
		if len(f.grants) != 0 || len(f.scores) != 0 {
			t.Fatalf("expected no grant/scores on tampered loser, grants=%v scores=%v", f.grants, f.scores)
		}

		// Negative loser score rejected.
		_, err = s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-neg-loser", GameID: "sky-island", RoomID: "rm-3", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: twoHash,
			ActionLog: twoLog,
			Results: []RealtimePlayerResult{
				{PlayerID: "p1", Score: twoMax, Rank: 1},
				{PlayerID: "p2", Score: -5, Rank: 2},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row := f.matches["mt-neg-loser"]; row.verified == nil || *row.verified {
			t.Fatalf("expected negative loser score rejected, got %v", row.verified)
		}

		// Out-of-order ranks rejected.
		_, err = s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-bad-rank", GameID: "sky-island", RoomID: "rm-4", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: twoHash,
			ActionLog: twoLog,
			Results: []RealtimePlayerResult{
				{PlayerID: "p1", Score: twoMax, Rank: 2},
				{PlayerID: "p2", Score: twoScores[1], Rank: 1},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row := f.matches["mt-bad-rank"]; row.verified == nil || *row.verified {
			t.Fatalf("expected out-of-order ranks rejected, got %v", row.verified)
		}

		// Verify player-ID swap against roster index is rejected when scores differ.
		var swapSeed uint32
		var swapLog []uint32
		var swapByIdx []int64
		var swapHash uint64
		packStep := func(dx, dy int32) uint32 {
			return uint32(uint8(int8(dx))) | (uint32(uint8(int8(dy))) << 8)
		}
		for cand := uint32(1); cand <= 200; cand++ {
			rng := cand
			xor := func() uint32 {
				rng ^= rng << 13
				rng ^= rng >> 17
				rng ^= rng << 5
				return rng
			}
			ox := int32(50 + xor()%901)
			oy := int32(50 + xor()%901)
			dx, dy := ox-150, oy-150
			if dx >= -10 && dx <= 10 && dy >= -10 && dy <= 10 {
				candLog := []uint32{2, packStep(dx, dy), 0}
				ok, byIdx, _, _, h := replayArenaV1(cand, candLog)
				if ok && byIdx[0] > 0 && byIdx[1] == 0 {
					swapSeed, swapLog, swapByIdx, swapHash = cand, candLog, byIdx, h
					break
				}
			}
		}
		if swapSeed == 0 {
			// Fallback: walk p0 up to 10 ticks toward first orb spawned at tick 0.
			rng := uint32(12345)
			xor := func() uint32 {
				rng ^= rng << 13
				rng ^= rng >> 17
				rng ^= rng << 5
				return rng
			}
			ox := int32(50 + xor()%901)
			oy := int32(50 + xor()%901)
			x, y := int32(150), int32(150)
			candLog := []uint32{2}
			for tick := 0; tick < 100; tick++ {
				dx := max(int32(-10), min(int32(10), ox-x))
				dy := max(int32(-10), min(int32(10), oy-y))
				x += dx
				y += dy
				candLog = append(candLog, packStep(dx, dy), 0)
				if (x-ox)*(x-ox)+(y-oy)*(y-oy) <= 900 {
					break
				}
			}
			ok, byIdx, _, _, h := replayArenaV1(12345, candLog)
			if !ok || byIdx[0] == byIdx[1] {
				t.Fatalf("failed to construct asymmetric 2p replay: ok=%v scores=%v", ok, byIdx)
			}
			swapSeed, swapLog, swapByIdx, swapHash = 12345, candLog, byIdx, h
		}
		_, err = s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-swap-roster", GameID: "sky-island", RoomID: "rm-swap", InstanceID: "rt-1",
			Roster: []string{"p1", "p2"},
			Seed:   int64(swapSeed), TickCount: (len(swapLog) - 1) / 2, WinnerID: "p2", StateHashUint64: swapHash,
			ActionLog: swapLog,
			Results: []RealtimePlayerResult{
				{PlayerID: "p2", Score: swapByIdx[0], Rank: 1},
				{PlayerID: "p1", Score: swapByIdx[1], Rank: 2},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row := f.matches["mt-swap-roster"]; row.verified == nil || *row.verified {
			t.Fatalf("expected swapped roster player scores rejected, got %v", row.verified)
		}
	})

	t.Run("caller supplied rulecore_verified stripped when hash mismatches", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		payload := `{"match_id":"mt-spoof-ver","game_id":"sky-island","room_id":"rm-1","instance_id":"rt-1","seed":12345,"tick_count":2,"winner_id":"p1","state_hash":"bad","state_hash_uint64":999,"action_log":[1,0,0],"rulecore_verified":true,"results":[{"player_id":"p1","score":0,"rank":1}]}`
		var in RealtimeMatchSettlement
		if err := json.Unmarshal([]byte(payload), &in); err != nil {
			t.Fatal(err)
		}
		if in.RuleCoreVerified != nil {
			t.Fatalf("expected RuleCoreVerified json:\"-\" tag to ignore caller JSON")
		}
		in.RuleCoreVerified = func() *bool { b := true; return &b }()
		_, err := s.SettleRealtimeMatch(context.Background(), in)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		row := f.matches["mt-spoof-ver"]
		if row.verified == nil || *row.verified {
			t.Fatalf("expected rejected rulecore_verified=false, got %v", row.verified)
		}
		if len(f.grants) != 0 {
			t.Fatalf("expected no grants on mismatched hash, got %v", f.grants)
		}
	})

	t.Run("high score followed by lower score preserves high score", func(t *testing.T) {
		f := newRTSettleFixture()
		f.scores["sky-island/arena/live/p1"] = 80
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-lo", GameID: "sky-island", RoomID: "rm-1", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: soloHash,
			ActionLog: soloLog, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: soloScore, Rank: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.scores["sky-island/arena/live/p1"]; got != 80 {
			t.Fatalf("expected max score 80 preserved, got %d", got)
		}
	})

	t.Run("solo 1-player practice records score without item grant", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-solo", GameID: "sky-island", RoomID: "rm-solo", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: soloHash,
			ActionLog: soloLog, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: soloScore, Rank: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(f.grants) != 0 {
			t.Fatalf("expected zero item grants for 1-player solo practice, got %v", f.grants)
		}
		if _, exists := f.scores["sky-island/arena/live/p1"]; !exists {
			t.Fatalf("expected solo score persisted, got %v", f.scores)
		}
	})

	t.Run("2-player match grants winner reward", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 0, 0)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-2p", GameID: "sky-island", RoomID: "rm-2p", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: twoHash,
			ActionLog: twoLog,
			Results: []RealtimePlayerResult{
				{PlayerID: "p1", Score: twoScores[0], Rank: 1},
				{PlayerID: "p2", Score: twoScores[1], Rank: 2},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(f.grants) != 1 || f.grants[0] != "rt:mt-2p" {
			t.Fatalf("expected rt:mt-2p winner grant for 2p match, got %v", f.grants)
		}
	})

	t.Run("min/sum boards update and closed/settled boards skip updates", func(t *testing.T) {
		// min board keeps smaller score
		fMin := newRTSettleFixture()
		fMin.boards["sky-island/arena/live"] = rtSettleBoard{mode: "min", startsAt: 1, endsAt: 4102444800}
		fMin.scores["sky-island/arena/live/host"] = 200
		dbMin := sql.OpenDB(fMin)
		defer dbMin.Close()
		sMin := New(dbMin, false)
		defer sMin.Close()
		_, err := sMin.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			Mode: "relay-v1", MatchID: "mt-min", GameID: "sky-island", RoomID: "rm-min", WinnerID: "host",
			Roster:  []string{"host", "peer1"},
			Results: []RealtimePlayerResult{{PlayerID: "host", Score: 120, Rank: 1}, {PlayerID: "peer1", Score: 80, Rank: 2}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := fMin.scores["sky-island/arena/live/host"]; got != 120 {
			t.Fatalf("expected min board updated to 120, got %d", got)
		}

		// sum board accumulates score
		fSum := newRTSettleFixture()
		fSum.boards["sky-island/arena/live"] = rtSettleBoard{mode: "sum", startsAt: 1, endsAt: 4102444800}
		fSum.scores["sky-island/arena/live/host"] = 50
		dbSum := sql.OpenDB(fSum)
		defer dbSum.Close()
		sSum := New(dbSum, false)
		defer sSum.Close()
		_, err = sSum.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			Mode: "relay-v1", MatchID: "mt-sum", GameID: "sky-island", RoomID: "rm-sum", WinnerID: "host",
			Roster:  []string{"host", "peer1"},
			Results: []RealtimePlayerResult{{PlayerID: "host", Score: 120, Rank: 1}, {PlayerID: "peer1", Score: 80, Rank: 2}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := fSum.scores["sky-island/arena/live/host"]; got != 170 {
			t.Fatalf("expected sum board accumulated to 170, got %d", got)
		}

		// expired or settled board does not update scores
		for _, tc := range []struct {
			name  string
			board rtSettleBoard
		}{
			{"expired", rtSettleBoard{mode: "max", startsAt: 1, endsAt: 100}},
			{"settled", rtSettleBoard{mode: "max", startsAt: 1, endsAt: 4102444800, settled: true}},
		} {
			fClosed := newRTSettleFixture()
			fClosed.boards["sky-island/arena/live"] = tc.board
			dbClosed := sql.OpenDB(fClosed)
			sClosed := New(dbClosed, false)
			_, err := sClosed.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-" + tc.name, GameID: "sky-island", RoomID: "rm-closed", WinnerID: "host",
				Roster:  []string{"host", "peer1"},
				Results: []RealtimePlayerResult{{PlayerID: "host", Score: 120, Rank: 1}, {PlayerID: "peer1", Score: 80, Rank: 2}},
			})
			_ = sClosed.Close()
			_ = dbClosed.Close()
			if err != nil {
				t.Fatalf("%s: unexpected err %v", tc.name, err)
			}
			if len(fClosed.scores) != 0 {
				t.Fatalf("%s: expected no score updates, got %v", tc.name, fClosed.scores)
			}
		}
	})

	t.Run("rulecore unreachable outside sandbox returns 503", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = "127.0.0.1:1" // closed port
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-down", GameID: "sky-island", RoomID: "rm-1", InstanceID: "rt-1",
			Seed: int64(testSeed), TickCount: 2, WinnerID: "p1", StateHashUint64: soloHash,
			ActionLog: soloLog, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: soloScore, Rank: 1}},
		})
		var prob Problem
		if !errors.As(err, &prob) || prob.Status != 503 || prob.Code != "rulecore_unavailable_settlement_deferred" {
			t.Fatalf("expected 503 rulecore_unavailable_settlement_deferred, got %v", err)
		}
	})

	t.Run("relay-v1 settles without action log, validates roster/ranks/scores, preserves idempotency", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		defer s.Close()

		for _, badCase := range []struct {
			name string
			in   RealtimeMatchSettlement
		}{
			{"empty winner", RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-r-bad1", GameID: "sky-island", RoomID: "rm-r",
				Results: []RealtimePlayerResult{{PlayerID: "host", Score: 10, Rank: 1}},
			}},
			{"empty results", RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-r-bad2", GameID: "sky-island", RoomID: "rm-r", WinnerID: "host",
			}},
			{"negative score", RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-r-bad3", GameID: "sky-island", RoomID: "rm-r", WinnerID: "host",
				Results: []RealtimePlayerResult{{PlayerID: "host", Score: -1, Rank: 1}},
			}},
			{"non-monotonic rank", RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-r-bad4", GameID: "sky-island", RoomID: "rm-r", WinnerID: "host",
				Results: []RealtimePlayerResult{{PlayerID: "host", Score: 10, Rank: 1}, {PlayerID: "peer1", Score: 5, Rank: 1}},
			}},
			{"player not in roster", RealtimeMatchSettlement{
				Mode: "relay-v1", MatchID: "mt-r-bad5", GameID: "sky-island", RoomID: "rm-r", WinnerID: "intruder",
				Roster:  []string{"host", "peer1"},
				Results: []RealtimePlayerResult{{PlayerID: "intruder", Score: 100, Rank: 1}, {PlayerID: "host", Score: 10, Rank: 2}},
			}},
		} {
			if _, err := s.SettleRealtimeMatch(context.Background(), badCase.in); err == nil {
				t.Fatalf("relay-v1 %s: expected 400 error", badCase.name)
			}
		}

		in := RealtimeMatchSettlement{
			Mode:       "relay-v1",
			MatchID:    "mt-relay-1",
			GameID:     "sky-island",
			RoomID:     "rm-relay-1",
			InstanceID: "rt-1",
			Roster:     []string{"host", "peer1"},
			WinnerID:   "host",
			Results: []RealtimePlayerResult{
				{PlayerID: "host", Score: 120, Rank: 1},
				{PlayerID: "peer1", Score: 80, Rank: 2},
			},
			RewardItem:   "diamond",
			WinnerReward: 999999,
		}
		dup, err := s.SettleRealtimeMatch(context.Background(), in)
		if err != nil || dup {
			t.Fatalf("expected clean relay settlement, got dup=%v err=%v", dup, err)
		}
		row := f.matches["mt-relay-1"]
		if row.verified != nil {
			t.Fatalf("expected rulecore_verified=nil for relay-v1, got %v", *row.verified)
		}
		if len(f.grants) != 1 || f.grants[0] != "rt:mt-relay-1" {
			t.Fatalf("expected single winner grant rt:mt-relay-1, got %v", f.grants)
		}

		// Replaying same match_id is idempotent.
		dup2, err := s.SettleRealtimeMatch(context.Background(), in)
		if err != nil || !dup2 {
			t.Fatalf("expected duplicate=true on replay, got dup=%v err=%v", dup2, err)
		}
		if len(f.grants) != 1 {
			t.Fatalf("expected no duplicate grant on replay, got %v", f.grants)
		}

		// Default/arena mode without ActionLog still rejects with 400 missing_action_log.
		_, err = s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-arena-no-log",
			GameID:  "sky-island",
			RoomID:  "rm-arena-1",
			Results: []RealtimePlayerResult{{PlayerID: "p1", Score: 10, Rank: 1}},
		})
		var prob Problem
		if !errors.As(err, &prob) || prob.Status != 400 || prob.Code != "missing_action_log" {
			t.Fatalf("expected 400 missing_action_log for arena without action_log, got %v", err)
		}
	})
}

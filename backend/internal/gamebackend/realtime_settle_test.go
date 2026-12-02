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

type rtSettleFixture struct {
	mu      sync.Mutex
	matches map[string]rtSettleMatchRow
	scores  map[string]int64
	grants  []string
	items   map[string]bool
	boards  map[string]struct{ mode string; frozen bool }
}

func newRTSettleFixture() *rtSettleFixture {
	return &rtSettleFixture{
		matches: map[string]rtSettleMatchRow{},
		scores:  map[string]int64{},
		items:   map[string]bool{"sky-island/wood": true},
		boards:  map[string]struct{ mode string; frozen bool }{"sky-island/arena/live": {mode: "max", frozen: false}},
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
	case strings.HasPrefix(q, "SELECT mode,frozen FROM boards"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string) + "/" + args[2].Value.(string)
		b, ok := c.f.boards[k]
		if !ok {
			return &rtSettleRows{cols: []string{"mode", "frozen"}}, nil
		}
		return &rtSettleRows{cols: []string{"mode", "frozen"}, values: [][]driver.Value{{b.mode, b.frozen}}}, nil
	case strings.HasPrefix(q, "SELECT score FROM scores"):
		k := args[0].Value.(string) + "/" + args[1].Value.(string) + "/" + args[2].Value.(string) + "/" + args[3].Value.(string)
		v := c.f.scores[k]
		return &rtSettleRows{cols: []string{"score"}, values: [][]driver.Value{{v}}}, nil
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
		if sc > c.f.scores[k] {
			c.f.scores[k] = sc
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
	return &rulepb.ReplayResult{Valid: true, Score: a.score, StateHash: a.hash, Finished: true, Victory: true}, nil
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
	const goldenHash uint64 = 3442991113727572787

	t.Run("tampered result score rejected with no grant", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 30, goldenHash)
		defer s.Close()

		dup, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID:         "mt-tamper-score",
			GameID:          "sky-island",
			RoomID:          "rm-1",
			InstanceID:      "rt-1",
			Seed:            12345,
			TickCount:       2,
			WinnerID:        "p1",
			StateHashUint64: goldenHash,
			ActionLog:       []uint32{1, 0, 0},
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

	t.Run("caller supplied rulecore_verified stripped when hash mismatches", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 30, goldenHash)
		defer s.Close()

		payload := `{"match_id":"mt-spoof-ver","game_id":"sky-island","room_id":"rm-1","instance_id":"rt-1","seed":1,"tick_count":2,"winner_id":"p1","state_hash":"bad","state_hash_uint64":999,"action_log":[1,0,0],"rulecore_verified":true,"results":[{"player_id":"p1","score":30,"rank":1}]}`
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
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 80, goldenHash)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-hi", GameID: "sky-island", RoomID: "rm-1", InstanceID: "rt-1",
			Seed: 1, TickCount: 2, WinnerID: "p1", StateHashUint64: goldenHash,
			ActionLog: []uint32{1, 0, 0}, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: 80, Rank: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		s.RuleCoreAddr = startArenaStubRuleCore(t, 20, goldenHash)
		_, err = s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-lo", GameID: "sky-island", RoomID: "rm-1", InstanceID: "rt-1",
			Seed: 2, TickCount: 2, WinnerID: "p1", StateHashUint64: goldenHash,
			ActionLog: []uint32{1, 0, 0}, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: 20, Rank: 1}},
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
		s.RuleCoreAddr = startArenaStubRuleCore(t, 25, goldenHash)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-solo", GameID: "sky-island", RoomID: "rm-solo", InstanceID: "rt-1",
			Seed: 1, TickCount: 2, WinnerID: "p1", StateHashUint64: goldenHash,
			ActionLog: []uint32{1, 0, 0}, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: 25, Rank: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(f.grants) != 0 {
			t.Fatalf("expected zero item grants for 1-player solo practice, got %v", f.grants)
		}
		if got := f.scores["sky-island/arena/live/p1"]; got != 25 {
			t.Fatalf("expected solo score 25 persisted, got %d", got)
		}
	})

	t.Run("2-player match grants winner reward", func(t *testing.T) {
		f := newRTSettleFixture()
		db := sql.OpenDB(f)
		defer db.Close()
		s := New(db, false)
		s.RuleCoreAddr = startArenaStubRuleCore(t, 50, goldenHash)
		defer s.Close()

		_, err := s.SettleRealtimeMatch(context.Background(), RealtimeMatchSettlement{
			MatchID: "mt-2p", GameID: "sky-island", RoomID: "rm-2p", InstanceID: "rt-1",
			Seed: 1, TickCount: 1, WinnerID: "p1", StateHashUint64: goldenHash,
			ActionLog: []uint32{2, 0, 0},
			Results: []RealtimePlayerResult{
				{PlayerID: "p1", Score: 50, Rank: 1},
				{PlayerID: "p2", Score: 10, Rank: 2},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(f.grants) != 1 || f.grants[0] != "rt:mt-2p" {
			t.Fatalf("expected rt:mt-2p winner grant for 2p match, got %v", f.grants)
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
			Seed: 1, TickCount: 2, WinnerID: "p1", StateHashUint64: goldenHash,
			ActionLog: []uint32{1, 0, 0}, Results: []RealtimePlayerResult{{PlayerID: "p1", Score: 10, Rank: 1}},
		})
		var prob Problem
		if !errors.As(err, &prob) || prob.Status != 503 || prob.Code != "rulecore_unavailable_settlement_deferred" {
			t.Fatalf("expected 503 rulecore_unavailable_settlement_deferred, got %v", err)
		}
	})
}

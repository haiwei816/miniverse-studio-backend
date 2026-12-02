package gamebackend

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"miniverse/backend/internal/lock"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type boardLockFixture struct {
	boardQueries []string
	settleFence  uint64
	settled      bool
	requests     map[string]struct{ creator, state, kind, payload string }
}

type boardLockConn struct{ f *boardLockFixture }
type boardLockDriver struct{}
type boardLockTx struct{}
type boardLockRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func (f *boardLockFixture) Connect(context.Context) (driver.Conn, error) {
	return &boardLockConn{f}, nil
}
func (*boardLockFixture) Driver() driver.Driver            { return boardLockDriver{} }
func (boardLockDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }
func (*boardLockConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (*boardLockConn) Close() error              { return nil }
func (*boardLockConn) Begin() (driver.Tx, error) { return boardLockTx{}, nil }
func (boardLockTx) Commit() error                { return nil }
func (boardLockTx) Rollback() error              { return nil }
func (c *boardLockConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "FROM sessions"):
		return &boardLockRows{cols: []string{"player_id"}, values: [][]driver.Value{{"player-1"}}}, nil
	case strings.Contains(q, "FROM games"):
		return &boardLockRows{cols: []string{"active"}, values: [][]driver.Value{{true}}}, nil
	case strings.Contains(q, "FROM rule_boards"):
		return &boardLockRows{cols: []string{"c"}, values: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(q, "FROM boards"):
		c.f.boardQueries = append(c.f.boardQueries, q)
		if strings.Contains(q, "SELECT mode,starts_at,ends_at,frozen") {
			return &boardLockRows{cols: []string{"mode", "starts_at", "ends_at", "frozen"}, values: [][]driver.Value{{"max", int64(1), int64(4102444800), false}}}, nil
		}
		if strings.Contains(q, "SELECT mode,settled,item,reward_amount,ends_at,settle_fence") {
			return &boardLockRows{cols: []string{"mode", "settled", "item", "reward_amount", "ends_at", "settle_fence"}, values: [][]driver.Value{{"max", c.f.settled, "wood", int64(5), int64(1), int64(c.f.settleFence)}}}, nil
		}
		return nil, errors.New("unexpected boards query: " + q)
	case strings.Contains(q, "FROM gm_sessions"):
		return &boardLockRows{cols: []string{"id", "role", "salt"}, values: [][]driver.Value{{"rev-1", "reviewer", "prod-salt"}}}, nil
	case strings.Contains(q, "FROM gm_access"):
		return &boardLockRows{cols: []string{"c"}, values: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "FROM gm_requests"):
		req, ok := c.f.requests["req-ss-1"]
		if !ok {
			return &boardLockRows{cols: []string{"kind", "payload"}}, nil
		}
		if strings.Contains(q, "SELECT creator,state,kind,payload") {
			return &boardLockRows{cols: []string{"creator", "state", "kind", "payload"}, values: [][]driver.Value{{req.creator, req.state, req.kind, []byte(req.payload)}}}, nil
		}
		return &boardLockRows{cols: []string{"kind", "payload"}, values: [][]driver.Value{{req.kind, []byte(req.payload)}}}, nil
	case strings.Contains(q, "SELECT score FROM scores"):
		return &boardLockRows{cols: []string{"score"}}, nil
	case strings.Contains(q, "SELECT player_id,score,reached_at FROM scores"):
		return &boardLockRows{cols: []string{"player_id", "score", "reached_at"}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}
func (c *boardLockConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.HasPrefix(q, "UPDATE boards SET settle_fence=?"):
		newFence := uint64(args[0].Value.(int64))
		reqOldLT := uint64(args[4].Value.(int64))
		if c.f.settleFence >= reqOldLT {
			return driver.RowsAffected(0), nil
		}
		c.f.settleFence = newFence
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE boards SET frozen=TRUE,settled=TRUE"):
		c.f.settled = true
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE gm_requests SET state=?"),
		strings.HasPrefix(q, "INSERT INTO audits("),
		strings.HasPrefix(q, "INSERT IGNORE INTO score_events("),
		strings.HasPrefix(q, "INSERT INTO scores("):
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected exec: " + q)
	}
}
func (r *boardLockRows) Columns() []string { return r.cols }
func (*boardLockRows) Close() error        { return nil }
func (r *boardLockRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

func TestBoardScoreUsesShareLockWhileSettleUsesUpdateLock(t *testing.T) {
	f := &boardLockFixture{}
	db := sql.OpenDB(f)
	defer db.Close()
	s := New(db, true)
	mux := http.NewServeMux()
	s.boardRoutes(mux)

	scoreReq := httptest.NewRequest("POST", "/v1/games/sky-island/boards/weekly/s1/scores", strings.NewReader(`{"request_id":"r1","score":42}`))
	scoreReq.SetPathValue("game", "sky-island")
	scoreReq.SetPathValue("board", "weekly")
	scoreReq.SetPathValue("season", "s1")
	scoreReq.Header.Set("Authorization", "Bearer tok")
	scoreRes := httptest.NewRecorder()
	mux.ServeHTTP(scoreRes, scoreReq)
	if scoreRes.Code != 200 {
		t.Fatalf("score status=%d body=%s", scoreRes.Code, scoreRes.Body.String())
	}
	if len(f.boardQueries) != 1 || !strings.Contains(f.boardQueries[0], "FOR SHARE") || strings.Contains(f.boardQueries[0], "FOR UPDATE") {
		t.Fatalf("score submission did not use FOR SHARE lock: %v", f.boardQueries)
	}

	settleReq := httptest.NewRequest("POST", "/v1/games/sky-island/boards/weekly/s1/settle", strings.NewReader(`{}`))
	settleReq.SetPathValue("game", "sky-island")
	settleReq.SetPathValue("board", "weekly")
	settleReq.SetPathValue("season", "s1")
	settleReq.Header.Set("Authorization", "Bearer tok")
	settleRes := httptest.NewRecorder()
	mux.ServeHTTP(settleRes, settleReq)
	if settleRes.Code != 200 {
		t.Fatalf("settle status=%d body=%s", settleRes.Code, settleRes.Body.String())
	}
	if len(f.boardQueries) != 2 || !strings.Contains(f.boardQueries[1], "FOR UPDATE") {
		t.Fatalf("settle did not use FOR UPDATE lock: %v", f.boardQueries)
	}
}

func TestSettleBoardTxRejectsStaleFencingToken(t *testing.T) {
	f := &boardLockFixture{}
	db := sql.OpenDB(f)
	defer db.Close()

	// Holder with newer fencing token 2 settles first and persists settled=true.
	tx2, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := settleBoardTx(context.Background(), tx2, "sky-island", "weekly", "s1", 2); err != nil {
		t.Fatalf("settle with fence=2 failed: %v", err)
	}
	_ = tx2.Commit()
	if !f.settled {
		t.Fatal("expected board settled=true after fence=2 commit")
	}

	// Delayed holder with stale fencing token 1 arrives AFTER settled=true and must still get errStaleFence.
	tx1, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = settleBoardTx(context.Background(), tx1, "sky-island", "weekly", "s1", 1)
	_ = tx1.Rollback()
	if !errors.Is(err, errStaleFence) {
		t.Fatalf("expected errStaleFence for stale token 1 even after settled=true, got %v", err)
	}

	// Newer fencing token 3 returns nil idempotently when board is already settled.
	tx3, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = settleBoardTx(context.Background(), tx3, "sky-island", "weekly", "s1", 3)
	_ = tx3.Rollback()
	if err != nil {
		t.Fatalf("expected idempotent nil for newer token 3, got %v", err)
	}
}

type stubFencingStore struct{ token uint64 }

func (s *stubFencingStore) SetNX(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (s *stubFencingStore) Renew(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (s *stubFencingStore) Unlock(context.Context, string, string) (bool, error) {
	return true, nil
}
func (s *stubFencingStore) AcquireFenced(context.Context, string, string, time.Duration) (bool, uint64, error) {
	s.token++
	return true, s.token, nil
}

func TestGMApproveSeasonSettleUsesFencingLock(t *testing.T) {
	f := &boardLockFixture{
		requests: map[string]struct{ creator, state, kind, payload string }{
			"req-ss-1": {
				creator: "op-1",
				state:   "pending",
				kind:    "season_settle",
				payload: `{"board":"weekly","season":"s1"}`,
			},
		},
	}
	db := sql.OpenDB(f)
	defer db.Close()
	var store lock.FencingStore = &stubFencingStore{token: 6}
	s := New(db, false)
	s.LockStore = store
	mux := http.NewServeMux()
	s.operationsRoutes(mux)

	req := httptest.NewRequest("POST", "/gm/games/sky-island/requests/req-ss-1/approve", strings.NewReader(`{"reason":"settle now"}`))
	req.SetPathValue("game", "sky-island")
	req.SetPathValue("request", "req-ss-1")
	req.Header.Set("Authorization", "Bearer gm-tok")
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != 200 {
		t.Fatalf("approve season_settle failed: status=%d body=%s", res.Code, res.Body.String())
	}
	if f.settleFence != 7 || !f.settled {
		t.Fatalf("expected settle_fence=7 and settled=true, got fence=%d settled=%v", f.settleFence, f.settled)
	}
}

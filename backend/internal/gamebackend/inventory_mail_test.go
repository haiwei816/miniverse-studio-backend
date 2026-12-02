package gamebackend

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type imMailRow struct {
	id        string
	title     string
	item      string
	amount    int64
	expiresAt int64
	createdAt int64
	claimed   bool
	readAt    int64
	deletedAt int64
}

type imLedgerRow struct {
	id          int64
	item        string
	delta       int64
	balance     int64
	reason      string
	businessKey string
	createdAt   int64
}

type imInvReq struct {
	item   string
	amount int64
	result *int64
}

type imFixture struct {
	mu           sync.Mutex
	role         string
	items        map[string]string // id -> required_activity_id
	activities   map[string]struct{ active bool; config []byte }
	inventory    map[string]int64
	debts        map[string]int64
	invReqs      map[string]*imInvReq
	ledger       []imLedgerRow
	mails        map[string]*imMailRow
	progress     map[string]int64
	grantsCount  int
	auditsCount  int
	nextLedgerID int64
}

func newIMFixture() *imFixture {
	now := time.Now().Unix()
	openCfg, _ := json.Marshal(Activity{
		ID: "act-open", Version: 1, Kind: "cumulative", Event: "visit",
		Target: 3, Starts: now - 3600, Ends: now + 3600, ClientAllowed: true,
		Item: "wood", Amount: 5,
	})
	closedCfg, _ := json.Marshal(Activity{
		ID: "act-closed", Version: 1, Kind: "cumulative", Event: "visit",
		Target: 3, Starts: now - 7200, Ends: now - 3600, ClientAllowed: true,
		Item: "wood", Amount: 5,
	})
	return &imFixture{
		role: "admin",
		items: map[string]string{
			"wood":        "",
			"gem":         "",
			"gated-open":  "act-open",
			"gated-close": "act-closed",
		},
		activities: map[string]struct{ active bool; config []byte }{
			"act-open":   {active: true, config: openCfg},
			"act-closed": {active: false, config: closedCfg},
		},
		inventory: map[string]int64{"wood": 10, "gated-open": 5, "gated-close": 5},
		debts:     map[string]int64{"gem": 15},
		invReqs:   map[string]*imInvReq{},
		mails: map[string]*imMailRow{
			"m1": {id: "m1", title: "Gift 1", item: "wood", amount: 4, expiresAt: now + 3600, createdAt: 100},
			"m2": {id: "m2", title: "Gift 2", item: "gem", amount: 6, expiresAt: now + 3600, createdAt: 101},
			"m3": {id: "m3", title: "Gift 3", item: "gem", amount: 12, expiresAt: now + 3600, createdAt: 102},
			"m4": {id: "m4", title: "Expired", item: "wood", amount: 1, expiresAt: now - 10, createdAt: 99},
		},
		progress: map[string]int64{"act-open": 3},
	}
}

type imConn struct{ f *imFixture }
type imDriver struct{}
type imTx struct {
	f         *imFixture
	snapInv   map[string]int64
	snapDebts map[string]int64
	committed bool
}
type imRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (f *imFixture) Connect(context.Context) (driver.Conn, error) { return &imConn{f}, nil }
func (f *imFixture) Driver() driver.Driver                        { return imDriver{} }
func (imDriver) Open(string) (driver.Conn, error)                 { return nil, errors.New("use connector") }
func (*imConn) Prepare(string) (driver.Stmt, error)               { return nil, errors.New("unsupported") }
func (*imConn) Close() error                                      { return nil }
func (c *imConn) Begin() (driver.Tx, error)                       { return c.beginTx(), nil }
func (c *imConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.beginTx(), nil
}
func (c *imConn) beginTx() *imTx {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	tx := &imTx{
		f:         c.f,
		snapInv:   make(map[string]int64, len(c.f.inventory)),
		snapDebts: make(map[string]int64, len(c.f.debts)),
	}
	for k, v := range c.f.inventory {
		tx.snapInv[k] = v
	}
	for k, v := range c.f.debts {
		tx.snapDebts[k] = v
	}
	return tx
}
func (t *imTx) Commit() error { t.committed = true; return nil }
func (t *imTx) Rollback() error {
	if t.committed {
		return nil
	}
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.f.inventory = t.snapInv
	t.f.debts = t.snapDebts
	return nil
}

func (r *imRows) Columns() []string { return r.cols }
func (r *imRows) Close() error      { return nil }
func (r *imRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func (c *imConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "FROM sessions"):
		return &imRows{cols: []string{"player_id"}, rows: [][]driver.Value{{"player-1"}}}, nil
	case strings.Contains(q, "FROM player_bans"):
		return &imRows{cols: []string{"c"}, rows: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(q, "SELECT active FROM games"):
		return &imRows{cols: []string{"active"}, rows: [][]driver.Value{{true}}}, nil
	case strings.Contains(q, "FROM gm_sessions"):
		return &imRows{cols: []string{"id", "role", "salt"}, rows: [][]driver.Value{{"gm-1", c.f.role, "sandbox-fixture-" + c.f.role}}}, nil
	case strings.Contains(q, "FROM gm_access"):
		return &imRows{cols: []string{"c"}, rows: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "SELECT item,amount FROM inventory WHERE"):
		var rows [][]driver.Value
		for _, k := range []string{"gated-close", "gated-open", "gem", "wood"} {
			if v, ok := c.f.inventory[k]; ok {
				rows = append(rows, []driver.Value{k, v})
			}
		}
		return &imRows{cols: []string{"item", "amount"}, rows: rows}, nil
	case strings.Contains(q, "FROM items i LEFT JOIN inventory v"):
		after := args[2].Value.(string)
		var rows [][]driver.Value
		for _, k := range []string{"gated-close", "gated-open", "gem", "wood"} {
			if _, ok := c.f.items[k]; ok && k > after {
				rows = append(rows, []driver.Value{k, k + "-name", c.f.inventory[k]})
			}
		}
		return &imRows{cols: []string{"id", "name", "amount"}, rows: rows}, nil
	case strings.Contains(q, "SELECT id,name,COALESCE(required_activity_id,'') FROM items"):
		var rows [][]driver.Value
		for _, k := range []string{"gated-close", "gated-open", "gem", "wood"} {
			if reqAct, ok := c.f.items[k]; ok {
				rows = append(rows, []driver.Value{k, k + "-name", reqAct})
			}
		}
		return &imRows{cols: []string{"id", "name", "req"}, rows: rows}, nil
	case strings.Contains(q, "SELECT COALESCE(required_activity_id,'') FROM items"):
		item := args[1].Value.(string)
		req, ok := c.f.items[item]
		if !ok {
			return &imRows{cols: []string{"req"}}, nil
		}
		return &imRows{cols: []string{"req"}, rows: [][]driver.Value{{req}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM items WHERE"):
		item := args[1].Value.(string)
		var cnt int64
		if _, ok := c.f.items[item]; ok {
			cnt = 1
		}
		return &imRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM activities WHERE"):
		aid := args[1].Value.(string)
		var cnt int64
		if _, ok := c.f.activities[aid]; ok {
			cnt = 1
		}
		return &imRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT active,config FROM activities"):
		aid := args[1].Value.(string)
		act, ok := c.f.activities[aid]
		if !ok {
			return &imRows{cols: []string{"active", "config"}}, nil
		}
		return &imRows{cols: []string{"active", "config"}, rows: [][]driver.Value{{act.active, act.config}}}, nil
	case strings.Contains(q, "SELECT config FROM activities"):
		aid := args[1].Value.(string)
		act, ok := c.f.activities[aid]
		if !ok {
			return &imRows{cols: []string{"config"}}, nil
		}
		return &imRows{cols: []string{"config"}, rows: [][]driver.Value{{act.config}}}, nil
	case strings.Contains(q, "SELECT progress FROM activity_progress"):
		aid := args[2].Value.(string)
		p, ok := c.f.progress[aid]
		if !ok {
			return &imRows{cols: []string{"progress"}}, nil
		}
		return &imRows{cols: []string{"progress"}, rows: [][]driver.Value{{p}}}, nil
	case strings.Contains(q, "SELECT item,amount,result_balance FROM inventory_requests"):
		rid := args[2].Value.(string)
		req, ok := c.f.invReqs[rid]
		if !ok {
			return &imRows{cols: []string{"item", "amount", "result_balance"}}, nil
		}
		var rb any
		if req.result != nil {
			rb = *req.result
		}
		return &imRows{cols: []string{"item", "amount", "result_balance"}, rows: [][]driver.Value{{req.item, req.amount, rb}}}, nil
	case strings.Contains(q, "SELECT amount FROM inventory WHERE"):
		item := args[2].Value.(string)
		v, ok := c.f.inventory[item]
		if !ok {
			return &imRows{cols: []string{"amount"}}, nil
		}
		return &imRows{cols: []string{"amount"}, rows: [][]driver.Value{{v}}}, nil
	case strings.Contains(q, "SELECT amount FROM player_debts WHERE"):
		item := args[2].Value.(string)
		v, ok := c.f.debts[item]
		if !ok {
			return &imRows{cols: []string{"amount"}}, nil
		}
		return &imRows{cols: []string{"amount"}, rows: [][]driver.Value{{v}}}, nil
	case strings.Contains(q, "SELECT item,amount FROM player_debts"):
		var rows [][]driver.Value
		for k, v := range c.f.debts {
			if v > 0 {
				rows = append(rows, []driver.Value{k, v})
			}
		}
		return &imRows{cols: []string{"item", "amount"}, rows: rows}, nil
	case strings.Contains(q, "FROM inventory_ledger"):
		before := args[2].Value.(int64)
		var rows [][]driver.Value
		for i := len(c.f.ledger) - 1; i >= 0; i-- {
			l := c.f.ledger[i]
			if l.id < before {
				rows = append(rows, []driver.Value{l.id, l.item, l.delta, l.balance, l.reason, l.businessKey, l.createdAt})
			}
		}
		return &imRows{cols: []string{"id", "item", "delta", "balance", "reason", "business_key", "created_at"}, rows: rows}, nil
	case strings.Contains(q, "SELECT m.claimed,m.expires_at,g.item,g.amount"):
		mid := args[0].Value.(string)
		m, ok := c.f.mails[mid]
		if !ok {
			return &imRows{cols: []string{"claimed", "expires_at", "item", "amount", "del"}}, nil
		}
		return &imRows{cols: []string{"claimed", "expires_at", "item", "amount", "del"}, rows: [][]driver.Value{{m.claimed, m.expiresAt, m.item, m.amount, m.deletedAt}}}, nil
	case strings.Contains(q, "SELECT m.id,m.title,m.expires_at,m.claimed") && strings.Contains(q, "g.created_at FROM mail"):
		var rows [][]driver.Value
		for _, id := range []string{"m3", "m2", "m1", "m4"} {
			m := c.f.mails[id]
			if m.deletedAt == 0 {
				rows = append(rows, []driver.Value{m.id, m.title, m.expiresAt, m.claimed, m.readAt > 0, m.item, m.amount, m.createdAt})
			}
		}
		return &imRows{cols: []string{"id", "title", "expires_at", "claimed", "read", "item", "amount", "created_at"}, rows: rows}, nil
	case strings.Contains(q, "SELECT m.id,m.title,m.expires_at,m.claimed"):
		var rows [][]driver.Value
		for _, id := range []string{"m3", "m2", "m1"} {
			m := c.f.mails[id]
			if m.deletedAt == 0 {
				rows = append(rows, []driver.Value{m.id, m.title, m.expiresAt, m.claimed, m.readAt > 0, m.item, m.amount})
			}
		}
		return &imRows{cols: []string{"id", "title", "expires_at", "claimed", "read", "item", "amount"}, rows: rows}, nil
	case strings.Contains(q, "SELECT m.id FROM mail m"):
		now := args[2].Value.(int64)
		var rows [][]driver.Value
		for _, id := range []string{"m1", "m2", "m3"} {
			m := c.f.mails[id]
			if !m.claimed && m.expiresAt > now && m.deletedAt == 0 {
				rows = append(rows, []driver.Value{m.id})
			}
		}
		return &imRows{cols: []string{"id"}, rows: rows}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM mail m"):
		now := args[2].Value.(int64)
		var cnt int64
		for _, m := range c.f.mails {
			if !m.claimed && m.expiresAt > now && m.deletedAt == 0 {
				cnt++
			}
		}
		return &imRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT claimed,expires_at FROM mail"):
		mid := args[0].Value.(string)
		m, ok := c.f.mails[mid]
		if !ok {
			return &imRows{cols: []string{"claimed", "expires_at"}}, nil
		}
		return &imRows{cols: []string{"claimed", "expires_at"}, rows: [][]driver.Value{{m.claimed, m.expiresAt}}}, nil
	case strings.Contains(q, "SELECT COALESCE((SELECT deleted_at FROM mail_states"):
		mid := args[0].Value.(string)
		var del int64
		if m, ok := c.f.mails[mid]; ok {
			del = m.deletedAt
		}
		return &imRows{cols: []string{"deleted_at"}, rows: [][]driver.Value{{del}}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *imConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "INSERT IGNORE INTO inventory_requests"):
		rid := args[2].Value.(string)
		if _, ok := c.f.invReqs[rid]; !ok {
			c.f.invReqs[rid] = &imInvReq{item: args[3].Value.(string), amount: args[4].Value.(int64)}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE inventory_requests SET result_balance=?"):
		bal := args[0].Value.(int64)
		rid := args[3].Value.(string)
		if r, ok := c.f.invReqs[rid]; ok {
			r.result = &bal
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO inventory("):
		item := args[2].Value.(string)
		if _, ok := c.f.inventory[item]; !ok {
			c.f.inventory[item] = 0
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE inventory SET amount=?"):
		c.f.inventory[args[3].Value.(string)] = args[0].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "DELETE FROM player_debts"):
		delete(c.f.debts, args[2].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE player_debts SET amount=?"):
		c.f.debts[args[4].Value.(string)] = args[0].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO inventory_ledger"):
		c.f.nextLedgerID++
		reason := "client_consume"
		createdAt := int64(0)
		if len(args) >= 8 {
			reason = args[6].Value.(string)
			createdAt = args[7].Value.(int64)
		} else {
			createdAt = args[6].Value.(int64)
		}
		c.f.ledger = append(c.f.ledger, imLedgerRow{
			id:          c.f.nextLedgerID,
			item:        args[2].Value.(string),
			delta:       args[3].Value.(int64),
			balance:     args[4].Value.(int64),
			businessKey: args[5].Value.(string),
			reason:      reason,
			createdAt:   createdAt,
		})
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE mail SET claimed=TRUE"):
		if m, ok := c.f.mails[args[0].Value.(string)]; ok {
			m.claimed = true
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO mail_states"):
		mid := args[0].Value.(string)
		if m, ok := c.f.mails[mid]; ok {
			if strings.Contains(q, "deleted_at") {
				m.readAt = args[1].Value.(int64)
				m.deletedAt = args[2].Value.(int64)
			} else {
				m.readAt = args[1].Value.(int64)
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE items SET required_activity_id=?"):
		c.f.items[args[2].Value.(string)] = args[0].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO grants"):
		c.f.grantsCount++
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO mail("):
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO audits"):
		c.f.auditsCount++
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

func newIMServer(t *testing.T) (*Service, *imFixture, *http.ServeMux) {
	t.Helper()
	f := newIMFixture()
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })
	svc := New(db, true)
	mux := http.NewServeMux()
	svc.Routes(mux)
	return svc, f, mux
}

func doIMReq(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok-1")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestCreditInventoryAndDebtOffset(t *testing.T) {
	svc, f, _ := newIMServer(t)
	ctx := context.Background()

	if err := svc.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := creditInventory(ctx, tx, "sky-island", "player-1", "wood", 0, "k0", "r", 100); err == nil {
			t.Fatalf("expected invalid_reward_amount for 0")
		}
		// Partial debt offset: debt(gem)=15, credit 6 -> debt=9, balance=0
		bal, err := creditInventory(ctx, tx, "sky-island", "player-1", "gem", 6, "k1", "grant", 100)
		if err != nil || bal != 0 || f.debts["gem"] != 9 {
			t.Fatalf("partial offset failed: bal=%d debt=%d err=%v", bal, f.debts["gem"], err)
		}
		// Full debt offset + surplus: debt(gem)=9, credit 14 -> debt deleted, balance=5
		bal, err = creditInventory(ctx, tx, "sky-island", "player-1", "gem", 14, "k2", "grant", 101)
		if err != nil || bal != 5 || f.debts["gem"] != 0 {
			t.Fatalf("full offset failed: bal=%d debt=%d err=%v", bal, f.debts["gem"], err)
		}
		// Overflow guard
		f.inventory["overflow"] = math.MaxInt64 - 1
		if _, err := creditInventory(ctx, tx, "sky-island", "player-1", "overflow", 5, "k3", "grant", 102); err == nil {
			t.Fatalf("expected inventory_overflow")
		}
		return nil
	}); err != nil {
		t.Fatalf("tx failed: %v", err)
	}
}

func TestInventoryRoutesAndActivityGates(t *testing.T) {
	_, f, mux := newIMServer(t)

	if w := doIMReq(mux, "GET", "/v1/games/sky-island/inventory", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"wood":10`) {
		t.Fatalf("GET inventory failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/items?limit=2", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"next_cursor"`) {
		t.Fatalf("GET items paging failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/items?limit=999", ""); w.Code != 400 {
		t.Fatalf("expected 400 invalid_limit, got %d", w.Code)
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/inventory/debts", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"gem":15`) {
		t.Fatalf("GET debts failed: %d %s", w.Code, w.Body.String())
	}

	// Consume: invalid payload, unknown item, gated closed activity, gated open activity, idempotent repeat, conflict, insufficient
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"","item":"wood","amount":1}`); w.Code != 400 {
		t.Fatalf("expected 400 invalid_consumption, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r-unk","item":"missing","amount":1}`); w.Code != 400 {
		t.Fatalf("expected 400 unknown_item, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r-gate-c","item":"gated-close","amount":1}`); w.Code != 409 {
		t.Fatalf("expected 409 activity_not_open, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r-gate-o","item":"gated-open","amount":2}`); w.Code != 200 || f.inventory["gated-open"] != 3 {
		t.Fatalf("expected gated-open consume ok, got %d %s", w.Code, w.Body.String())
	}
	// Idempotent replay + conflict
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r1","item":"wood","amount":4}`); w.Code != 200 || f.inventory["wood"] != 6 {
		t.Fatalf("consume wood failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r1","item":"wood","amount":4}`); w.Code != 200 || f.inventory["wood"] != 6 {
		t.Fatalf("idempotent replay mutated balance: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r1","item":"wood","amount":9}`); w.Code != 409 {
		t.Fatalf("expected idempotency_conflict 409, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/inventory/consume", `{"request_id":"r2","item":"wood","amount":99}`); w.Code != 409 {
		t.Fatalf("expected insufficient_items 409, got %d", w.Code)
	}

	if w := doIMReq(mux, "GET", "/v1/games/sky-island/inventory/ledger?limit=1", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"next_cursor"`) {
		t.Fatalf("GET ledger failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/inventory/ledger?before=abc", ""); w.Code != 400 {
		t.Fatalf("expected 400 invalid_cursor, got %d", w.Code)
	}

	// GM item gate list & update
	if w := doIMReq(mux, "GET", "/gm/games/sky-island/items", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "gated-open") {
		t.Fatalf("GM items failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "PUT", "/gm/games/sky-island/items/wood/gate", `{"required_activity_id":"act-open","reason":"gate test"}`); w.Code != 200 || f.items["wood"] != "act-open" {
		t.Fatalf("GM item gate update failed: %d %s", w.Code, w.Body.String())
	}
	if w := doIMReq(mux, "PUT", "/gm/games/sky-island/items/wood/gate", `{"required_activity_id":"missing-act"}`); w.Code != 404 {
		t.Fatalf("expected 404 activity_not_found, got %d", w.Code)
	}
}

func TestMailRoutesCursorsAndRewards(t *testing.T) {
	_, f, mux := newIMServer(t)

	// Cursor encoding/decoding edge cases
	if c, err := decodeMailCursor(""); err != nil || c.ID != "" {
		t.Fatalf("empty cursor failed: %+v %v", c, err)
	}
	if _, err := decodeMailCursor(strings.Repeat("a", 513)); err == nil {
		t.Fatalf("expected oversized cursor error")
	}
	if _, err := decodeMailCursor("not-valid-base64!!!"); err == nil {
		t.Fatalf("expected invalid base64 cursor error")
	}
	enc := encodeMailCursor(mailCursor{Created: 123, ID: "m1"})
	dec, err := decodeMailCursor(enc)
	if err != nil || dec.Created != 123 || dec.ID != "m1" {
		t.Fatalf("cursor roundtrip failed: %+v %v", dec, err)
	}

	// Mail list & paging
	for _, filter := range []string{"all", "unread", "unclaimed"} {
		if w := doIMReq(mux, "GET", "/v1/games/sky-island/mail?filter="+filter, ""); w.Code != 200 {
			t.Fatalf("GET mail filter=%s failed: %d", filter, w.Code)
		}
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/mail?filter=bad", ""); w.Code != 400 {
		t.Fatalf("expected 400 invalid_filter, got %d", w.Code)
	}
	if w := doIMReq(mux, "GET", "/v1/games/sky-island/mail/page?limit=2", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"next_cursor"`) {
		t.Fatalf("GET mail/page failed: %d %s", w.Code, w.Body.String())
	}

	// Read, delete blocked when unclaimed, claim expired 410, claim m1, claim-all remaining, delete claimed
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/mail/m1/read", ""); w.Code != 200 {
		t.Fatalf("read m1 failed: %d", w.Code)
	}
	if w := doIMReq(mux, "DELETE", "/v1/games/sky-island/mail/m1", ""); w.Code != 409 {
		t.Fatalf("expected 409 unclaimed_attachment, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/mail/m4/claim", ""); w.Code != 410 {
		t.Fatalf("expected 410 mail_expired, got %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/mail/m1/claim", ""); w.Code != 200 || f.inventory["wood"] != 14 {
		t.Fatalf("claim m1 failed: %d inv=%d", w.Code, f.inventory["wood"])
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/mail/claim-all", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"count":2`) || f.inventory["gem"] != 3 {
		t.Fatalf("claim-all failed: %d %s invGem=%d", w.Code, w.Body.String(), f.inventory["gem"])
	}
	if w := doIMReq(mux, "DELETE", "/v1/games/sky-island/mail/m1", ""); w.Code != 200 || f.mails["m1"].deletedAt == 0 {
		t.Fatalf("delete claimed mail failed: %d", w.Code)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/mail/m1/read", ""); w.Code != 404 {
		t.Fatalf("expected 404 on deleted mail read, got %d", w.Code)
	}

	// Activity reward endpoint
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/activities/act-open/reward", ""); w.Code != 200 || f.grantsCount != 1 {
		t.Fatalf("activity reward failed: %d %s grants=%d", w.Code, w.Body.String(), f.grantsCount)
	}
	if w := doIMReq(mux, "POST", "/v1/games/sky-island/activities/missing/reward", ""); w.Code != 404 {
		t.Fatalf("expected 404 missing activity reward, got %d", w.Code)
	}
}

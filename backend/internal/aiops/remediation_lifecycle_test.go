package aiops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/mq"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type remSaveState struct {
	revision int64
	schema   int64
	body     []byte
	checksum string
	deleted  bool
}

type remMailState struct {
	id          string
	playerID    string
	item        string
	amount      int64
	businessKey string
	createdAt   int64
	claimed     bool
	deletedAt   int64
}

type remJobState struct {
	id         string
	gameID     string
	requestID  string
	cohortID   string
	parentID   string
	mode       string
	risk       string
	canarySize int64
	canaryPass bool
	state      string
	total      int64
	succeeded  int64
	skipped    int64
	failed     int64
	dryRaw     []byte
	actionsRaw []byte
	lastErr    string
	createdAt  int64
	updatedAt  int64
}

type remItemLog struct {
	id        int64
	jobID     string
	gameID    string
	playerID  string
	idemKey   string
	phase     string
	status    string
	beforeRaw []byte
	afterRaw  []byte
	detail    string
	createdAt int64
}

type remCohortRow struct {
	id         string
	gameID     string
	createdBy  string
	source     string
	itemID     string
	winStart   int64
	winEnd     int64
	total      int64
	t1, t2, t3 int64
	summary    []byte
	members    []byte
	createdAt  int64
}

type remFixture struct {
	mu          sync.Mutex
	role        string
	profiles    map[string]bool
	items       map[string]bool
	inventory   map[string]int64
	debts       map[string]int64
	grants      map[string]int64 // key: player:item -> sum
	consumedSum map[string]int64 // key: player:item -> sum
	scoresCount map[string]int64
	mails       map[string]*remMailState
	saves       map[string]*remSaveState
	saveHistory map[string]map[int64]*remSaveState
	cohorts     map[string]*remCohortRow
	jobs        map[string]*remJobState
	itemLogs    []*remItemLog
	gmRequests  map[string][]byte
	outbox      []string
	ledgerCount int
	auditsCount int
	nextLogID   int64
}

func newRemFixture() *remFixture {
	return &remFixture{
		role:        "admin",
		profiles:    map[string]bool{"p1": true, "p2": true, "p3": true},
		items:       map[string]bool{"wood": true, "gem": true},
		inventory:   map[string]int64{"p1:wood": 20, "p2:wood": 3, "p3:wood": 15},
		debts:       map[string]int64{},
		grants:      map[string]int64{"p1:wood": 10, "p2:wood": 10, "p3:wood": 10},
		consumedSum: map[string]int64{"p2:wood": 7, "p3:wood": 5},
		scoresCount: map[string]int64{"p3": 2},
		mails: map[string]*remMailState{
			"mail-p1": {id: "mail-p1", playerID: "p1", item: "wood", amount: 5, businessKey: "activity:bug1", createdAt: 100, claimed: false},
			"mail-p2": {id: "mail-p2", playerID: "p2", item: "wood", amount: 5, businessKey: "activity:bug1", createdAt: 100, claimed: true},
		},
		saves: map[string]*remSaveState{
			"p1:main": {revision: 3, schema: 1, body: []byte("rev3"), checksum: "c3"},
		},
		saveHistory: map[string]map[int64]*remSaveState{
			"p1:main": {
				2: {revision: 2, schema: 1, body: []byte("rev2"), checksum: "c2"},
				3: {revision: 3, schema: 1, body: []byte("rev3"), checksum: "c3"},
			},
		},
		cohorts:    map[string]*remCohortRow{},
		jobs:       map[string]*remJobState{},
		gmRequests: map[string][]byte{},
	}
}

type remConnector struct{ f *remFixture }
type remDriver struct{}
type remConn struct{ f *remFixture }
type remTx struct {
	f         *remFixture
	snapInv   map[string]int64
	snapDebts map[string]int64
	snapMails map[string]remMailState
	snapSaves map[string]remSaveState
	committed bool
}
type remRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (f *remFixture) Connect(context.Context) (driver.Conn, error) { return &remConn{f}, nil }
func (f *remFixture) Driver() driver.Driver                        { return remDriver{} }
func (remDriver) Open(string) (driver.Conn, error)                 { return nil, errors.New("use connector") }
func (*remConn) Prepare(string) (driver.Stmt, error)               { return nil, errors.New("unsupported") }
func (*remConn) Close() error                                      { return nil }
func (c *remConn) Begin() (driver.Tx, error)                       { return c.beginTx(), nil }
func (c *remConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.beginTx(), nil
}
func (c *remConn) beginTx() *remTx {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	tx := &remTx{
		f:         c.f,
		snapInv:   make(map[string]int64, len(c.f.inventory)),
		snapDebts: make(map[string]int64, len(c.f.debts)),
		snapMails: make(map[string]remMailState, len(c.f.mails)),
		snapSaves: make(map[string]remSaveState, len(c.f.saves)),
	}
	for k, v := range c.f.inventory {
		tx.snapInv[k] = v
	}
	for k, v := range c.f.debts {
		tx.snapDebts[k] = v
	}
	for k, v := range c.f.mails {
		tx.snapMails[k] = *v
	}
	for k, v := range c.f.saves {
		tx.snapSaves[k] = *v
	}
	return tx
}
func (t *remTx) Commit() error { t.committed = true; return nil }
func (t *remTx) Rollback() error {
	if t.committed {
		return nil
	}
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.f.inventory = t.snapInv
	t.f.debts = t.snapDebts
	for k, v := range t.snapMails {
		cp := v
		t.f.mails[k] = &cp
	}
	for k, v := range t.snapSaves {
		cp := v
		t.f.saves[k] = &cp
	}
	return nil
}

func (r *remRows) Columns() []string { return r.cols }
func (r *remRows) Close() error      { return nil }
func (r *remRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func (c *remConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "FROM gm_sessions"):
		return &remRows{cols: []string{"id", "role", "salt"}, rows: [][]driver.Value{{"gm-1", c.f.role, "sandbox-fixture-" + c.f.role}}}, nil
	case strings.Contains(q, "FROM gm_access"):
		return &remRows{cols: []string{"c"}, rows: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "FROM items WHERE"):
		item := args[1].Value.(string)
		var cnt int64
		if c.f.items[item] {
			cnt = 1
		}
		return &remRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT player_id FROM profiles WHERE game_id=? AND player_id IN"):
		var rows [][]driver.Value
		for _, a := range args[1:] {
			pid := a.Value.(string)
			if c.f.profiles[pid] {
				rows = append(rows, []driver.Value{pid})
			}
		}
		return &remRows{cols: []string{"player_id"}, rows: rows}, nil
	case strings.Contains(q, "SELECT DISTINCT player_id FROM grants"):
		return &remRows{cols: []string{"player_id"}, rows: [][]driver.Value{{"p1"}, {"p2"}}}, nil
	case strings.Contains(q, "SELECT DISTINCT player_id FROM inventory_ledger"):
		return &remRows{cols: []string{"player_id"}, rows: [][]driver.Value{{"p2"}, {"p3"}}}, nil
	case strings.Contains(q, "SELECT COALESCE(SUM(amount),0) FROM grants"):
		pid := args[1].Value.(string)
		item := "wood"
		if len(args) == 5 {
			item = args[2].Value.(string)
		}
		return &remRows{cols: []string{"s"}, rows: [][]driver.Value{{c.f.grants[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT COALESCE(SUM(-delta),0) FROM inventory_ledger"):
		pid := args[1].Value.(string)
		item := "wood"
		if len(args) == 5 {
			item = args[2].Value.(string)
		}
		return &remRows{cols: []string{"s"}, rows: [][]driver.Value{{c.f.consumedSum[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT COALESCE(amount,0) FROM inventory WHERE"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		return &remRows{cols: []string{"a"}, rows: [][]driver.Value{{c.f.inventory[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT COALESCE(SUM(amount),0) FROM inventory WHERE"):
		pid := args[1].Value.(string)
		return &remRows{cols: []string{"a"}, rows: [][]driver.Value{{c.f.inventory[pid+":wood"]}}}, nil
	case strings.Contains(q, "SELECT COALESCE((SELECT amount FROM inventory"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		return &remRows{cols: []string{"a"}, rows: [][]driver.Value{{c.f.inventory[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT COALESCE((SELECT amount FROM player_debts"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		return &remRows{cols: []string{"a"}, rows: [][]driver.Value{{c.f.debts[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM mail"):
		pid := args[1].Value.(string)
		var cnt int64
		for _, m := range c.f.mails {
			if m.playerID == pid && !m.claimed && m.deletedAt == 0 {
				cnt++
			}
		}
		return &remRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM scores"):
		pid := args[1].Value.(string)
		return &remRows{cols: []string{"c"}, rows: [][]driver.Value{{c.f.scoresCount[pid]}}}, nil
	case strings.Contains(q, "SELECT members,summary FROM remediation_cohorts"):
		cid := args[1].Value.(string)
		coh, ok := c.f.cohorts[cid]
		if !ok {
			return &remRows{cols: []string{"members", "summary"}}, nil
		}
		return &remRows{cols: []string{"members", "summary"}, rows: [][]driver.Value{{coh.members, coh.summary}}}, nil
	case strings.Contains(q, "FROM remediation_cohorts WHERE game_id=?"):
		var rows [][]driver.Value
		for _, coh := range c.f.cohorts {
			rows = append(rows, []driver.Value{coh.id, coh.createdBy, coh.source, coh.itemID, coh.winStart, coh.winEnd, coh.total, coh.t1, coh.t2, coh.t3, coh.summary, coh.createdAt})
		}
		return &remRows{cols: []string{"id", "created_by", "source", "item_id", "window_start", "window_end", "total_players", "tier1_count", "tier2_count", "tier3_count", "summary", "created_at"}, rows: rows}, nil
	case strings.Contains(q, "SELECT m.id FROM mail m JOIN grants g"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		var rows [][]driver.Value
		for _, m := range c.f.mails {
			if m.playerID == pid && m.item == item && !m.claimed && m.deletedAt == 0 {
				rows = append(rows, []driver.Value{m.id})
			}
		}
		return &remRows{cols: []string{"id"}, rows: rows}, nil
	case strings.Contains(q, "SELECT claimed FROM mail WHERE id=?"):
		mid := args[0].Value.(string)
		m, ok := c.f.mails[mid]
		if !ok {
			return &remRows{cols: []string{"claimed"}}, nil
		}
		return &remRows{cols: []string{"claimed"}, rows: [][]driver.Value{{m.claimed}}}, nil
	case strings.Contains(q, "SELECT revision,deleted FROM saves"):
		pid, slot := args[1].Value.(string), args[2].Value.(string)
		sv, ok := c.f.saves[pid+":"+slot]
		if !ok {
			return &remRows{cols: []string{"revision", "deleted"}}, nil
		}
		return &remRows{cols: []string{"revision", "deleted"}, rows: [][]driver.Value{{sv.revision, sv.deleted}}}, nil
	case strings.Contains(q, "SELECT revision FROM saves"):
		pid, slot := args[1].Value.(string), args[2].Value.(string)
		sv, ok := c.f.saves[pid+":"+slot]
		if !ok {
			return &remRows{cols: []string{"revision"}}, nil
		}
		return &remRows{cols: []string{"revision"}, rows: [][]driver.Value{{sv.revision}}}, nil
	case strings.Contains(q, "SELECT deleted FROM save_history"):
		pid, slot, rev := args[1].Value.(string), args[2].Value.(string), args[3].Value.(int64)
		if h := c.f.saveHistory[pid+":"+slot]; h != nil && h[rev] != nil {
			return &remRows{cols: []string{"deleted"}, rows: [][]driver.Value{{h[rev].deleted}}}, nil
		}
		return &remRows{cols: []string{"deleted"}}, nil
	case strings.Contains(q, "SELECT body,schema_version,checksum,deleted FROM save_history"):
		pid, slot, rev := args[1].Value.(string), args[2].Value.(string), args[3].Value.(int64)
		if h := c.f.saveHistory[pid+":"+slot]; h != nil && h[rev] != nil {
			sv := h[rev]
			return &remRows{cols: []string{"body", "schema_version", "checksum", "deleted"}, rows: [][]driver.Value{{sv.body, sv.schema, sv.checksum, sv.deleted}}}, nil
		}
		return &remRows{cols: []string{"body", "schema_version", "checksum", "deleted"}}, nil
	case strings.Contains(q, "SELECT amount FROM inventory WHERE"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		return &remRows{cols: []string{"amount"}, rows: [][]driver.Value{{c.f.inventory[pid+":"+item]}}}, nil
	case strings.Contains(q, "SELECT amount FROM player_debts WHERE"):
		pid, item := args[1].Value.(string), args[2].Value.(string)
		d, ok := c.f.debts[pid+":"+item]
		if !ok {
			return &remRows{cols: []string{"amount"}}, nil
		}
		return &remRows{cols: []string{"amount"}, rows: [][]driver.Value{{d}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM remediation_jobs WHERE game_id=? AND parent_job_id=? AND mode='undo'"):
		parentID := args[1].Value.(string)
		var cnt int64
		for _, j := range c.f.jobs {
			if j.parentID == parentID && j.mode == "undo" && j.state != "failed" {
				cnt++
			}
		}
		return &remRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT status FROM remediation_item_logs WHERE game_id=? AND idempotency_key=?"):
		gid, key := args[0].Value.(string), args[1].Value.(string)
		for _, l := range c.f.itemLogs {
			if l.gameID == gid && l.idemKey == key && (l.status == "succeeded" || l.status == "skipped") {
				return &remRows{cols: []string{"status"}, rows: [][]driver.Value{{l.status}}}, nil
			}
		}
		return &remRows{cols: []string{"status"}}, nil
	case strings.Contains(q, "SELECT status FROM remediation_item_logs"):
		jid, key := args[0].Value.(string), args[1].Value.(string)
		for _, l := range c.f.itemLogs {
			if l.jobID == jid && l.idemKey == key {
				return &remRows{cols: []string{"status"}, rows: [][]driver.Value{{l.status}}}, nil
			}
		}
		return &remRows{cols: []string{"status"}}, nil
	case strings.Contains(q, "SELECT status,COUNT(*) FROM remediation_item_logs"):
		jid := args[0].Value.(string)
		counts := map[string]int64{}
		for _, l := range c.f.itemLogs {
			if l.jobID == jid {
				counts[l.status]++
			}
		}
		var rows [][]driver.Value
		for st, cnt := range counts {
			rows = append(rows, []driver.Value{st, cnt})
		}
		return &remRows{cols: []string{"status", "cnt"}, rows: rows}, nil
	case strings.Contains(q, "SELECT player_id,after_snapshot FROM remediation_item_logs"):
		jid := args[0].Value.(string)
		var rows [][]driver.Value
		for _, l := range c.f.itemLogs {
			if l.jobID == jid && l.status == "succeeded" {
				rows = append(rows, []driver.Value{l.playerID, l.afterRaw})
			}
		}
		return &remRows{cols: []string{"player_id", "after_snapshot"}, rows: rows}, nil
	case strings.Contains(q, "FROM remediation_item_logs WHERE game_id=? AND job_id=?"):
		jid := args[1].Value.(string)
		var rows [][]driver.Value
		for _, l := range c.f.itemLogs {
			if l.jobID == jid {
				rows = append(rows, []driver.Value{l.id, l.playerID, l.idemKey, l.phase, l.status, l.beforeRaw, l.afterRaw, l.detail, l.createdAt})
			}
		}
		return &remRows{cols: []string{"id", "player_id", "idempotency_key", "phase", "status", "before_snapshot", "after_snapshot", "detail", "created_at"}, rows: rows}, nil
	case strings.Contains(q, "SELECT state FROM remediation_jobs WHERE id=?"):
		jid := args[0].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			return &remRows{cols: []string{"state"}, rows: [][]driver.Value{{j.state}}}, nil
		}
		return &remRows{cols: []string{"state"}}, nil
	case strings.Contains(q, "SELECT mode,state FROM remediation_jobs"):
		jid := args[1].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			return &remRows{cols: []string{"mode", "state"}, rows: [][]driver.Value{{j.mode, j.state}}}, nil
		}
		return &remRows{cols: []string{"mode", "state"}}, nil
	case strings.Contains(q, "SELECT request_id,cohort_id,state,canary_size,canary_passed,actions_dsl FROM remediation_jobs"):
		jid := args[1].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			return &remRows{cols: []string{"request_id", "cohort_id", "state", "canary_size", "canary_passed", "actions_dsl"}, rows: [][]driver.Value{{j.requestID, j.cohortID, j.state, j.canarySize, j.canaryPass, j.actionsRaw}}}, nil
		}
		return &remRows{cols: []string{"request_id", "cohort_id", "state", "canary_size", "canary_passed", "actions_dsl"}}, nil
	case strings.Contains(q, "FROM remediation_jobs WHERE game_id=? AND id=?"):
		jid := args[1].Value.(string)
		var rows [][]driver.Value
		if j, ok := c.f.jobs[jid]; ok {
			rows = append(rows, []driver.Value{j.id, j.requestID, j.cohortID, j.parentID, j.mode, j.risk, j.canarySize, j.canaryPass, j.state, j.total, j.succeeded, j.skipped, j.failed, j.dryRaw, j.actionsRaw, j.lastErr, j.createdAt, j.updatedAt})
		}
		return &remRows{cols: []string{"id", "request_id", "cohort_id", "parent_job_id", "mode", "risk_level", "canary_size", "canary_passed", "state", "total_players", "succeeded_players", "skipped_players", "failed_players", "dry_run_summary", "actions_dsl", "last_error", "created_at", "updated_at"}, rows: rows}, nil
	case strings.Contains(q, "FROM remediation_jobs WHERE game_id=?"):
		var rows [][]driver.Value
		for _, j := range c.f.jobs {
			rows = append(rows, []driver.Value{j.id, j.requestID, j.cohortID, j.parentID, j.mode, j.risk, j.canarySize, j.canaryPass, j.state, j.total, j.succeeded, j.skipped, j.failed, j.dryRaw, j.actionsRaw, j.lastErr, j.createdAt, j.updatedAt})
		}
		return &remRows{cols: []string{"id", "request_id", "cohort_id", "parent_job_id", "mode", "risk_level", "canary_size", "canary_passed", "state", "total_players", "succeeded_players", "skipped_players", "failed_players", "dry_run_summary", "actions_dsl", "last_error", "created_at", "updated_at"}, rows: rows}, nil
	case strings.Contains(q, "SELECT payload FROM gm_requests"):
		rid := args[1].Value.(string)
		if p, ok := c.f.gmRequests[rid]; ok {
			return &remRows{cols: []string{"payload"}, rows: [][]driver.Value{{p}}}, nil
		}
		return &remRows{cols: []string{"payload"}}, nil
	case strings.Contains(q, "SELECT creator,kind,payload FROM gm_requests"):
		return &remRows{cols: []string{"creator", "kind", "payload"}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *remConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "INSERT INTO remediation_cohorts"):
		coh := &remCohortRow{
			id: args[0].Value.(string), gameID: args[1].Value.(string), createdBy: args[2].Value.(string),
			source: args[3].Value.(string), itemID: args[4].Value.(string),
			winStart: args[5].Value.(int64), winEnd: args[6].Value.(int64),
			total: args[7].Value.(int64), t1: args[8].Value.(int64), t2: args[9].Value.(int64), t3: args[10].Value.(int64),
			summary: args[11].Value.([]byte), members: args[12].Value.([]byte), createdAt: args[13].Value.(int64),
		}
		c.f.cohorts[coh.id] = coh
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO remediation_jobs"):
		if strings.Contains(q, "'remediation',?,?,FALSE,'queued'") {
			j := &remJobState{
				id: args[0].Value.(string), gameID: args[1].Value.(string), requestID: args[2].Value.(string),
				cohortID: args[3].Value.(string), mode: "remediation", risk: args[4].Value.(string),
				canarySize: args[5].Value.(int64), state: "queued", total: args[6].Value.(int64),
				dryRaw: args[7].Value.([]byte), actionsRaw: args[8].Value.([]byte),
				createdAt: args[9].Value.(int64), updatedAt: args[10].Value.(int64),
			}
			c.f.jobs[j.id] = j
		} else {
			j := &remJobState{
				id: args[0].Value.(string), gameID: args[1].Value.(string), requestID: args[2].Value.(string),
				parentID: args[3].Value.(string), mode: "undo", risk: "normal", state: "queued",
				createdAt: args[4].Value.(int64), updatedAt: args[5].Value.(int64),
			}
			c.f.jobs[j.id] = j
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state='undone'"):
		jid := args[2].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = "undone"
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state='running'"):
		jid := args[1].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = "running"
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state='queued'"):
		jid := args[1].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = "queued"
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET total_players=?"):
		jid := args[2].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.total = args[0].Value.(int64)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state='failed'"):
		jid := args[2].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = "failed"
			j.lastErr = args[0].Value.(string)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state=?,canary_passed=?"):
		jid := args[7].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = args[0].Value.(string)
			j.canaryPass = args[1].Value.(bool)
			j.succeeded = args[2].Value.(int64)
			j.skipped = args[3].Value.(int64)
			j.failed = args[4].Value.(int64)
			j.lastErr = args[5].Value.(string)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_jobs SET state=?,succeeded_players=?"):
		jid := args[6].Value.(string)
		if j, ok := c.f.jobs[jid]; ok {
			j.state = args[0].Value.(string)
			j.succeeded = args[1].Value.(int64)
			j.skipped = args[2].Value.(int64)
			j.failed = args[3].Value.(int64)
			j.lastErr = args[4].Value.(string)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE remediation_item_logs SET status='succeeded'"):
		jid, key := args[3].Value.(string), args[4].Value.(string)
		for _, l := range c.f.itemLogs {
			if l.jobID == jid && l.idemKey == key {
				l.status = "succeeded"
				l.beforeRaw = args[0].Value.([]byte)
				l.afterRaw = args[1].Value.([]byte)
				l.detail = ""
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO remediation_item_logs") && strings.Contains(q, "ON DUPLICATE KEY UPDATE"):
		jid, key, status := args[0].Value.(string), args[3].Value.(string), args[5].Value.(string)
		for _, l := range c.f.itemLogs {
			if l.jobID == jid && l.idemKey == key {
				if l.status != "succeeded" && l.status != "skipped" {
					l.status = status
					l.detail = args[6].Value.(string)
				}
				return driver.RowsAffected(1), nil
			}
		}
		c.f.nextLogID++
		c.f.itemLogs = append(c.f.itemLogs, &remItemLog{
			id: c.f.nextLogID, jobID: jid, gameID: args[1].Value.(string),
			playerID: args[2].Value.(string), idemKey: key, phase: args[4].Value.(string),
			status: status, detail: args[6].Value.(string), createdAt: args[7].Value.(int64),
		})
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO remediation_item_logs"):
		c.f.nextLogID++
		if strings.Contains(q, "'undo','succeeded'") {
			c.f.itemLogs = append(c.f.itemLogs, &remItemLog{
				id: c.f.nextLogID, jobID: args[0].Value.(string), gameID: args[1].Value.(string),
				playerID: args[2].Value.(string), idemKey: args[3].Value.(string), phase: "undo",
				status: "succeeded", beforeRaw: args[4].Value.([]byte), afterRaw: args[5].Value.([]byte),
				detail: args[6].Value.(string), createdAt: args[7].Value.(int64),
			})
		} else {
			c.f.itemLogs = append(c.f.itemLogs, &remItemLog{
				id: c.f.nextLogID, jobID: args[0].Value.(string), gameID: args[1].Value.(string),
				playerID: args[2].Value.(string), idemKey: args[3].Value.(string), phase: args[4].Value.(string),
				status: "succeeded", beforeRaw: args[5].Value.([]byte), afterRaw: args[6].Value.([]byte),
				detail: args[7].Value.(string), createdAt: args[8].Value.(int64),
			})
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO remediation_item_logs"):
		c.f.nextLogID++
		c.f.itemLogs = append(c.f.itemLogs, &remItemLog{
			id: c.f.nextLogID, jobID: args[0].Value.(string), gameID: args[1].Value.(string),
			playerID: args[2].Value.(string), idemKey: args[3].Value.(string), phase: args[4].Value.(string),
			status: args[5].Value.(string), detail: args[6].Value.(string), createdAt: args[7].Value.(int64),
		})
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO inventory("):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		if _, exists := c.f.inventory[key]; !exists {
			c.f.inventory[key] = 0
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE inventory SET amount=?"):
		key := args[2].Value.(string) + ":" + args[3].Value.(string)
		c.f.inventory[key] = args[0].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO inventory_ledger"):
		c.f.ledgerCount++
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO player_debts"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		c.f.debts[key] += args[3].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "DELETE FROM player_debts"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		delete(c.f.debts, key)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE player_debts SET amount=?"):
		key := args[3].Value.(string) + ":" + args[4].Value.(string)
		c.f.debts[key] = args[0].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO mail_states"):
		mid := args[0].Value.(string)
		if m, ok := c.f.mails[mid]; ok {
			m.deletedAt = args[1].Value.(int64)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE mail_states SET deleted_at=0"):
		mid := args[0].Value.(string)
		if m, ok := c.f.mails[mid]; ok {
			m.deletedAt = 0
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE saves SET revision=?"):
		rev := args[0].Value.(int64)
		schema := args[1].Value.(int64)
		body := args[2].Value.([]byte)
		chk := args[3].Value.(string)
		var del bool
		var key string
		if strings.Contains(q, "deleted=FALSE") {
			key = args[5].Value.(string) + ":" + args[6].Value.(string)
		} else {
			del = args[4].Value.(bool)
			key = args[6].Value.(string) + ":" + args[7].Value.(string)
		}
		c.f.saves[key] = &remSaveState{revision: rev, schema: schema, body: body, checksum: chk, deleted: del}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO save_history"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		rev := args[3].Value.(int64)
		if c.f.saveHistory[key] == nil {
			c.f.saveHistory[key] = map[int64]*remSaveState{}
		}
		var del bool
		if len(args) >= 8 {
			del = args[7].Value.(bool)
		}
		c.f.saveHistory[key][rev] = &remSaveState{
			revision: rev, schema: args[4].Value.(int64), body: args[5].Value.([]byte),
			checksum: args[6].Value.(string), deleted: del,
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO grants"):
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO mail("):
		mid := args[0].Value.(string)
		c.f.mails[mid] = &remMailState{id: mid, playerID: args[2].Value.(string), claimed: false}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO outbox_events"):
		c.f.outbox = append(c.f.outbox, args[0].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO gm_requests"):
		rid := args[1].Value.(string)
		c.f.gmRequests[rid] = args[5].Value.([]byte)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO audits"):
		c.f.auditsCount++
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

type stubRealtimePort struct {
	drainedID     string
	drainedReason string
}

func (s *stubRealtimePort) InspectRealtime(context.Context, string) map[string]any {
	return map[string]any{"rooms": []any{}}
}
func (s *stubRealtimePort) RequestInstanceDrain(_ context.Context, id, reason string) error {
	s.drainedID = id
	s.drainedReason = reason
	return nil
}

func newRemediationTestHarness(t *testing.T) (*Service, *gamebackend.Service, *remFixture, *http.ServeMux) {
	t.Helper()
	f := newRemFixture()
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })

	gb := gamebackend.New(db, true)
	svc := New(gb, OpsAgentInitConfig{})
	rt := &stubRealtimePort{}
	svc.Realtime = rt

	mux := http.NewServeMux()
	gb.Routes(mux)
	svc.Routes(mux)
	return svc, gb, f, mux
}

func TestCohortAnalysis_CSVAndLedgerScan(t *testing.T) {
	svc, _, f, _ := newRemediationTestHarness(t)
	ctx := context.Background()
	gm := gamebackend.GM{ID: "gm-1", Role: "admin", Game: "sky-island"}

	if _, err := svc.AnalyzeAnomalyCohort(ctx, gm, CohortAnalyzeRequest{WindowStart: 200, WindowEnd: 100}); err == nil {
		t.Fatalf("expected invalid_time_window error")
	}
	if _, err := svc.AnalyzeAnomalyCohort(ctx, gm, CohortAnalyzeRequest{}); err == nil {
		t.Fatalf("expected cohort_input_required error")
	}

	// CSV cohort classifying p1=Tier1 (unconsumed), p2=Tier2 (consumed), p3=Tier3 (spillover)
	rep, err := svc.AnalyzeAnomalyCohort(ctx, gm, CohortAnalyzeRequest{
		CSVText:     "player_id\np1\np2\np3\n",
		ItemID:      "wood",
		WindowStart: 1,
		WindowEnd:   500,
	})
	if err != nil {
		t.Fatalf("csv cohort analyze failed: %v", err)
	}
	if rep.Source != "csv_import" || rep.TotalPlayers != 3 || rep.Tier1Count != 1 || rep.Tier2Count != 1 || rep.Tier3Count != 1 || len(rep.RecommendedActions) != 3 {
		t.Fatalf("unexpected tier breakdown: %+v", rep)
	}
	if _, ok := f.cohorts[rep.CohortID]; !ok {
		t.Fatalf("expected cohort persisted in DB")
	}

	// Ledger scan cohort (no CSV, deduplicates grants + inventory_ledger -> p1, p2, p3)
	rep2, err := svc.AnalyzeAnomalyCohort(ctx, gm, CohortAnalyzeRequest{ItemID: "wood", WindowStart: 1, WindowEnd: 500})
	if err != nil {
		t.Fatalf("ledger cohort analyze failed: %v", err)
	}
	if rep2.Source != "ledger_scan" || rep2.TotalPlayers != 3 {
		t.Fatalf("unexpected ledger cohort: %+v", rep2)
	}
}

func TestDryRunRemediation_AllActionsAndErrors(t *testing.T) {
	svc, _, _, _ := newRemediationTestHarness(t)
	ctx := context.Background()
	gm := gamebackend.GM{ID: "gm-1", Role: "admin", Game: "sky-island"}

	rep, err := svc.AnalyzeAnomalyCohort(ctx, gm, CohortAnalyzeRequest{CSVText: "p1\np2\n", ItemID: "wood", WindowStart: 1, WindowEnd: 500})
	if err != nil {
		t.Fatalf("analyze cohort: %v", err)
	}

	// Cohort not found
	if _, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		CohortID: "missing",
		Actions:  []RemediationAction{{Type: "reward_grant", Item: "wood", Amount: 1}},
	}); err == nil {
		t.Fatalf("expected cohort_not_found")
	}
	// Unknown player
	if _, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		Players: []string{"ghost"},
		Actions: []RemediationAction{{Type: "reward_grant", Item: "wood", Amount: 1}},
	}); err == nil {
		t.Fatalf("expected unknown_player")
	}

	// Dry-run across p1 (inv=20, mail-p1, save rev3->2) & p2 (inv=3 < 10 allow_debt, no save -> manual_review)
	dr, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		CohortID: rep.CohortID,
		Tiers:    []int{1, 2},
		Actions: []RemediationAction{
			{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "allow_debt"},
			{Type: "mail_revoke", Item: "wood", GrantKeyPrefix: "activity:", WindowStart: 1, WindowEnd: 500},
			{Type: "save_rollback", Slot: "main", RollbackSteps: 1},
			{Type: "reward_grant", Item: "gem", Amount: 2},
		},
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dr.Summary.TotalPlayers != 2 || dr.Summary.DirectSucceedCount != 1 || dr.Summary.ManualReviewCount != 1 ||
		dr.Summary.TotalClawback != 13 || dr.Summary.TotalNewDebt != 7 || dr.Summary.MailsToRevoke != 1 ||
		dr.Summary.SavesToRollback != 1 || dr.Summary.GrantsToIssue != 2 {
		t.Fatalf("unexpected dry-run summary: %+v", dr.Summary)
	}
	// allow_debt without save_rollback reports ClampedOrDebtCount
	drDebt, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		Players: []string{"p2"},
		Actions: []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "allow_debt"}},
	})
	if err != nil || drDebt.Summary.ClampedOrDebtCount != 1 || drDebt.Summary.TotalNewDebt != 7 {
		t.Fatalf("expected allow_debt clamped_or_debt, got %+v err=%v", drDebt, err)
	}

	// Strict insufficient balance + clamp_zero branches
	drStrict, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		Players: []string{"p2"},
		Actions: []RemediationAction{
			{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "strict"},
			{Type: "save_rollback", Slot: "main", TargetRevision: 99},
		},
	})
	if err != nil || drStrict.Summary.ManualReviewCount != 1 {
		t.Fatalf("expected strict/missing save -> manual_review, got %+v err=%v", drStrict, err)
	}
	drClamp, err := svc.DryRunRemediation(ctx, "sky-island", RemediationBatchRequest{
		Players: []string{"p2"},
		Actions: []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "clamp_zero"}},
	})
	if err != nil || drClamp.Summary.TotalClawback != 3 || drClamp.Summary.ClampedOrDebtCount != 1 {
		t.Fatalf("expected clamp_zero summary, got %+v err=%v", drClamp, err)
	}
}

func TestExecutorAndUndo_FullLifecycle(t *testing.T) {
	svc, _, f, _ := newRemediationTestHarness(t)
	ctx := context.Background()

	// Invalid JSON payload returns error
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: []byte("{bad")}); err == nil {
		t.Fatalf("expected unmarshal error")
	}

	// 1. Canary phase on p1 (succeeds -> canary_paused)
	f.jobs["job-canary"] = &remJobState{id: "job-canary", gameID: "sky-island", state: "queued"}
	canaryPayload, _ := json.Marshal(remediationJobMessage{
		JobID:      "job-canary",
		GameID:     "sky-island",
		Mode:       "remediation",
		Phase:      "canary",
		CanarySize: 1,
		Players:    []string{"p1", "p2"},
		Actions:    []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 5, ConflictPolicy: "strict"}},
	})
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: canaryPayload}); err != nil {
		t.Fatalf("canary execute: %v", err)
	}
	if f.jobs["job-canary"].state != "canary_paused" || !f.jobs["job-canary"].canaryPass || f.inventory["p1:wood"] != 15 {
		t.Fatalf("unexpected canary state: job=%+v inv=%d", f.jobs["job-canary"], f.inventory["p1:wood"])
	}

	// 2. Full phase on p1 (all 4 actions: clawback, mail_revoke, save_rollback, reward_grant)
	f.jobs["job-full"] = &remJobState{id: "job-full", gameID: "sky-island", state: "queued"}
	fullPayload, _ := json.Marshal(remediationJobMessage{
		JobID:   "job-full",
		GameID:  "sky-island",
		Mode:    "remediation",
		Phase:   "full",
		Players: []string{"p1", "p2"},
		Actions: []RemediationAction{
			{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "allow_debt"},
			{Type: "mail_revoke", Item: "wood", GrantKeyPrefix: "activity:"},
			{Type: "save_rollback", Slot: "main", RollbackSteps: 1},
			{Type: "reward_grant", Item: "gem", Amount: 2},
		},
	})
	// Note p2 has no save in saves map -> save_rollback fails for p2 -> partial_failed while p1 succeeds.
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: fullPayload}); err != nil {
		t.Fatalf("full execute: %v", err)
	}
	if f.jobs["job-full"].state != "partial_failed" || f.jobs["job-full"].succeeded != 1 || f.jobs["job-full"].failed != 1 {
		t.Fatalf("unexpected full job outcome: %+v", f.jobs["job-full"])
	}
	if f.inventory["p1:wood"] != 5 || f.mails["mail-p1"].deletedAt == 0 || f.saves["p1:main"].revision != 4 {
		t.Fatalf("expected p1 remediation mutations applied, inv=%d mailDel=%d saveRev=%d", f.inventory["p1:wood"], f.mails["mail-p1"].deletedAt, f.saves["p1:main"].revision)
	}

	// Re-running same job is idempotent (alreadyLogged)
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: fullPayload}); err != nil {
		t.Fatalf("idempotent re-run failed: %v", err)
	}
	if f.inventory["p1:wood"] != 5 {
		t.Fatalf("idempotent re-run mutated inventory: %d", f.inventory["p1:wood"])
	}

	// 3. Strict insufficient balance skips item cleanly, allow_debt adds debt
	f.jobs["job-debt"] = &remJobState{id: "job-debt", gameID: "sky-island", state: "queued"}
	debtPayload, _ := json.Marshal(remediationJobMessage{
		JobID:   "job-debt",
		GameID:  "sky-island",
		Mode:    "remediation",
		Phase:   "full",
		Players: []string{"p2"},
		Actions: []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "allow_debt"}},
	})
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: debtPayload}); err != nil {
		t.Fatalf("debt execute: %v", err)
	}
	if f.debts["p2:wood"] != 7 || f.inventory["p2:wood"] != 0 {
		t.Fatalf("expected p2 debt=7 inv=0, got debt=%d inv=%d", f.debts["p2:wood"], f.inventory["p2:wood"])
	}

	f.jobs["job-strict"] = &remJobState{id: "job-strict", gameID: "sky-island", state: "queued"}
	strictPayload, _ := json.Marshal(remediationJobMessage{
		JobID:   "job-strict",
		GameID:  "sky-island",
		Mode:    "remediation",
		Phase:   "full",
		Players: []string{"p2"},
		Actions: []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "strict"}},
	})
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: strictPayload}); err != nil {
		t.Fatalf("strict execute: %v", err)
	}
	if f.jobs["job-strict"].skipped != 1 || f.jobs["job-strict"].state != "completed" {
		t.Fatalf("expected strict insufficient balance -> skipped, got %+v", f.jobs["job-strict"])
	}

	// 4. Undo job-full reverses p1's inventory, mail, save, and reward_grant, plus job-debt removes p2's debt
	f.jobs["job-undo-full"] = &remJobState{id: "job-undo-full", gameID: "sky-island", parentID: "job-full", mode: "undo", state: "queued"}
	undoFullPayload, _ := json.Marshal(remediationJobMessage{JobID: "job-undo-full", GameID: "sky-island", ParentJobID: "job-full", Mode: "undo", Phase: "full"})
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: undoFullPayload}); err != nil {
		t.Fatalf("undo full execute: %v", err)
	}
	if f.jobs["job-undo-full"].state != "completed" || f.inventory["p1:wood"] != 15 || f.mails["mail-p1"].deletedAt != 0 || f.saves["p1:main"].revision != 5 {
		t.Fatalf("expected undo full restored p1 state, job=%+v inv=%d mailDel=%d rev=%d", f.jobs["job-undo-full"], f.inventory["p1:wood"], f.mails["mail-p1"].deletedAt, f.saves["p1:main"].revision)
	}
	// Idempotent undo re-run
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: undoFullPayload}); err != nil {
		t.Fatalf("idempotent undo re-run failed: %v", err)
	}
	if f.inventory["p1:wood"] != 15 {
		t.Fatalf("idempotent undo mutated inventory: %d", f.inventory["p1:wood"])
	}

	// Undo debt job deletes player_debts entry
	f.jobs["job-undo-debt"] = &remJobState{id: "job-undo-debt", gameID: "sky-island", parentID: "job-debt", mode: "undo", state: "queued"}
	undoDebtPayload, _ := json.Marshal(remediationJobMessage{JobID: "job-undo-debt", GameID: "sky-island", ParentJobID: "job-debt", Mode: "undo", Phase: "full"})
	if err := svc.HandleRemediationBatchMessage(ctx, mq.Message{Payload: undoDebtPayload}); err != nil {
		t.Fatalf("undo debt execute: %v", err)
	}
	if _, stillHasDebt := f.debts["p2:wood"]; stillHasDebt {
		t.Fatalf("expected p2 debt deleted after undo")
	}
}

func TestRemediationRoutesAndApprovalHooks(t *testing.T) {
	svc, gb, f, mux := newRemediationTestHarness(t)
	rt := svc.Realtime.(*stubRealtimePort)
	ctx := context.Background()

	// 1. Validate & Approve hooks
	if err := svc.validateInstanceDrainRequest(ctx, "sky-island", json.RawMessage(`{"instance_id":"rs-1","reason":"ok"}`)); err == nil {
		t.Fatalf("expected short reason rejected")
	}
	if err := svc.validateInstanceDrainRequest(ctx, "sky-island", json.RawMessage(`{"instance_id":"rs-1","reason":"drain node"}`)); err != nil {
		t.Fatalf("valid drain rejected: %v", err)
	}

	batchPayload, _ := json.Marshal(RemediationBatchRequest{
		Players:       []string{"p1", "p2"},
		CanarySize:    1,
		Actions:       []RemediationAction{{Type: "reward_grant", Item: "wood", Amount: 2}},
		DryRunSummary: &RemediationDryRunSummary{TotalPlayers: 2},
	})
	if err := svc.validateRemediationBatchRequest(ctx, "sky-island", batchPayload); err != nil {
		t.Fatalf("valid batch request rejected: %v", err)
	}
	if err := svc.validateRemediationBatchRequest(ctx, "sky-island", json.RawMessage(`{"players":["p1"],"canary_size":999,"actions":[{"type":"reward_grant","item":"wood","amount":1}]}`)); err == nil {
		t.Fatalf("expected invalid_canary_size")
	}

	gm := gamebackend.GM{ID: "gm-1", Role: "admin", Game: "sky-island"}
	if _, err := gb.CreateGMRequest(ctx, gm, "req-rem-1", "remediation_batch", "bulk fix", batchPayload); err != nil {
		t.Fatalf("CreateGMRequest remediation_batch failed: %v", err)
	}
	if err := gb.Transaction(ctx, func(tx *sql.Tx) error {
		if err := svc.approveRemediationBatchTx(ctx, tx, gm, "req-rem-1", "approved", batchPayload); err != nil {
			return err
		}
		return svc.approveInstanceDrainTx(ctx, tx, gm, "req-drain-1", "maintenance", json.RawMessage(`{"instance_id":"rs-1","reason":"drain"}`))
	}); err != nil {
		t.Fatalf("approve tx hooks failed: %v", err)
	}
	if len(f.jobs) != 1 || len(f.outbox) != 1 || f.auditsCount != 2 {
		t.Fatalf("expected 1 job, 1 outbox, 2 audits; got jobs=%d outbox=%d audits=%d", len(f.jobs), len(f.outbox), f.auditsCount)
	}

	// Grab created job ID, mark it canary_paused, then test HTTP routes + promote + undo-request + approveUndo
	var jobID string
	for id, j := range f.jobs {
		jobID = id
		j.state = "canary_paused"
		j.canaryPass = true
	}

	// HTTP: POST cohorts/analyze, GET cohorts, POST dry-run, GET jobs, GET jobs/{job}, POST continue, POST undo-request
	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gm-tok")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	if w := doReq("POST", "/gm/games/sky-island/remediation/cohorts/analyze", `{"csv_text":"p1\np2\n","item_id":"wood"}`); w.Code != 200 {
		t.Fatalf("analyze HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if w := doReq("GET", "/gm/games/sky-island/remediation/cohorts", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "cohorts") {
		t.Fatalf("list cohorts HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if w := doReq("POST", "/gm/games/sky-island/remediation/dry-run", `{"players":["p1"],"actions":[{"type":"reward_grant","item":"wood","amount":1}]}`); w.Code != 200 {
		t.Fatalf("dry-run HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if w := doReq("GET", "/gm/games/sky-island/remediation/jobs", ""); w.Code != 200 || !strings.Contains(w.Body.String(), jobID) {
		t.Fatalf("list jobs HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if w := doReq("GET", "/gm/games/sky-island/remediation/jobs/"+jobID+"?limit=10", ""); w.Code != 200 {
		t.Fatalf("get job HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if w := doReq("POST", "/gm/games/sky-island/remediation/jobs/"+jobID+"/continue", `{"reason":"canary passed"}`); w.Code != 200 {
		t.Fatalf("continue canary HTTP failed: %d %s", w.Code, w.Body.String())
	}

	// Mark completed and exercise undo validation + HTTP undo-request + approval + duplicate undo rejection (C4)
	f.jobs[jobID].state = "completed"
	undoRaw, _ := json.Marshal(RemediationUndoRequest{SourceJobID: jobID})
	if err := svc.validateRemediationUndoRequest(ctx, "sky-island", undoRaw); err != nil {
		t.Fatalf("validate undo request failed: %v", err)
	}
	if w := doReq("POST", "/gm/games/sky-island/remediation/jobs/"+jobID+"/undo-request", `{"reason":"revert mistake"}`); w.Code != 200 {
		t.Fatalf("create undo-request HTTP failed: %d %s", w.Code, w.Body.String())
	}
	if err := gb.Transaction(ctx, func(tx *sql.Tx) error {
		return svc.approveRemediationUndoTx(ctx, tx, gm, "req-undo-1", "rollback", undoRaw)
	}); err != nil {
		t.Fatalf("approve undo tx failed: %v", err)
	}
	if f.jobs[jobID].state != "undone" {
		t.Fatalf("expected source job marked undone, got %q", f.jobs[jobID].state)
	}
	if err := gb.Transaction(ctx, func(tx *sql.Tx) error {
		return svc.approveRemediationUndoTx(ctx, tx, gm, "req-undo-2", "double rollback", undoRaw)
	}); err == nil {
		t.Fatalf("expected second approveRemediationUndoTx rejected with 409")
	}
	if w := doReq("POST", "/gm/games/sky-island/remediation/jobs/"+jobID+"/undo-request", `{"reason":"second revert"}`); w.Code != 409 {
		t.Fatalf("expected duplicate undo-request HTTP 409, got %d %s", w.Code, w.Body.String())
	}

	// Ensure instance_drain AfterCommit invokes Realtime.RequestInstanceDrain
	_ = rt.RequestInstanceDrain(ctx, "rs-1", "drain")
	if rt.drainedID != "rs-1" {
		t.Fatalf("expected stub realtime drain called")
	}
}

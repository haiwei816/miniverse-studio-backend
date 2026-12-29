package gamebackend

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"miniverse/backend/internal/lock"
	"miniverse/backend/internal/mq"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type sijSave struct {
	rev      int64
	schema   int64
	body     []byte
	checksum string
	deleted  bool
}

type sijBatchJob struct {
	state     string
	total     int64
	succeeded int64
	failed    int64
	lastErr   string
}

type sijFixture struct {
	mu          sync.Mutex
	games       map[string]bool
	accounts    map[string]string // secret_hash -> player_id
	sessions    map[string]string // token_hash -> player_id
	banned      bool
	profiles    map[string]string
	saves       map[string]*sijSave
	saveHistory map[string]map[int64]*sijSave
	nonces      map[string]bool
	identities  map[string]string // channel:app:subject -> player_id
	items       map[string]bool
	batchJobs   map[string]*sijBatchJob
	boardSettled bool
	boardFence   uint64
	grantsCount  int
}

func newSIJFixture() *sijFixture {
	return &sijFixture{
		games:       map[string]bool{"sky-island": true},
		accounts:    map[string]string{hash("known-secret"): "p-known"},
		sessions:    map[string]string{hash("tok-sij"): "p1"},
		profiles:    map[string]string{"p1": "Alice", "p2": "Bob"},
		saves:       map[string]*sijSave{},
		saveHistory: map[string]map[int64]*sijSave{},
		nonces:      map[string]bool{},
		identities:  map[string]string{},
		items:       map[string]bool{"wood": true, "gem": true},
		batchJobs:   map[string]*sijBatchJob{},
	}
}

type sijConn struct{ f *sijFixture }
type sijDriver struct{}
type sijTx struct{}
type sijRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (f *sijFixture) Connect(context.Context) (driver.Conn, error) { return &sijConn{f}, nil }
func (f *sijFixture) Driver() driver.Driver                        { return sijDriver{} }
func (sijDriver) Open(string) (driver.Conn, error)                 { return nil, errors.New("use connector") }
func (*sijConn) Prepare(string) (driver.Stmt, error)               { return nil, errors.New("unsupported") }
func (*sijConn) Close() error                                      { return nil }
func (*sijConn) Begin() (driver.Tx, error)                         { return sijTx{}, nil }
func (*sijConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return sijTx{}, nil
}
func (sijTx) Commit() error   { return nil }
func (sijTx) Rollback() error { return nil }

func (r *sijRows) Columns() []string { return r.cols }
func (r *sijRows) Close() error      { return nil }
func (r *sijRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func (c *sijConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "SELECT player_id FROM sessions WHERE"):
		th := args[0].Value.(string)
		if pid, ok := c.f.sessions[th]; ok {
			return &sijRows{cols: []string{"player_id"}, rows: [][]driver.Value{{pid}}}, nil
		}
		return &sijRows{cols: []string{"player_id"}}, nil
	case strings.Contains(q, "FROM sessions WHERE token_hash=?"):
		return &sijRows{cols: []string{"player_id"}, rows: [][]driver.Value{{"p1"}}}, nil
	case strings.Contains(q, "FROM player_bans"):
		var cnt int64
		if c.f.banned {
			cnt = 1
		}
		return &sijRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT active FROM games"):
		g := args[0].Value.(string)
		if act, ok := c.f.games[g]; ok {
			return &sijRows{cols: []string{"active"}, rows: [][]driver.Value{{act}}}, nil
		}
		return &sijRows{cols: []string{"active"}}, nil
	case strings.Contains(q, "SELECT id,name,config_version FROM games"):
		var rows [][]driver.Value
		for id := range c.f.games {
			rows = append(rows, []driver.Value{id, id + "-name", int64(1)})
		}
		return &sijRows{cols: []string{"id", "name", "config_version"}, rows: rows}, nil
	case strings.Contains(q, "SELECT id FROM accounts WHERE secret_hash=?"):
		sh := args[0].Value.(string)
		if pid, ok := c.f.accounts[sh]; ok {
			return &sijRows{cols: []string{"id"}, rows: [][]driver.Value{{pid}}}, nil
		}
		return &sijRows{cols: []string{"id"}}, nil
	case strings.Contains(q, "SELECT id FROM accounts WHERE id=?"):
		return &sijRows{cols: []string{"id"}, rows: [][]driver.Value{{args[0].Value.(string)}}}, nil
	case strings.Contains(q, "SELECT name,data FROM profiles"):
		pid := args[1].Value.(string)
		return &sijRows{cols: []string{"name", "data"}, rows: [][]driver.Value{{c.f.profiles[pid], []byte("{}")}}}, nil
	case strings.Contains(q, "SELECT player_id FROM profiles WHERE game_id=?"):
		var rows [][]driver.Value
		for _, pid := range []string{"p1", "p2"} {
			if _, ok := c.f.profiles[pid]; ok {
				rows = append(rows, []driver.Value{pid})
			}
		}
		return &sijRows{cols: []string{"player_id"}, rows: rows}, nil
	case strings.Contains(q, "SELECT revision,schema_version,body,checksum,deleted FROM saves"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		sv, ok := c.f.saves[key]
		if !ok {
			return &sijRows{cols: []string{"revision", "schema_version", "body", "checksum", "deleted"}}, nil
		}
		return &sijRows{cols: []string{"revision", "schema_version", "body", "checksum", "deleted"}, rows: [][]driver.Value{{sv.rev, sv.schema, sv.body, sv.checksum, sv.deleted}}}, nil
	case strings.Contains(q, "SELECT revision,schema_version,checksum,deleted FROM save_history"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		var rows [][]driver.Value
		for _, sv := range c.f.saveHistory[key] {
			rows = append(rows, []driver.Value{sv.rev, sv.schema, sv.checksum, sv.deleted})
		}
		return &sijRows{cols: []string{"revision", "schema_version", "checksum", "deleted"}, rows: rows}, nil
	case strings.Contains(q, "SELECT revision FROM saves"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		sv := c.f.saves[key]
		if sv == nil {
			return &sijRows{cols: []string{"revision"}}, nil
		}
		return &sijRows{cols: []string{"revision"}, rows: [][]driver.Value{{sv.rev}}}, nil
	case strings.Contains(q, "SELECT body,schema_version,deleted FROM save_history"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		rev := args[3].Value.(int64)
		if h := c.f.saveHistory[key]; h != nil && h[rev] != nil {
			return &sijRows{cols: []string{"body", "schema_version", "deleted"}, rows: [][]driver.Value{{h[rev].body, h[rev].schema, h[rev].deleted}}}, nil
		}
		return &sijRows{cols: []string{"body", "schema_version", "deleted"}}, nil
	case strings.Contains(q, "SELECT player_id FROM platform_identities"):
		key := args[0].Value.(string) + ":" + args[1].Value.(string) + ":" + args[2].Value.(string)
		if pid, ok := c.f.identities[key]; ok {
			return &sijRows{cols: []string{"player_id"}, rows: [][]driver.Value{{pid}}}, nil
		}
		return &sijRows{cols: []string{"player_id"}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM platform_identities"):
		pid := args[0].Value.(string)
		var cnt int64
		for _, owner := range c.f.identities {
			if owner == pid {
				cnt++
			}
		}
		return &sijRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM items"):
		item := args[1].Value.(string)
		var cnt int64
		if c.f.items[item] {
			cnt = 1
		}
		return &sijRows{cols: []string{"c"}, rows: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "SELECT game_id,id,season FROM boards WHERE settled=FALSE"):
		if c.f.boardSettled {
			return &sijRows{cols: []string{"game_id", "id", "season"}}, nil
		}
		return &sijRows{cols: []string{"game_id", "id", "season"}, rows: [][]driver.Value{{"sky-island", "b1", "s1"}, {"sky-island", "b2", "s1"}}}, nil
	case strings.Contains(q, "SELECT mode,settled,item,reward_amount,ends_at,settle_fence FROM boards"):
		return &sijRows{
			cols: []string{"mode", "settled", "item", "reward_amount", "ends_at", "settle_fence"},
			rows: [][]driver.Value{{"max", c.f.boardSettled, "wood", int64(5), int64(100), int64(c.f.boardFence)}},
		}, nil
	case strings.Contains(q, "FROM scores WHERE game_id=?"):
		return &sijRows{cols: []string{"player_id", "score", "reached_at"}, rows: [][]driver.Value{{"p1", int64(50), int64(10)}}}, nil
	case strings.Contains(q, "FROM companion_contexts"):
		return &sijRows{cols: []string{"game_id", "epoch", "scene_id", "quest_stage", "updated_at"}, rows: [][]driver.Value{{"", int64(1), "", "", int64(100)}}}, nil
	case strings.Contains(q, "FROM companion_state"):
		return &sijRows{cols: []string{"game_id", "context_json"}}, nil
	case strings.Contains(q, "SELECT state FROM batch_grant_jobs WHERE id=?"):
		jid := args[0].Value.(string)
		if j, ok := c.f.batchJobs[jid]; ok && j != nil {
			return &sijRows{cols: []string{"state"}, rows: [][]driver.Value{{j.state}}}, nil
		}
		return &sijRows{cols: []string{"state"}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *sijConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "INSERT IGNORE INTO games"):
		c.f.games[args[0].Value.(string)] = true
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO accounts"):
		c.f.accounts[args[1].Value.(string)] = args[0].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO sessions"):
		c.f.sessions[args[0].Value.(string)] = args[1].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "DELETE FROM sessions"):
		delete(c.f.sessions, args[0].Value.(string))
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO profiles"):
		c.f.profiles[args[1].Value.(string)] = args[2].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO saves"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		if _, ok := c.f.saves[key]; !ok {
			c.f.saves[key] = &sijSave{rev: 0, schema: 1}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE saves SET revision=?"):
		key := args[6].Value.(string) + ":" + args[7].Value.(string)
		c.f.saves[key] = &sijSave{
			rev: args[0].Value.(int64), schema: args[1].Value.(int64),
			body: args[2].Value.([]byte), checksum: args[3].Value.(string), deleted: args[4].Value.(bool),
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO save_history"):
		key := args[1].Value.(string) + ":" + args[2].Value.(string)
		rev := args[3].Value.(int64)
		if c.f.saveHistory[key] == nil {
			c.f.saveHistory[key] = map[int64]*sijSave{}
		}
		c.f.saveHistory[key][rev] = &sijSave{
			rev: rev, schema: args[4].Value.(int64),
			body: args[5].Value.([]byte), checksum: args[6].Value.(string), deleted: args[7].Value.(bool),
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO platform_nonces"):
		nonce := args[0].Value.(string)
		if c.f.nonces[nonce] {
			return driver.RowsAffected(0), nil
		}
		c.f.nonces[nonce] = true
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO platform_identities"):
		key := args[0].Value.(string) + ":" + args[1].Value.(string) + ":" + args[2].Value.(string)
		c.f.identities[key] = args[3].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "DELETE FROM platform_identities"):
		key := args[0].Value.(string) + ":" + args[1].Value.(string) + ":" + args[2].Value.(string)
		if _, ok := c.f.identities[key]; !ok {
			return driver.RowsAffected(0), nil
		}
		delete(c.f.identities, key)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE batch_grant_jobs SET total_players=?"):
		jid := args[2].Value.(string)
		c.f.batchJobs[jid] = &sijBatchJob{total: args[0].Value.(int64), state: "running"}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE batch_grant_jobs SET succeeded_players=?"):
		jid := args[4].Value.(string)
		if j := c.f.batchJobs[jid]; j != nil {
			j.succeeded = args[0].Value.(int64)
			j.failed = args[1].Value.(int64)
			j.lastErr = args[2].Value.(string)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE batch_grant_jobs SET state=?"):
		jid := args[5].Value.(string)
		if j := c.f.batchJobs[jid]; j != nil {
			j.state = args[0].Value.(string)
			j.succeeded = args[1].Value.(int64)
			j.failed = args[2].Value.(int64)
			j.lastErr = args[3].Value.(string)
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO grants"):
		c.f.grantsCount++
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE boards SET settle_fence=?"):
		c.f.boardFence = uint64(args[0].Value.(int64))
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE boards SET frozen=TRUE,settled=TRUE"):
		c.f.boardSettled = true
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

func doSIJReq(mux *http.ServeMux, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestSavesRoutesAndCompressionLimits(t *testing.T) {
	f := newSIJFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	svc := New(db, true)
	svc.EnforceBans = true
	mux := http.NewServeMux()
	svc.Routes(mux)

	if w := doSIJReq(mux, "tok-sij", "GET", "/v1/games/sky-island/saves/main", ""); w.Code != 404 {
		t.Fatalf("expected 404 missing save, got %d", w.Code)
	}
	if w := doSIJReq(mux, "tok-sij", "PUT", "/v1/games/sky-island/saves/"+strings.Repeat("x", 65), `{}`); w.Code != 400 {
		t.Fatalf("expected 400 invalid_slot, got %d", w.Code)
	}

	// Put revision 0 -> 1 (identity)
	save1 := `{"hp":100}`
	putBody, _ := json.Marshal(map[string]any{"revision": 0, "schema_version": 1, "data": save1, "checksum": hash(save1)})
	if w := doSIJReq(mux, "tok-sij", "PUT", "/v1/games/sky-island/saves/main", string(putBody)); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":1`) {
		t.Fatalf("PUT save rev1 failed: %d %s", w.Code, w.Body.String())
	}

	// Revision conflict 409
	if w := doSIJReq(mux, "tok-sij", "PUT", "/v1/games/sky-island/saves/main", string(putBody)); w.Code != 409 {
		t.Fatalf("expected 409 revision_conflict, got %d", w.Code)
	}

	// Put revision 1 -> 2 using gzip + base64
	save2 := `{"hp":80}`
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(save2))
	_ = zw.Close()
	putGzip, _ := json.Marshal(map[string]any{
		"revision": 1, "schema_version": 1, "encoding": "gzip",
		"data": base64.StdEncoding.EncodeToString(gz.Bytes()), "checksum": hash(save2),
	})
	if w := doSIJReq(mux, "tok-sij", "PUT", "/v1/games/sky-island/saves/main", string(putGzip)); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":2`) {
		t.Fatalf("PUT gzip save failed: %d %s", w.Code, w.Body.String())
	}

	// GET save + GET history
	if w := doSIJReq(mux, "tok-sij", "GET", "/v1/games/sky-island/saves/main", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `80`) {
		t.Fatalf("GET save failed: %d %s", w.Code, w.Body.String())
	}
	if w := doSIJReq(mux, "tok-sij", "GET", "/v1/games/sky-island/saves/main/history", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":2`) {
		t.Fatalf("GET save history failed: %d %s", w.Code, w.Body.String())
	}

	// Restore revision 1 -> revision 3
	if w := doSIJReq(mux, "tok-sij", "PUT", "/v1/games/sky-island/saves/main", `{"revision":2,"restore_revision":1}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":3`) {
		t.Fatalf("restore save failed: %d %s", w.Code, w.Body.String())
	}

	// Soft DELETE -> revision 4
	if w := doSIJReq(mux, "tok-sij", "DELETE", "/v1/games/sky-island/saves/main", `{"revision":3}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"deleted":true`) {
		t.Fatalf("DELETE save failed: %d %s", w.Code, w.Body.String())
	}

	// Unpack > 1 MiB -> 413 save_too_large
	oversized := bytes.Repeat([]byte("a"), (1<<20)+10)
	var bigGZ bytes.Buffer
	bzw := gzip.NewWriter(&bigGZ)
	_, _ = bzw.Write(oversized)
	_ = bzw.Close()
	if _, err := unpack(bigGZ.Bytes()); err == nil {
		t.Fatalf("expected save_too_large error")
	}
}

func TestIdentityAndPlatformRoutes(t *testing.T) {
	f := newSIJFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	svc := New(db, true)
	svc.EnforceBans = true
	mux := http.NewServeMux()
	svc.Routes(mux)

	// Games + profile
	if w := doSIJReq(mux, "tok-sij", "POST", "/v1/games", `{"game_id":"new-game","name":"New"}`); w.Code != 200 || !f.games["new-game"] {
		t.Fatalf("POST /v1/games failed: %d %s", w.Code, w.Body.String())
	}
	if w := doSIJReq(mux, "", "GET", "/v1/games", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "sky-island") {
		t.Fatalf("GET /v1/games failed: %d", w.Code)
	}
	if w := doSIJReq(mux, "tok-sij", "GET", "/v1/games/sky-island/profile", ""); w.Code != 200 {
		t.Fatalf("GET profile failed: %d", w.Code)
	}
	if w := doSIJReq(mux, "tok-sij", "PATCH", "/v1/games/sky-island/profile", `{"name":"Alice2"}`); w.Code != 200 {
		t.Fatalf("PATCH profile failed: %d", w.Code)
	}
	if w := doSIJReq(mux, "tok-sij", "PATCH", "/v1/games/sky-island/profile", `{"name":"`+strings.Repeat("n", 65)+`"}`); w.Code != 400 {
		t.Fatalf("expected 400 name_too_long, got %d", w.Code)
	}

	// Guest auth (new, existing secret, invalid secret, banned, logout)
	if w := doSIJReq(mux, "", "POST", "/v1/auth/guest", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), "access_token") {
		t.Fatalf("new guest failed: %d %s", w.Code, w.Body.String())
	}
	if w := doSIJReq(mux, "", "POST", "/v1/auth/guest", `{"secret":"known-secret"}`); w.Code != 200 || !strings.Contains(w.Body.String(), "p-known") {
		t.Fatalf("existing guest failed: %d %s", w.Code, w.Body.String())
	}
	if w := doSIJReq(mux, "", "POST", "/v1/auth/guest", `{"secret":"wrong"}`); w.Code != 401 {
		t.Fatalf("expected 401 invalid_guest_secret, got %d", w.Code)
	}
	f.banned = true
	svc.InvalidateBanCache("p-known")
	if w := doSIJReq(mux, "", "POST", "/v1/auth/guest", `{"secret":"known-secret"}`); w.Code != 403 {
		t.Fatalf("expected 403 account_suspended, got %d", w.Code)
	}
	f.banned = false
	svc.InvalidateBanCache("p-known")

	// Platform sandbox ticket -> login -> bind -> unbind -> replay
	wTick1 := doSIJReq(mux, "tok-sij", "POST", "/v1/sandbox/tickets/steam", `{"game_id":"sky-island","subject":"st-1"}`)
	if wTick1.Code != 200 {
		t.Fatalf("sandbox ticket failed: %d %s", wTick1.Code, wTick1.Body.String())
	}
	var tick1Resp map[string]string
	_ = json.Unmarshal(wTick1.Body.Bytes(), &tick1Resp)

	wLogin := doSIJReq(mux, "", "POST", "/v1/platform/steam/login", `{"game_id":"sky-island","ticket":"`+tick1Resp["ticket"]+`"}`)
	if wLogin.Code != 200 {
		t.Fatalf("platform login failed: %d %s", wLogin.Code, wLogin.Body.String())
	}
	var loginResp map[string]string
	_ = json.Unmarshal(wLogin.Body.Bytes(), &loginResp)
	pToken := loginResp["access_token"]

	// Replay same ticket must 409
	if w := doSIJReq(mux, "", "POST", "/v1/platform/steam/login", `{"game_id":"sky-island","ticket":"`+tick1Resp["ticket"]+`"}`); w.Code != 409 {
		t.Fatalf("expected 409 platform_proof_replayed, got %d", w.Code)
	}

	// Bind second identity (taptap) to logged-in player, then unbind it, while unbinding last fails 409
	wTick2 := doSIJReq(mux, pToken, "POST", "/v1/sandbox/tickets/taptap", `{"game_id":"sky-island","subject":"tt-1"}`)
	var tick2Resp map[string]string
	_ = json.Unmarshal(wTick2.Body.Bytes(), &tick2Resp)
	if w := doSIJReq(mux, pToken, "POST", "/v1/platform/taptap/bind", `{"game_id":"sky-island","ticket":"`+tick2Resp["ticket"]+`"}`); w.Code != 200 {
		t.Fatalf("platform bind failed: %d %s", w.Code, w.Body.String())
	}
	wTick3 := doSIJReq(mux, pToken, "POST", "/v1/sandbox/tickets/taptap", `{"game_id":"sky-island","subject":"tt-1"}`)
	var tick3Resp map[string]string
	_ = json.Unmarshal(wTick3.Body.Bytes(), &tick3Resp)
	if w := doSIJReq(mux, pToken, "POST", "/v1/platform/taptap/unbind", `{"game_id":"sky-island","ticket":"`+tick3Resp["ticket"]+`"}`); w.Code != 200 {
		t.Fatalf("platform unbind failed: %d %s", w.Code, w.Body.String())
	}
	if w := doSIJReq(mux, pToken, "POST", "/v1/platform/steam/unbind", `{"game_id":"sky-island","ticket":"`+tick3Resp["ticket"]+`"}`); w.Code != 401 {
		t.Fatalf("expected 401 invalid_platform_proof for channel mismatch, got %d", w.Code)
	}

	// Logout
	if w := doSIJReq(mux, "tok-sij", "POST", "/v1/auth/logout", ``); w.Code != 200 {
		t.Fatalf("logout failed: %d %s", w.Code, w.Body.String())
	}

	// Non-sandbox restrictions
	prodSvc := New(db, false)
	prodMux := http.NewServeMux()
	prodSvc.Routes(prodMux)
	if w := doSIJReq(prodMux, "", "POST", "/v1/auth/guest", `{}`); w.Code != 403 {
		t.Fatalf("expected 403 sandbox_only in prod, got %d", w.Code)
	}
	if w := doSIJReq(prodMux, "", "POST", "/v1/platform/steam/login", `{"game_id":"sky-island","ticket":"abc"}`); w.Code != 503 {
		t.Fatalf("expected 503 real_provider_not_configured in prod, got %d", w.Code)
	}
}

type mockFencingLockStore struct {
	mu     sync.Mutex
	held   map[string]bool
	tokens map[string]uint64
}

func (m *mockFencingLockStore) SetNX(_ context.Context, key, _ string, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held[key] {
		return false, nil
	}
	m.held[key] = true
	return true, nil
}
func (m *mockFencingLockStore) AcquireFenced(_ context.Context, key, _ string, _ time.Duration) (bool, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held[key] {
		return false, 0, nil
	}
	m.held[key] = true
	m.tokens[key]++
	return true, m.tokens[key], nil
}
func (m *mockFencingLockStore) Renew(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (m *mockFencingLockStore) Unlock(_ context.Context, key, _ string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.held, key)
	return true, nil
}

var _ lock.FencingStore = (*mockFencingLockStore)(nil)

func TestDistributedJobs_MembersBatchAndAutoSettle(t *testing.T) {
	// Board member encoding/decoding + helpers
	mMax := encodeBoardMember("max", 500, 12345, "p1")
	rMax, ok := decodeBoardMember("max", mMax)
	if !ok || rMax.Player != "p1" || rMax.Score != 500 || rMax.Reached != 12345 {
		t.Fatalf("max decode mismatch: %+v ok=%v", rMax, ok)
	}
	mMin := encodeBoardMember("min", 42, 999, "p2")
	rMin, ok := decodeBoardMember("min", mMin)
	if !ok || rMin.Player != "p2" || rMin.Score != 42 || rMin.Reached != 999 {
		t.Fatalf("min decode mismatch: %+v ok=%v", rMin, ok)
	}
	if _, ok := decodeBoardMember("max", "bad-member"); ok {
		t.Fatalf("expected invalid member rejected")
	}
	if zk, hk, ek := boardRedisKeys("g", "b", "s"); zk == "" || hk == "" || ek == "" {
		t.Fatalf("empty board keys")
	}
	if d := jitterBoardTTL(); d < 5*time.Minute || d >= 6*time.Minute {
		t.Fatalf("unexpected jitter ttl: %v", d)
	}

	f := newSIJFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	store := &mockFencingLockStore{
		held:   map[string]bool{"mv:lock:settle:sky-island:b2:s1": true},
		tokens: map[string]uint64{},
	}
	svc := New(db, true)
	svc.EnforceBans = true
	svc.LockStore = store
	ctx := context.Background()

	// handleRewardBatchMessage: bad JSON, explicit players -> completed, BroadcastAll -> completed, invalid item -> failed
	if err := svc.handleRewardBatchMessage(ctx, mq.Message{Payload: []byte("{")}); err == nil {
		t.Fatalf("expected JSON error")
	}
	explicitPayload, _ := json.Marshal(rewardBatchPayload{
		JobID: "bj-1", GameID: "sky-island", RequestID: "r1", Item: "wood", Amount: 2, Players: []string{"p1"},
	})
	if err := svc.handleRewardBatchMessage(ctx, mq.Message{Payload: explicitPayload}); err != nil {
		t.Fatalf("explicit batch failed: %v", err)
	}
	if f.batchJobs["bj-1"].state != "completed" || f.batchJobs["bj-1"].succeeded != 1 {
		t.Fatalf("unexpected bj-1: %+v", f.batchJobs["bj-1"])
	}

	broadcastPayload, _ := json.Marshal(rewardBatchPayload{
		JobID: "bj-2", GameID: "sky-island", RequestID: "r2", Item: "gem", Amount: 3, BroadcastAll: true,
	})
	if err := svc.handleRewardBatchMessage(ctx, mq.Message{Payload: broadcastPayload}); err != nil {
		t.Fatalf("broadcast batch failed: %v", err)
	}
	if f.batchJobs["bj-2"].state != "completed" || f.batchJobs["bj-2"].succeeded != 2 {
		t.Fatalf("unexpected bj-2: %+v", f.batchJobs["bj-2"])
	}

	failPayload, _ := json.Marshal(rewardBatchPayload{
		JobID: "bj-3", GameID: "sky-island", RequestID: "r3", Item: "unknown", Amount: 1, Players: []string{"p1"},
	})
	if err := svc.handleRewardBatchMessage(ctx, mq.Message{Payload: failPayload}); err != nil {
		t.Fatalf("fail batch returned err: %v", err)
	}
	if f.batchJobs["bj-3"].state != "failed" || f.batchJobs["bj-3"].failed != 1 {
		t.Fatalf("unexpected bj-3: %+v", f.batchJobs["bj-3"])
	}

	// runAutoSettleCycle: b2 is locked (skipped), b1 acquires fence token=1 and settles!
	svc.runAutoSettleCycle(ctx)
	if !f.boardSettled || f.boardFence != 1 || f.grantsCount < 4 {
		t.Fatalf("expected b1 settled with fence=1, got settled=%v fence=%d grants=%d", f.boardSettled, f.boardFence, f.grantsCount)
	}
}

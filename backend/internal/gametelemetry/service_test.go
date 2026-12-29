package gametelemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"miniverse/backend/internal/gamebackend"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type telEventRow struct {
	id, gameID, playerID, sessionID, version, name string
	props                                          []byte
	clientTS, createdAt                            int64
}

type telStatDef struct {
	mode             string
	minV, maxV, maxD float64
	minInterval      int
}

type telPlayerStat struct {
	val               float64
	count, lastReport int64
}

type telGlobalStat struct {
	total, maxV, minV float64
	count             int64
}

type telFeedbackRow struct {
	id, gameID, playerID, category, version, scene, message, status string
	meta                                                            []byte
	createdAt, updatedAt                                            int64
}

type telLiveCfg struct {
	version   int64
	etag      string
	payload   []byte
	updatedBy string
	updatedAt int64
}

type steamTelemetryFixture struct {
	mu                sync.Mutex
	batches           map[string]bool
	events            []telEventRow
	statDefs          map[string]telStatDef
	playerStat        map[string]telPlayerStat
	globalStat        map[string]telGlobalStat
	globalUpsertCalls int
	feedbacks         []telFeedbackRow
	liveCfg           map[string]telLiveCfg
	audits            int
}

type telConn struct{ f *steamTelemetryFixture }
type telDriver struct{}
type telTx struct{}
type telRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func newSteamTelemetryFixture() *steamTelemetryFixture {
	return &steamTelemetryFixture{
		batches: map[string]bool{},
		statDefs: map[string]telStatDef{
			"sky-island|matches_started": {mode: "inc", minV: 0, maxV: 1000, maxD: 10, minInterval: 0},
			"sky-island|best_wave":       {mode: "max", minV: 0, maxV: 500, maxD: 500, minInterval: 60},
			"sky-island|best_wave_fast":  {mode: "max", minV: 0, maxV: 500, maxD: 500, minInterval: 0},
		},
		playerStat: map[string]telPlayerStat{},
		globalStat: map[string]telGlobalStat{},
		liveCfg: map[string]telLiveCfg{
			"sky-island|default": {
				version:   1,
				etag:      "v1-initial",
				payload:   []byte(`{"drop_rate":1.0}`),
				updatedBy: "system",
				updatedAt: 1000,
			},
		},
	}
}

func (f *steamTelemetryFixture) Connect(context.Context) (driver.Conn, error) {
	return &telConn{f: f}, nil
}
func (f *steamTelemetryFixture) Driver() driver.Driver        { return telDriver{} }
func (telDriver) Open(string) (driver.Conn, error)            { return nil, errors.New("use connector") }
func (*telConn) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unsupported") }
func (*telConn) Close() error                                 { return nil }
func (*telConn) Begin() (driver.Tx, error)                    { return telTx{}, nil }
func (telTx) Commit() error                                   { return nil }
func (telTx) Rollback() error                                 { return nil }
func (r *telRows) Columns() []string                          { return r.cols }
func (*telRows) Close() error                                 { return nil }
func (r *telRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

func (c *telConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.Contains(q, "FROM sessions"):
		return &telRows{cols: []string{"player_id"}, values: [][]driver.Value{{"player-1"}}}, nil
	case strings.Contains(q, "SELECT active FROM games"):
		return &telRows{cols: []string{"active"}, values: [][]driver.Value{{true}}}, nil
	case strings.Contains(q, "FROM gm_sessions"):
		return &telRows{cols: []string{"id", "role", "salt"}, values: [][]driver.Value{{"admin-1", "admin", "prod-salt"}}}, nil
	case strings.Contains(q, "FROM gm_access"):
		return &telRows{cols: []string{"c"}, values: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "FROM game_stat_defs WHERE game_id=? AND stat_key=?"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string)
		def, ok := c.f.statDefs[k]
		if !ok {
			return &telRows{cols: []string{"agg_mode", "min_value", "max_value", "max_delta", "min_interval_sec"}}, nil
		}
		return &telRows{
			cols:   []string{"agg_mode", "min_value", "max_value", "max_delta", "min_interval_sec"},
			values: [][]driver.Value{{def.mode, def.minV, def.maxV, def.maxD, int64(def.minInterval)}},
		}, nil
	case strings.Contains(q, "FROM player_stats WHERE game_id=? AND player_id=? AND stat_key=?"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		ps, ok := c.f.playerStat[k]
		if !ok {
			return &telRows{cols: []string{"val", "report_count", "last_reported_at"}}, nil
		}
		return &telRows{
			cols:   []string{"val", "report_count", "last_reported_at"},
			values: [][]driver.Value{{ps.val, ps.count, ps.lastReport}},
		}, nil
	case strings.Contains(q, "SELECT 1 FROM player_feedback WHERE game_id=? AND id=?"):
		gid, id := args[0].Value.(string), args[1].Value.(string)
		for _, fb := range c.f.feedbacks {
			if fb.gameID == gid && fb.id == id {
				return &telRows{cols: []string{"1"}, values: [][]driver.Value{{int64(1)}}}, nil
			}
		}
		return &telRows{cols: []string{"1"}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM player_feedback"):
		gameID, pid, cutoff := args[0].Value.(string), args[1].Value.(string), args[2].Value.(int64)
		var cnt int64
		for _, fb := range c.f.feedbacks {
			if fb.gameID == gameID && fb.playerID == pid && fb.createdAt >= cutoff {
				cnt++
			}
		}
		return &telRows{cols: []string{"c"}, values: [][]driver.Value{{cnt}}}, nil
	case strings.Contains(q, "FROM live_configs WHERE game_id=? AND env=?"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string)
		lc, ok := c.f.liveCfg[k]
		if !ok {
			return &telRows{cols: []string{"version", "etag", "payload_json", "updated_by", "updated_at"}}, nil
		}
		return &telRows{
			cols:   []string{"version", "etag", "payload_json", "updated_by", "updated_at"},
			values: [][]driver.Value{{lc.version, lc.etag, lc.payload, lc.updatedBy, lc.updatedAt}},
		}, nil
	case strings.Contains(q, "SELECT version FROM live_configs"):
		k := args[0].Value.(string) + "|default"
		lc, ok := c.f.liveCfg[k]
		if !ok {
			return &telRows{cols: []string{"version"}}, nil
		}
		return &telRows{cols: []string{"version"}, values: [][]driver.Value{{lc.version}}}, nil
	case strings.Contains(q, "FROM player_feedback WHERE"):
		gameID := args[0].Value.(string)
		var rows [][]driver.Value
		for _, fb := range c.f.feedbacks {
			if fb.gameID == gameID {
				rows = append(rows, []driver.Value{fb.id, fb.playerID, fb.category, fb.version, fb.scene, fb.message, fb.meta, fb.status, fb.createdAt, fb.updatedAt})
			}
		}
		return &telRows{
			cols:   []string{"id", "player_id", "category", "client_version", "scene", "message", "meta_json", "status", "created_at", "updated_at"},
			values: rows,
		}, nil
	case strings.Contains(q, "SELECT COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		gameID, since, until := args[0].Value.(string), args[1].Value.(int64), args[2].Value.(int64)
		players := map[string]bool{}
		var total int64
		for _, ev := range c.f.events {
			if ev.gameID == gameID && ev.createdAt >= since && ev.createdAt <= until {
				total++
				players[ev.playerID] = true
			}
		}
		return &telRows{cols: []string{"c", "p"}, values: [][]driver.Value{{total, int64(len(players))}}}, nil
	case strings.Contains(q, "SELECT event_name, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		counts := map[string]int64{}
		players := map[string]map[string]bool{}
		for _, ev := range c.f.events {
			counts[ev.name]++
			if players[ev.name] == nil {
				players[ev.name] = map[string]bool{}
			}
			players[ev.name][ev.playerID] = true
		}
		var rows [][]driver.Value
		for name, cnt := range counts {
			rows = append(rows, []driver.Value{name, cnt, int64(len(players[name]))})
		}
		return &telRows{cols: []string{"event_name", "c", "p"}, values: rows}, nil
	case strings.Contains(q, "SELECT client_version, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		counts := map[string]int64{}
		players := map[string]map[string]bool{}
		for _, ev := range c.f.events {
			counts[ev.version]++
			if players[ev.version] == nil {
				players[ev.version] = map[string]bool{}
			}
			players[ev.version][ev.playerID] = true
		}
		var rows [][]driver.Value
		for ver, cnt := range counts {
			rows = append(rows, []driver.Value{ver, cnt, int64(len(players[ver]))})
		}
		return &telRows{cols: []string{"client_version", "c", "p"}, values: rows}, nil
	case strings.Contains(q, "GROUP BY match_id"):
		type agg struct {
			start, completed, manualQuit, disconnect int64
		}
		byMatch := map[string]*agg{}
		for _, ev := range c.f.events {
			if ev.name != "match_start" && ev.name != "match_end" {
				continue
			}
			var props map[string]any
			_ = json.Unmarshal(ev.props, &props)
			mid, _ := props["match_id"].(string)
			reason, _ := props["reason"].(string)
			if mid == "" {
				continue
			}
			a := byMatch[mid]
			if a == nil {
				a = &agg{}
				byMatch[mid] = a
			}
			if ev.name == "match_start" {
				a.start = 1
			} else if ev.name == "match_end" {
				switch reason {
				case "", "completed":
					a.completed = 1
				case "manual_quit":
					a.manualQuit = 1
				case "disconnect":
					a.disconnect = 1
				}
			}
		}
		var rows [][]driver.Value
		for mid, a := range byMatch {
			rows = append(rows, []driver.Value{mid, a.start, a.completed, a.manualQuit, a.disconnect})
		}
		return &telRows{
			cols:   []string{"match_id", "has_start", "has_completed", "has_manual_quit", "has_disconnect"},
			values: rows,
		}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *telConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	switch {
	case strings.HasPrefix(q, "INSERT IGNORE INTO telemetry_batches"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if c.f.batches[k] {
			return driver.RowsAffected(0), nil
		}
		c.f.batches[k] = true
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT IGNORE INTO telemetry_events"):
		c.f.events = append(c.f.events, telEventRow{
			id:        args[0].Value.(string),
			gameID:    args[1].Value.(string),
			playerID:  args[2].Value.(string),
			sessionID: args[3].Value.(string),
			version:   args[4].Value.(string),
			name:      args[5].Value.(string),
			props:     args[6].Value.([]byte),
			clientTS:  args[7].Value.(int64),
			createdAt: args[8].Value.(int64),
		})
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT IGNORE INTO player_stats"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if _, ok := c.f.playerStat[k]; ok {
			return driver.RowsAffected(0), nil
		}
		c.f.playerStat[k] = telPlayerStat{}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE player_stats"):
		k := args[3].Value.(string) + "|" + args[4].Value.(string) + "|" + args[5].Value.(string)
		ps := c.f.playerStat[k]
		ps.val = args[0].Value.(float64)
		ps.count++
		ps.lastReport = args[1].Value.(int64)
		c.f.playerStat[k] = ps
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO global_stats"):
		c.f.globalUpsertCalls++
		k := args[0].Value.(string) + "|" + args[1].Value.(string)
		totalDelta := args[2].Value.(float64)
		val := args[3].Value.(float64)
		sampleDelta := args[5].Value.(int64)
		gs, ok := c.f.globalStat[k]
		if !ok {
			c.f.globalStat[k] = telGlobalStat{total: totalDelta, maxV: val, minV: val, count: sampleDelta}
		} else {
			gs.total += args[7].Value.(float64)
			if val > gs.maxV {
				gs.maxV = val
			}
			if val < gs.minV {
				gs.minV = val
			}
			gs.count += args[8].Value.(int64)
			c.f.globalStat[k] = gs
		}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO player_feedback"):
		c.f.feedbacks = append(c.f.feedbacks, telFeedbackRow{
			id:        args[0].Value.(string),
			gameID:    args[1].Value.(string),
			playerID:  args[2].Value.(string),
			category:  args[3].Value.(string),
			version:   args[4].Value.(string),
			scene:     args[5].Value.(string),
			message:   args[6].Value.(string),
			meta:      args[7].Value.([]byte),
			status:    "open",
			createdAt: args[8].Value.(int64),
			updatedAt: args[9].Value.(int64),
		})
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE player_feedback SET status=?"):
		st, gid, id := args[0].Value.(string), args[2].Value.(string), args[3].Value.(string)
		for i := range c.f.feedbacks {
			if c.f.feedbacks[i].gameID == gid && c.f.feedbacks[i].id == id {
				c.f.feedbacks[i].status = st
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	case strings.HasPrefix(q, "INSERT IGNORE INTO live_configs"):
		k := args[0].Value.(string) + "|default"
		if _, ok := c.f.liveCfg[k]; !ok {
			c.f.liveCfg[k] = telLiveCfg{version: 0, payload: []byte(`{}`)}
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	case strings.HasPrefix(q, "UPDATE live_configs SET version=?"):
		k := args[5].Value.(string) + "|default"
		c.f.liveCfg[k] = telLiveCfg{
			version:   args[0].Value.(int64),
			etag:      args[1].Value.(string),
			payload:   args[2].Value.([]byte),
			updatedBy: args[3].Value.(string),
			updatedAt: args[4].Value.(int64),
		}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO audits("):
		c.f.audits++
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected exec: " + q)
	}
}

func TestTelemetryBatchDedupAndAbandonRateOverview(t *testing.T) {
	f := newSteamTelemetryFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	svc := New(gb)
	mux := http.NewServeMux()
	svc.Routes(mux)

	body := `{
		"batch_id":"batch-1",
		"events":[
			{"event_name":"match_start","client_version":"0.4.0","props":{"match_id":"m1"}},
			{"event_name":"match_end","client_version":"0.4.0","props":{"match_id":"m1","reason":"completed"}},
			{"event_name":"match_start","client_version":"0.4.0","props":{"match_id":"m2"}},
			{"event_name":"match_end","client_version":"0.4.0","props":{"match_id":"m2","reason":"manual_quit"}},
			{"event_name":"match_start","client_version":"0.4.0","props":{"match_id":"m3"}}
		]
	}`
	req := httptest.NewRequest("POST", "/v1/games/sky-island/telemetry/events:batch", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok-1")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"accepted":5`) {
		t.Fatalf("unexpected batch response: %d %s", rec.Code, rec.Body.String())
	}

	dupReq := httptest.NewRequest("POST", "/v1/games/sky-island/telemetry/events:batch", strings.NewReader(body))
	dupReq.Header.Set("Authorization", "Bearer tok-1")
	dupRec := httptest.NewRecorder()
	mux.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != 200 || !strings.Contains(dupRec.Body.String(), `"duplicate":true`) {
		t.Fatalf("expected duplicate batch dedupe, got %d %s", dupRec.Code, dupRec.Body.String())
	}

	ovReq := httptest.NewRequest("GET", "/gm/games/sky-island/telemetry/overview", nil)
	ovReq.Header.Set("Authorization", "Bearer gm-tok")
	ovRec := httptest.NewRecorder()
	mux.ServeHTTP(ovRec, ovReq)
	if ovRec.Code != 200 {
		t.Fatalf("overview failed: %d %s", ovRec.Code, ovRec.Body.String())
	}
	var ov struct {
		TotalEvents int64 `json:"total_events"`
		MatchFunnel struct {
			Started     int64   `json:"started_matches"`
			Completed   int64   `json:"completed_matches"`
			ManualQuit  int64   `json:"manual_quit_matches"`
			CrashOrQuit int64   `json:"unmatched_crash_or_force_quit"`
			AbandonRate float64 `json:"abandon_rate"`
		} `json:"match_funnel"`
	}
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.TotalEvents != 5 || ov.MatchFunnel.Started != 3 || ov.MatchFunnel.Completed != 1 || ov.MatchFunnel.ManualQuit != 1 || ov.MatchFunnel.CrashOrQuit != 1 {
		t.Fatalf("unexpected overview funnel: %+v", ov)
	}
	if math.Abs(ov.MatchFunnel.AbandonRate-(2.0/3.0)) > 0.001 {
		t.Fatalf("unexpected abandon_rate: %f", ov.MatchFunnel.AbandonRate)
	}
}

func TestStatsBoundsRateLimitAndLockFreeGlobalSemantics(t *testing.T) {
	f := newSteamTelemetryFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	svc := New(gb)
	mux := http.NewServeMux()
	svc.Routes(mux)

	postStat := func(stat string, val float64) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/games/sky-island/stats/"+stat+"/report", strings.NewReader(fmt.Sprintf(`{"value":%v}`, val)))
		req.Header.Set("Authorization", "Bearer tok-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if r := postStat("missing_stat", 1); r.Code != 404 {
		t.Fatalf("expected 404 stat_not_defined, got %d %s", r.Code, r.Body.String())
	}
	if r := postStat("matches_started", 99); r.Code != 400 {
		t.Fatalf("expected 400 stat_out_of_bounds for delta>10, got %d %s", r.Code, r.Body.String())
	}
	if r := postStat("matches_started", 2); r.Code != 200 || !strings.Contains(r.Body.String(), `"value":2`) {
		t.Fatalf("expected inc value 2, got %d %s", r.Code, r.Body.String())
	}
	if r := postStat("best_wave", 15); r.Code != 200 {
		t.Fatalf("expected first best_wave report 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postStat("best_wave", 20); r.Code != 429 || !strings.Contains(r.Body.String(), "stat_report_too_frequent") {
		t.Fatalf("expected 429 stat_report_too_frequent, got %d %s", r.Code, r.Body.String())
	}

	// Verify max mode: reporting a lower value keeps player max and does NOT pollute global_stats.
	upsertsBefore := f.globalUpsertCalls
	if r := postStat("best_wave_fast", 30); r.Code != 200 {
		t.Fatalf("first best_wave_fast failed: %d %s", r.Code, r.Body.String())
	}
	if f.globalUpsertCalls != upsertsBefore+1 {
		t.Fatalf("expected 1 global_stats upsert, got %d", f.globalUpsertCalls-upsertsBefore)
	}
	if r := postStat("best_wave_fast", 10); r.Code != 200 || !strings.Contains(r.Body.String(), `"value":30`) {
		t.Fatalf("lower max report should keep 30, got %d %s", r.Code, r.Body.String())
	}
	if f.globalUpsertCalls != upsertsBefore+1 {
		t.Fatalf("lower max report should not touch global_stats, got %d upserts", f.globalUpsertCalls-upsertsBefore)
	}
	gs := f.globalStat["sky-island|best_wave_fast"]
	if gs.total != 30 || gs.count != 1 {
		t.Fatalf("unexpected global_stats for best_wave_fast: %+v", gs)
	}
}

func TestFeedbackRateLimitCSVLiveConfigAndHandleRawMetrics(t *testing.T) {
	f := newSteamTelemetryFixture()
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	svc := New(gb)
	mux := http.NewServeMux()
	svc.Routes(mux)

	for i := 0; i < 3; i++ {
		msg := "normal feedback"
		if i == 0 {
			msg = "=cmd|'/C calc'!A0"
		}
		req := httptest.NewRequest("POST", "/v1/games/sky-island/feedback", strings.NewReader(fmt.Sprintf(`{"category":"bug","client_version":"0.4.0","scene":"boss1","message":%q}`, msg)))
		req.Header.Set("Authorization", "Bearer tok-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("feedback %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	req4 := httptest.NewRequest("POST", "/v1/games/sky-island/feedback", strings.NewReader(`{"category":"bug","message":"spam"}`))
	req4.Header.Set("Authorization", "Bearer tok-1")
	rec4 := httptest.NewRecorder()
	mux.ServeHTTP(rec4, req4)
	if rec4.Code != 429 || !strings.Contains(rec4.Body.String(), "feedback_rate_limited") {
		t.Fatalf("expected 429 feedback_rate_limited, got %d %s", rec4.Code, rec4.Body.String())
	}

	snapBefore := gb.TelemetryRecorder().Snapshot(nil, 30, "")
	csvReq := httptest.NewRequest("GET", "/gm/games/sky-island/feedback?format=csv", nil)
	csvReq.Header.Set("Authorization", "Bearer gm-tok")
	csvRec := httptest.NewRecorder()
	mux.ServeHTTP(csvRec, csvReq)
	if csvRec.Code != 200 || !strings.Contains(csvRec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(csvRec.Body.String(), "'=cmd") {
		t.Fatalf("unexpected CSV response: %d %s %s", csvRec.Code, csvRec.Header().Get("Content-Type"), csvRec.Body.String())
	}

	lcReq1 := httptest.NewRequest("GET", "/v1/games/sky-island/live-config", nil)
	lcReq1.Header.Set("Authorization", "Bearer tok-1")
	lcRec1 := httptest.NewRecorder()
	mux.ServeHTTP(lcRec1, lcReq1)
	if lcRec1.Code != 200 || lcRec1.Header().Get("ETag") != `"v1-initial"` {
		t.Fatalf("unexpected live-config response: %d ETag=%s body=%s", lcRec1.Code, lcRec1.Header().Get("ETag"), lcRec1.Body.String())
	}

	lcReq2 := httptest.NewRequest("GET", "/v1/games/sky-island/live-config", nil)
	lcReq2.Header.Set("Authorization", "Bearer tok-1")
	lcReq2.Header.Set("If-None-Match", `"v1-initial"`)
	lcRec2 := httptest.NewRecorder()
	mux.ServeHTTP(lcRec2, lcReq2)
	if lcRec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", lcRec2.Code)
	}

	// Verify HandleRaw recorded HTTP telemetry for feedback CSV + both live-config calls (3 requests).
	snapAfter := gb.TelemetryRecorder().Snapshot(nil, 30, "")
	if snapAfter.TotalRequests != snapBefore.TotalRequests+3 {
		t.Fatalf("expected HandleRaw to record 3 requests, got delta=%d", snapAfter.TotalRequests-snapBefore.TotalRequests)
	}

	putReq := httptest.NewRequest("PUT", "/gm/games/sky-island/live-config", strings.NewReader(`{"config":{"drop_rate":1.5},"reason":"weekend event"}`))
	putReq.Header.Set("Authorization", "Bearer gm-tok")
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, putReq)
	if putRec.Code != 200 || !strings.Contains(putRec.Body.String(), `"version":2`) || f.audits != 1 {
		t.Fatalf("unexpected live-config PUT: %d %s audits=%d", putRec.Code, putRec.Body.String(), f.audits)
	}
}

func TestSteamTelemetryRealMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN not set; skipping real MySQL 8.4 integration test")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	gb := gamebackend.New(db, true)
	svc := New(gb)
	mux := http.NewServeMux()
	gb.Routes(mux)
	svc.Routes(mux)

	// Guest login via HTTP (empty secret provisions a new guest account)
	loginReq := httptest.NewRequest("POST", "/v1/auth/guest", strings.NewReader(`{}`))
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != 200 {
		t.Fatalf("guest login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginData struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginData); err != nil {
		t.Fatal(err)
	}

	// Batch telemetry events with match_start + match_end
	evBody := fmt.Sprintf(`{
		"batch_id":"mysql-batch-%d",
		"events":[
			{"event_name":"match_start","client_version":"0.4.1","props":{"match_id":"real-m1"}},
			{"event_name":"match_end","client_version":"0.4.1","props":{"match_id":"real-m1","reason":"completed"}},
			{"event_name":"match_start","client_version":"0.4.1","props":{"match_id":"real-m2"}}
		]
	}`, time.Now().UnixNano())
	evReq := httptest.NewRequest("POST", "/v1/games/sky-island/telemetry/events:batch", strings.NewReader(evBody))
	evReq.Header.Set("Authorization", "Bearer "+loginData.Token)
	evRec := httptest.NewRecorder()
	mux.ServeHTTP(evRec, evReq)
	if evRec.Code != 200 || !strings.Contains(evRec.Body.String(), `"accepted":3`) {
		t.Fatalf("real MySQL batch failed: %d %s", evRec.Code, evRec.Body.String())
	}

	// Concurrent stat reports on best_wave (tests INSERT IGNORE + lock-free global_stats upsert)
	var wg sync.WaitGroup
	statErrs := make([]int, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRequest("POST", "/v1/games/sky-island/stats/best_wave/report", strings.NewReader(fmt.Sprintf(`{"value":%d}`, 10+idx)))
			r.Header.Set("Authorization", "Bearer "+loginData.Token)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			statErrs[idx] = w.Code
		}(i)
	}
	wg.Wait()
	for idx, code := range statErrs {
		if code != 200 {
			t.Fatalf("concurrent stat report %d returned %d", idx, code)
		}
	}

	// Verify ONLY_FULL_GROUP_BY TelemetryOverview works cleanly on real MySQL 8.4
	ov, err := svc.TelemetryOverview(context.Background(), "sky-island", "0.4.1", 0, time.Now().Unix()+60)
	if err != nil {
		t.Fatalf("real MySQL TelemetryOverview failed: %v", err)
	}
	funnel, _ := ov["match_funnel"].(map[string]any)
	if funnel["started_matches"].(int64) < 2 || funnel["completed_matches"].(int64) < 1 {
		t.Fatalf("unexpected real MySQL funnel: %+v", ov)
	}
}

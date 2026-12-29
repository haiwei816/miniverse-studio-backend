package aiops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/gametelemetry"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type mcpFixture struct {
	role             string
	allowedGames     map[string]bool
	requestsCreated  int
	lastCreatedKind  string
	lastCreatedState string
	auditsCreated    int
	mailExpired      bool
}

type mcpConn struct{ f *mcpFixture }
type mcpDriver struct{}
type mcpTx struct{}
type mcpRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func (f *mcpFixture) Connect(context.Context) (driver.Conn, error) { return &mcpConn{f}, nil }
func (*mcpFixture) Driver() driver.Driver                        { return mcpDriver{} }
func (mcpDriver) Open(string) (driver.Conn, error)               { return nil, errors.New("use connector") }
func (*mcpConn) Prepare(string) (driver.Stmt, error)             { return nil, errors.New("unsupported") }
func (*mcpConn) Close() error                                    { return nil }
func (*mcpConn) Begin() (driver.Tx, error)                       { return mcpTx{}, nil }
func (mcpTx) Commit() error                                      { return nil }
func (mcpTx) Rollback() error                                    { return nil }

func (c *mcpConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "FROM gm_sessions"):
		return &mcpRows{cols: []string{"id", "role", "salt"}, values: [][]driver.Value{{"actor-1", c.f.role, "sandbox-fixture-" + c.f.role}}}, nil
	case strings.Contains(q, "FROM gm_access"):
		game := args[1].Value.(string)
		if c.f.allowedGames[game] {
			return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(1)}}}, nil
		}
		return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(q, "FROM items"):
		return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "FROM profiles WHERE game_id=? AND player_id=?"):
		return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "FROM profiles WHERE game_id=? AND player_id IN"):
		return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(len(args) - 1)}}}, nil
	case strings.Contains(q, "SELECT name FROM profiles"):
		return &mcpRows{cols: []string{"name"}, values: [][]driver.Value{{"Hero"}}}, nil
	case strings.Contains(q, "FROM activities WHERE game_id=?"):
		cfg := `{"id":"build-challenge","version":1,"kind":"cumulative","event_type":"building_upgraded","target":3,"starts_at":1,"ends_at":4102444800,"client_allowed":true,"item":"wood","reward_amount":5}`
		return &mcpRows{cols: []string{"id", "version", "config", "active"}, values: [][]driver.Value{{"build-challenge", int64(1), []byte(cfg), true}}}, nil
	case strings.Contains(q, "SELECT progress FROM activity_progress"):
		return &mcpRows{cols: []string{"progress"}, values: [][]driver.Value{{int64(3)}}}, nil
	case strings.Contains(q, "SELECT COUNT(*) FROM events"):
		return &mcpRows{cols: []string{"c"}, values: [][]driver.Value{{int64(3)}}}, nil
	case strings.Contains(q, "SELECT id FROM grants WHERE game_id=?"):
		return &mcpRows{cols: []string{"id"}, values: [][]driver.Value{{"grant-1"}}}, nil
	case strings.Contains(q, "FROM mail m JOIN grants g"):
		exp := time.Now().Add(time.Hour).Unix()
		if c.f.mailExpired {
			exp = 100
		}
		return &mcpRows{
			cols:   []string{"id", "title", "claimed", "deleted", "expires_at", "business_key", "item", "amount"},
			values: [][]driver.Value{{"mail-1", "奖励到账", int64(0), int64(0), exp, "activity:build-challenge:1:all", "wood", int64(5)}},
		}, nil
	case strings.Contains(q, "FROM inventory WHERE game_id=?"):
		return &mcpRows{cols: []string{"item", "amount"}, values: [][]driver.Value{{"wood", int64(0)}}}, nil
	case strings.Contains(q, "FROM inventory_ledger"):
		return &mcpRows{cols: []string{"id", "item", "delta", "balance", "reason", "business_key", "created_at"}}, nil
	case strings.Contains(q, "FROM gm_requests WHERE game_id=? AND id=?"):
		return &mcpRows{cols: []string{"creator", "kind", "payload"}}, nil
	case strings.Contains(q, "SELECT COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		return &mcpRows{cols: []string{"c", "p"}, values: [][]driver.Value{{int64(4), int64(2)}}}, nil
	case strings.Contains(q, "SELECT event_name, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		return &mcpRows{
			cols:   []string{"event_name", "c", "p"},
			values: [][]driver.Value{{"match_start", int64(2), int64(2)}, {"match_end", int64(2), int64(2)}},
		}, nil
	case strings.Contains(q, "SELECT client_version, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events"):
		return &mcpRows{
			cols:   []string{"client_version", "c", "p"},
			values: [][]driver.Value{{"0.4.0", int64(4), int64(2)}},
		}, nil
	case strings.Contains(q, "GROUP BY match_id"):
		return &mcpRows{
			cols: []string{"match_id", "has_start", "has_completed", "has_manual_quit", "has_disconnect"},
			values: [][]driver.Value{
				{"m1", int64(1), int64(1), int64(0), int64(0)},
				{"m2", int64(1), int64(0), int64(1), int64(0)},
			},
		}, nil
	case strings.Contains(q, "FROM player_feedback WHERE"):
		return &mcpRows{
			cols: []string{"id", "player_id", "category", "client_version", "scene", "message", "meta_json", "status", "created_at", "updated_at"},
			values: [][]driver.Value{
				{"fb-1", "p1", "balance", "0.4.0", "boss_1", "Boss damage too high", []byte(`{"wave":3}`), "open", int64(1700000100), int64(1700000100)},
			},
		}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *mcpConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.HasPrefix(q, "INSERT INTO gm_requests("):
		c.f.requestsCreated++
		c.f.lastCreatedKind = args[2].Value.(string)
		c.f.lastCreatedState = "pending"
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO audits("):
		c.f.auditsCreated++
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected exec: " + q)
	}
}

func (r *mcpRows) Columns() []string { return r.cols }
func (*mcpRows) Close() error        { return nil }
func (r *mcpRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

func callMCPHTTP(mux http.Handler, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/gm/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestMCPRBACAndCrossGameIsolation(t *testing.T) {
	f := &mcpFixture{role: "support", allowedGames: map[string]bool{"sky-island": true}}
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	ai := New(gb, OpsAgentInitConfig{})
	mux := http.NewServeMux()
	ai.mcpRoutes(mux)

	if rec := callMCPHTTP(mux, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); rec.Code != 401 {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	rec := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "propose_reward_compensation") || !strings.Contains(rec.Body.String(), "explain_reward_issue") {
		t.Fatalf("unexpected tools/list for support: %d %s", rec.Code, rec.Body.String())
	}

	rec = callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"propose_reward_compensation","arguments":{"game_id":"sky-island","player_id":"p1","item":"wood","amount":5,"reason":"test"}}}`)
	if !strings.Contains(rec.Body.String(), `"code":-32602`) || f.requestsCreated != 0 {
		t.Fatalf("support invoked write proposal: %s", rec.Body.String())
	}

	rec = callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"explain_reward_issue","arguments":{"game_id":"card-game","player_id":"p1"}}}`)
	if !strings.Contains(rec.Body.String(), `"isError":true`) || !strings.Contains(rec.Body.String(), "game_forbidden") {
		t.Fatalf("cross-game call not blocked: %s", rec.Body.String())
	}
}

func TestMCPExplainRewardIssueAndControlledProposal(t *testing.T) {
	f := &mcpFixture{role: "operator", allowedGames: map[string]bool{"sky-island": true}, mailExpired: true}
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	ai := New(gb, OpsAgentInitConfig{})
	mux := http.NewServeMux()
	ai.mcpRoutes(mux)

	rec := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"explain_reward_issue","arguments":{"game_id":"sky-island","player_id":"p1"}}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "reward_mail_expired") {
		t.Fatalf("explain_reward_issue missed expired mail: %s", rec.Body.String())
	}

	rec = callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"propose_reward_compensation","arguments":{"game_id":"sky-island","player_id":"p1","item":"wood","amount":5,"reason":"expired mail compensation"}}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"pending"`) || !strings.Contains(rec.Body.String(), `"requires_human_approval":true`) {
		t.Fatalf("proposal failed: %s", rec.Body.String())
	}
	if f.requestsCreated != 1 || f.lastCreatedKind != "reward" || f.auditsCreated != 1 {
		t.Fatalf("unexpected mutation counts: %+v", f)
	}
	var rpc struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatal(err)
	}
	if rpc.Result.StructuredContent["state"] != "pending" {
		t.Fatalf("expected pending state, got %+v", rpc.Result.StructuredContent)
	}
}

type fakeRealtimePort struct {
	drained []string
}

func (f *fakeRealtimePort) InspectRealtime(_ context.Context, gameID string) map[string]any {
	return map[string]any{"instance_id": "rt-api-1", "state": "Running", "game_id": gameID, "rooms": []any{}}
}

func (f *fakeRealtimePort) RequestInstanceDrain(_ context.Context, instanceID, _ string) error {
	f.drained = append(f.drained, instanceID)
	return nil
}

func TestMCPRemediationToolsRBACAndValidation(t *testing.T) {
	fSupport := &mcpFixture{role: "support", allowedGames: map[string]bool{"sky-island": true}}
	dbSupport := sql.OpenDB(fSupport)
	defer dbSupport.Close()
	aiSupport := New(gamebackend.New(dbSupport, true), OpsAgentInitConfig{})
	muxSupport := http.NewServeMux()
	aiSupport.mcpRoutes(muxSupport)

	listRec := callMCPHTTP(muxSupport, "tok", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if listRec.Code != 200 || !strings.Contains(listRec.Body.String(), "analyze_anomaly_cohort") || !strings.Contains(listRec.Body.String(), "dry_run_remediation") || strings.Contains(listRec.Body.String(), "propose_remediation_batch") {
		t.Fatalf("unexpected tools/list for support: %d %s", listRec.Code, listRec.Body.String())
	}

	callSupport := callMCPHTTP(muxSupport, "tok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"propose_remediation_batch","arguments":{"game_id":"sky-island","cohort_id":"coh-1","actions":[{"type":"inventory_clawback","item":"wood","amount":5}],"dry_run_summary":{"total_players":1},"reason":"test"}}}`)
	if !strings.Contains(callSupport.Body.String(), `"code":-32602`) || fSupport.requestsCreated != 0 {
		t.Fatalf("support should not call propose_remediation_batch: %s", callSupport.Body.String())
	}

	fOp := &mcpFixture{role: "operator", allowedGames: map[string]bool{"sky-island": true}}
	dbOp := sql.OpenDB(fOp)
	defer dbOp.Close()
	aiOp := New(gamebackend.New(dbOp, true), OpsAgentInitConfig{})
	aiOp.Realtime = &fakeRealtimePort{}
	muxOp := http.NewServeMux()
	aiOp.mcpRoutes(muxOp)

	rtInspect := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"inspect_realtime_rooms","arguments":{"game_id":"sky-island"}}}`)
	if rtInspect.Code != 200 || !strings.Contains(rtInspect.Body.String(), `"rt-api-1"`) {
		t.Fatalf("expected inspect_realtime_rooms output, got %s", rtInspect.Body.String())
	}

	healthDenied := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"inspect_service_health","arguments":{"game_id":"sky-island"}}}`)
	if !strings.Contains(healthDenied.Body.String(), "admin_required_for_global_health") {
		t.Fatalf("expected non-admin inspect_service_health with game_id rejected, got %s", healthDenied.Body.String())
	}

	noCohort := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"propose_remediation_batch","arguments":{"game_id":"sky-island","players":["p1"],"actions":[{"type":"inventory_clawback","item":"wood","amount":5}],"dry_run_summary":{"total_players":1},"reason":"test"}}}`)
	if !strings.Contains(noCohort.Body.String(), "cohort_grounding_required") || fOp.requestsCreated != 0 {
		t.Fatalf("expected cohort_grounding_required, got %s", noCohort.Body.String())
	}

	noDryRun := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"propose_remediation_batch","arguments":{"game_id":"sky-island","cohort_id":"coh-1","actions":[{"type":"inventory_clawback","item":"wood","amount":5}],"reason":"test"}}}`)
	if !strings.Contains(noDryRun.Body.String(), "dry_run_required") || fOp.requestsCreated != 0 {
		t.Fatalf("expected dry_run_required, got %s", noDryRun.Body.String())
	}

	freezeRec := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"propose_player_freeze","arguments":{"game_id":"sky-island","player_id":"p1","reason":"anomaly spike"}}}`)
	if freezeRec.Code != 200 || !strings.Contains(freezeRec.Body.String(), `"requires_human_approval":true`) || fOp.lastCreatedKind != "player_ban" {
		t.Fatalf("expected propose_player_freeze to create pending player_ban, got %s", freezeRec.Body.String())
	}

	drainRec := callMCPHTTP(muxOp, "tok", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"propose_instance_drain","arguments":{"game_id":"sky-island","instance_id":"rt-api-1","reason":"scheduled drain"}}}`)
	if drainRec.Code != 200 || !strings.Contains(drainRec.Body.String(), `"requires_human_approval":true`) || fOp.lastCreatedKind != "instance_drain" {
		t.Fatalf("expected propose_instance_drain to create pending instance_drain, got %s", drainRec.Body.String())
	}
}

func TestMCPTelemetryAndFeedbackReadTools(t *testing.T) {
	f := &mcpFixture{role: "support", allowedGames: map[string]bool{"sky-island": true}}
	db := sql.OpenDB(f)
	defer db.Close()
	gb := gamebackend.New(db, true)
	ai := New(gb, OpsAgentInitConfig{})
	ai.Telemetry = gametelemetry.New(gb)
	mux := http.NewServeMux()
	ai.mcpRoutes(mux)

	listRec := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if listRec.Code != 200 || !strings.Contains(listRec.Body.String(), "query_telemetry_summary") || !strings.Contains(listRec.Body.String(), "list_player_feedback") {
		t.Fatalf("expected new telemetry/feedback MCP tools in tools/list: %d %s", listRec.Code, listRec.Body.String())
	}

	telRec := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query_telemetry_summary","arguments":{"game_id":"sky-island","client_version":"0.4.0"}}}`)
	if telRec.Code != 200 || !strings.Contains(telRec.Body.String(), `"abandon_rate":0.5`) || !strings.Contains(telRec.Body.String(), `"started_matches":2`) {
		t.Fatalf("unexpected query_telemetry_summary response: %d %s", telRec.Code, telRec.Body.String())
	}

	fbRec := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_player_feedback","arguments":{"game_id":"sky-island","category":"balance"}}}`)
	if fbRec.Code != 200 || !strings.Contains(fbRec.Body.String(), "Boss damage too high") {
		t.Fatalf("unexpected list_player_feedback response: %d %s", fbRec.Code, fbRec.Body.String())
	}

	crossGame := callMCPHTTP(mux, "tok", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"query_telemetry_summary","arguments":{"game_id":"card-game"}}}`)
	if !strings.Contains(crossGame.Body.String(), `"isError":true`) || !strings.Contains(crossGame.Body.String(), "game_forbidden") {
		t.Fatalf("expected game_forbidden on cross-game telemetry query, got %s", crossGame.Body.String())
	}
}

package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestParseCohortCSVAndTiering(t *testing.T) {
	csv := "player_id,score\np1,100\np2,200\np1,100\n# comment\n\"p3\"\n"
	players, checksum := parseCohortCSV(csv)
	if len(players) != 3 || players[0] != "p1" || players[1] != "p2" || players[2] != "p3" {
		t.Fatalf("unexpected parsed players: %+v", players)
	}
	if checksum == "" {
		t.Fatalf("expected non-empty checksum")
	}
	_, checksum2 := parseCohortCSV(strings.ReplaceAll(csv, "\n", "\r\n"))
	if checksum != checksum2 {
		t.Fatalf("checksum should normalize CRLF: %s vs %s", checksum, checksum2)
	}

	t1, lbl1, _ := classifyCohortMember(false, false)
	t2, lbl2, _ := classifyCohortMember(false, true)
	t3, lbl3, _ := classifyCohortMember(true, true)
	if t1 != 1 || lbl1 != "unconsumed" || t2 != 2 || lbl2 != "consumed" || t3 != 3 || lbl3 != "high_spillover" {
		t.Fatalf("unexpected tiering: %d/%s %d/%s %d/%s", t1, lbl1, t2, lbl2, t3, lbl3)
	}

	r1, c1 := computeRemediationRisk(10, []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 5}})
	r2, c2 := computeRemediationRisk(600, []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 5}})
	r3, c3 := computeRemediationRisk(3, []RemediationAction{{Type: "save_rollback", Slot: "main", RollbackSteps: 1}})
	if r1 != "normal" || c1 != 0 || r2 != "high" || c2 != 5 || r3 != "high" || c3 != 3 {
		t.Fatalf("unexpected risk/canary: (%s,%d) (%s,%d) (%s,%d)", r1, c1, r2, c2, r3, c3)
	}
}

func TestValidateRemediationActions(t *testing.T) {
	ctx := context.Background()
	valid := []RemediationAction{
		{Type: "inventory_clawback", Item: "wood", Amount: 10, ConflictPolicy: "allow_debt"},
		{Type: "mail_revoke", Item: "wood", GrantKeyPrefix: "activity:"},
		{Type: "save_rollback", Slot: "main", RollbackSteps: 1},
		{Type: "reward_grant", Item: "wood", Amount: 2},
	}
	if err := validateRemediationActions(ctx, nil, "sky-island", valid); err != nil {
		t.Fatalf("expected valid actions, got %v", err)
	}
	badCases := [][]RemediationAction{
		{},
		{{Type: "unknown_op", Item: "wood"}},
		{{Type: "inventory_clawback", Item: "wood", Amount: 0, ConflictPolicy: "strict"}},
		{{Type: "inventory_clawback", Item: "wood", Amount: 5, ConflictPolicy: "drop_all"}},
		{{Type: "save_rollback", Slot: "main"}},
	}
	for i, tc := range badCases {
		if err := validateRemediationActions(ctx, nil, "sky-island", tc); err == nil {
			t.Fatalf("case %d should have failed validation", i)
		}
	}
}

type preflightConn struct{}
type preflightDriver struct{}
type preflightRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func (preflightDriver) Open(string) (driver.Conn, error) { return preflightConn{}, nil }
func (c preflightConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (c preflightConn) Close() error              { return nil }
func (c preflightConn) Begin() (driver.Tx, error) { return nil, errors.New("unsupported") }
func (c preflightConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "FROM items"):
		return &preflightRows{cols: []string{"req"}, values: [][]driver.Value{{"gated-festival"}}}, nil
	case strings.Contains(q, "SELECT active,config FROM activities"):
		cfg := `{"id":"gated-festival","version":1,"kind":"cumulative","event_type":"visit","target":1,"starts_at":2000,"ends_at":3000,"client_allowed":true,"item":"wood","reward_amount":1}`
		return &preflightRows{cols: []string{"active", "config"}, values: [][]driver.Value{{true, []byte(cfg)}}}, nil
	case strings.Contains(q, "FROM activities a JOIN items i"):
		return &preflightRows{cols: []string{"id", "config", "item"}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}
func (r *preflightRows) Columns() []string { return r.cols }
func (*preflightRows) Close() error        { return nil }
func (r *preflightRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

type preflightConnector struct{}

func (preflightConnector) Connect(context.Context) (driver.Conn, error) { return preflightConn{}, nil }
func (preflightConnector) Driver() driver.Driver                        { return preflightDriver{} }

func TestPreflightActivityConflict(t *testing.T) {
	db := sql.OpenDB(preflightConnector{})
	defer db.Close()
	s := New(db, true)

	conflicts, err := s.preflightActivity(context.Background(), "sky-island", Activity{
		ID: "early-drop", Version: 1, Kind: "cumulative", Event: "visit",
		Target: 1, Starts: 1000, Ends: 2500, ClientAllowed: true, Item: "wood", Amount: 5,
	})
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0]["code"] != "item_released_before_required_activity" {
		t.Fatalf("expected item_released_before_required_activity conflict, got %+v", conflicts)
	}
}

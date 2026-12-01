package aiops

import (
	"context"
	"strings"
	"testing"
)

func TestParseCohortCSVAndTiering(t *testing.T) {
	csv := "player_id,score\np1,100\np2,200\np1,100\n# comment\n\"p3\"\n"
	players, checksum := ParseCohortCSV(csv)
	if len(players) != 3 || players[0] != "p1" || players[1] != "p2" || players[2] != "p3" {
		t.Fatalf("unexpected parsed players: %+v", players)
	}
	if checksum == "" {
		t.Fatalf("expected non-empty checksum")
	}
	_, checksum2 := ParseCohortCSV(strings.ReplaceAll(csv, "\n", "\r\n"))
	if checksum != checksum2 {
		t.Fatalf("checksum should normalize CRLF: %s vs %s", checksum, checksum2)
	}

	t1, lbl1, _ := ClassifyCohortMember(false, false)
	t2, lbl2, _ := ClassifyCohortMember(false, true)
	t3, lbl3, _ := ClassifyCohortMember(true, true)
	if t1 != 1 || lbl1 != "unconsumed" || t2 != 2 || lbl2 != "consumed" || t3 != 3 || lbl3 != "high_spillover" {
		t.Fatalf("unexpected tiering: %d/%s %d/%s %d/%s", t1, lbl1, t2, lbl2, t3, lbl3)
	}

	r1, c1 := ComputeRemediationRisk(10, []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 5}})
	r2, c2 := ComputeRemediationRisk(600, []RemediationAction{{Type: "inventory_clawback", Item: "wood", Amount: 5}})
	r3, c3 := ComputeRemediationRisk(3, []RemediationAction{{Type: "save_rollback", Slot: "main", RollbackSteps: 1}})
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
	if err := ValidateRemediationActions(ctx, nil, "sky-island", valid); err != nil {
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
		if err := ValidateRemediationActions(ctx, nil, "sky-island", tc); err == nil {
			t.Fatalf("case %d should have failed validation", i)
		}
	}
}

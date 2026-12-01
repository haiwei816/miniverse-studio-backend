package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/mq"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type RemediationAction struct {
	Type           string `json:"type"`
	Item           string `json:"item,omitempty"`
	Amount         int64  `json:"amount,omitempty"`
	ConflictPolicy string `json:"conflict_policy,omitempty"`
	GrantKeyPrefix string `json:"grant_key_prefix,omitempty"`
	WindowStart    int64  `json:"window_start,omitempty"`
	WindowEnd      int64  `json:"window_end,omitempty"`
	Slot           string `json:"slot,omitempty"`
	TargetRevision int64  `json:"target_revision,omitempty"`
	RollbackSteps  int64  `json:"rollback_steps,omitempty"`
}

type RemediationDryRunSummary struct {
	TotalPlayers       int    `json:"total_players"`
	DirectSucceedCount int    `json:"direct_succeed_count"`
	ClampedOrDebtCount int    `json:"clamped_or_debt_count"`
	ManualReviewCount  int    `json:"manual_review_count"`
	TotalClawback      int64  `json:"total_clawback_amount"`
	TotalNewDebt       int64  `json:"total_new_debt_amount"`
	MailsToRevoke      int    `json:"mails_to_revoke"`
	SavesToRollback    int    `json:"saves_to_rollback"`
	GrantsToIssue      int    `json:"grants_to_issue"`
	RiskLevel          string `json:"risk_level"`
	RecommendedCanary  int    `json:"recommended_canary"`
	SummaryText        string `json:"summary_text"`
}

type RemediationPlayerDiff struct {
	PlayerID        string           `json:"player_id"`
	Outcome         string           `json:"outcome"`
	Reasons         []string         `json:"reasons,omitempty"`
	InventoryBefore map[string]int64 `json:"inventory_before,omitempty"`
	InventoryAfter  map[string]int64 `json:"inventory_after,omitempty"`
	DebtBefore      map[string]int64 `json:"debt_before,omitempty"`
	DebtAfter       map[string]int64 `json:"debt_after,omitempty"`
	MailsToRevoke   []string         `json:"mails_to_revoke,omitempty"`
	SaveBeforeRev   *int64           `json:"save_before_revision,omitempty"`
	SaveTargetRev   *int64           `json:"save_target_revision,omitempty"`
}

type RemediationDryRun struct {
	Summary        RemediationDryRunSummary `json:"summary"`
	PlayerPreviews []RemediationPlayerDiff  `json:"player_previews"`
}

type RemediationBatchRequest struct {
	CohortID      string                    `json:"cohort_id,omitempty"`
	CSVChecksum   string                    `json:"csv_checksum,omitempty"`
	Players       []string                  `json:"players,omitempty"`
	Tiers         []int                     `json:"tiers,omitempty"`
	Actions       []RemediationAction       `json:"actions"`
	CanarySize    int                       `json:"canary_size,omitempty"`
	DryRunSummary *RemediationDryRunSummary `json:"dry_run_summary,omitempty"`
}

type RemediationUndoRequest struct {
	SourceJobID string `json:"source_job_id"`
}

type CohortAnalyzeRequest struct {
	CSVText     string `json:"csv_text,omitempty"`
	ItemID      string `json:"item_id,omitempty"`
	WindowStart int64  `json:"window_start,omitempty"`
	WindowEnd   int64  `json:"window_end,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

type CohortMember struct {
	PlayerID         string   `json:"player_id"`
	Tier             int      `json:"tier"`
	TierLabel        string   `json:"tier_label"`
	GrantedAmount    int64    `json:"granted_amount"`
	ConsumedAmount   int64    `json:"consumed_amount"`
	CurrentBalance   int64    `json:"current_balance"`
	UnclaimedMails   int      `json:"unclaimed_mails"`
	HasSpillover     bool     `json:"has_spillover"`
	Evidence         []string `json:"evidence,omitempty"`
	RecommendedRoute string   `json:"recommended_route"`
}

type CohortReport struct {
	CohortID           string         `json:"cohort_id"`
	GameID             string         `json:"game_id"`
	Source             string         `json:"source"`
	CSVChecksum        string         `json:"csv_checksum,omitempty"`
	ItemID             string         `json:"item_id,omitempty"`
	WindowStart        int64          `json:"window_start"`
	WindowEnd          int64          `json:"window_end"`
	TotalPlayers       int            `json:"total_players"`
	Tier1Count         int            `json:"tier1_count"`
	Tier2Count         int            `json:"tier2_count"`
	Tier3Count         int            `json:"tier3_count"`
	SampleMembers      []CohortMember `json:"sample_members"`
	RecommendedActions []string       `json:"recommended_actions"`
	CreatedAt          int64          `json:"created_at"`
}

type remediationJobMessage struct {
	JobID       string              `json:"job_id"`
	GameID      string              `json:"game_id"`
	RequestID   string              `json:"request_id"`
	CohortID    string              `json:"cohort_id,omitempty"`
	ParentJobID string              `json:"parent_job_id,omitempty"`
	Mode        string              `json:"mode"`
	Phase       string              `json:"phase"`
	Players     []string            `json:"players"`
	Actions     []RemediationAction `json:"actions"`
	CanarySize  int                 `json:"canary_size"`
}

type appliedActionRecord struct {
	Type                 string   `json:"type"`
	Item                 string   `json:"item,omitempty"`
	RequestedAmount      int64    `json:"requested_amount,omitempty"`
	DeductedAmount       int64    `json:"deducted_amount,omitempty"`
	DebtAdded            int64    `json:"debt_added,omitempty"`
	RevokedMailIDs       []string `json:"revoked_mail_ids,omitempty"`
	Slot                 string   `json:"slot,omitempty"`
	BeforeRevision       int64    `json:"before_revision,omitempty"`
	AfterRevision        int64    `json:"after_revision,omitempty"`
	RestoredFromRevision int64    `json:"restored_from_revision,omitempty"`
	GrantedMailID        string   `json:"granted_mail_id,omitempty"`
	GrantAmount          int64    `json:"grant_amount,omitempty"`
}

func parseCohortCSV(csvText string) ([]string, string) {
	normalized := strings.ReplaceAll(strings.TrimSpace(csvText), "\r\n", "\n")
	if normalized == "" {
		return nil, ""
	}
	sum := sha256.Sum256([]byte(normalized))
	checksum := hex.EncodeToString(sum[:16])

	seen := make(map[string]struct{})
	players := make([]string, 0)
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		field := line
		if idx := strings.IndexAny(field, ",;\t"); idx >= 0 {
			field = field[:idx]
		}
		field = strings.TrimSpace(strings.Trim(field, `"'`))
		if field == "" {
			continue
		}
		lower := strings.ToLower(field)
		if lower == "player_id" || lower == "playerid" || lower == "uid" || lower == "id" {
			continue
		}
		if len(field) > 64 {
			continue
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		players = append(players, field)
		if len(players) >= 50000 {
			break
		}
	}
	return players, checksum
}

func classifyCohortMember(hasSpillover, hasConsumed bool) (int, string, string) {
	if hasSpillover {
		return 3, "high_spillover", "player_freeze_and_manual_review"
	}
	if hasConsumed {
		return 2, "consumed", "clamp_zero_or_allow_debt_and_save_rollback"
	}
	return 1, "unconsumed", "mail_revoke_and_inventory_clawback"
}

func computeRemediationRisk(totalPlayers int, actions []RemediationAction) (string, int) {
	hasSaveRollback := false
	for _, a := range actions {
		if a.Type == "save_rollback" {
			hasSaveRollback = true
			break
		}
	}
	if totalPlayers > 500 || hasSaveRollback {
		return "high", min(5, max(1, totalPlayers))
	}
	if totalPlayers > 20 {
		return "medium", min(5, totalPlayers)
	}
	return "normal", 0
}

func validateRemediationActions(ctx context.Context, db *sql.DB, gameID string, actions []RemediationAction) error {
	if len(actions) < 1 || len(actions) > 10 {
		return bad(400, "invalid_remediation_actions")
	}
	checkedItems := map[string]bool{}
	checkItem := func(item string) error {
		item = strings.TrimSpace(item)
		if item == "" || len(item) > 64 {
			return bad(400, "invalid_remediation_item")
		}
		if checkedItems[item] || db == nil {
			return nil
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM items WHERE game_id=? AND id=?", gameID, item).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return bad(400, "unknown_item")
		}
		checkedItems[item] = true
		return nil
	}

	for _, act := range actions {
		switch act.Type {
		case "inventory_clawback":
			if err := checkItem(act.Item); err != nil {
				return err
			}
			if act.Amount < 1 || act.Amount > 1000000 {
				return bad(400, "invalid_remediation_amount")
			}
			switch act.ConflictPolicy {
			case "", "strict", "clamp_zero", "allow_debt":
			default:
				return bad(400, "invalid_conflict_policy")
			}
		case "mail_revoke":
			if err := checkItem(act.Item); err != nil {
				return err
			}
			if len(act.GrantKeyPrefix) > 64 {
				return bad(400, "invalid_remediation_action")
			}
		case "save_rollback":
			if len(strings.TrimSpace(act.Slot)) > 64 {
				return bad(400, "invalid_slot")
			}
			if act.TargetRevision <= 0 && act.RollbackSteps <= 0 {
				return bad(400, "invalid_save_rollback")
			}
		case "reward_grant":
			if err := checkItem(act.Item); err != nil {
				return err
			}
			if act.Amount < 1 || act.Amount > 1000000 {
				return bad(400, "invalid_remediation_amount")
			}
		default:
			return bad(400, "invalid_remediation_action_type")
		}
	}
	return nil
}

func (s *Service) filterExistingProfiles(ctx context.Context, gameID string, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	existing := make(map[string]bool, len(candidates))
	const chunk = 500
	for i := 0; i < len(candidates); i += chunk {
		end := min(len(candidates), i+chunk)
		part := candidates[i:end]
		placeholders := make([]string, len(part))
		args := make([]any, 0, 1+len(part))
		args = append(args, gameID)
		for idx, pid := range part {
			placeholders[idx] = "?"
			args = append(args, pid)
		}
		rows, err := s.DB.QueryContext(ctx,
			"SELECT player_id FROM profiles WHERE game_id=? AND player_id IN ("+strings.Join(placeholders, ",")+")",
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				rows.Close()
				return nil, err
			}
			existing[pid] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	out := make([]string, 0, len(existing))
	for _, pid := range candidates {
		if existing[pid] {
			out = append(out, pid)
		}
	}
	return out, nil
}

func (s *Service) analyzeAnomalyCohort(ctx context.Context, gm GM, req CohortAnalyzeRequest) (CohortReport, error) {
	now := time.Now().Unix()
	winEnd := req.WindowEnd
	if winEnd <= 0 {
		winEnd = now
	}
	winStart := req.WindowStart
	if winStart < 0 {
		winStart = 0
	}
	if winEnd < winStart {
		return CohortReport{}, bad(400, "invalid_time_window")
	}
	limit := req.Limit
	if limit <= 0 || limit > 5000 {
		limit = 500
	}

	itemID := strings.TrimSpace(req.ItemID)
	csvPlayers, csvChecksum := parseCohortCSV(req.CSVText)
	if len(csvPlayers) == 0 && itemID == "" {
		return CohortReport{}, bad(400, "cohort_input_required")
	}

	source := "ledger_scan"
	var candidates []string
	if len(csvPlayers) > 0 {
		source = "csv_import"
		validPlayers, err := s.filterExistingProfiles(ctx, gm.Game, csvPlayers)
		if err != nil {
			return CohortReport{}, err
		}
		candidates = validPlayers
	} else {
		seen := make(map[string]struct{})
		addCandidate := func(pid string) {
			if _, ok := seen[pid]; !ok && len(candidates) < limit {
				seen[pid] = struct{}{}
				candidates = append(candidates, pid)
			}
		}
		gRows, err := s.DB.QueryContext(ctx,
			"SELECT DISTINCT player_id FROM grants WHERE game_id=? AND item=? AND created_at>=? AND created_at<=? ORDER BY player_id LIMIT ?",
			gm.Game, itemID, winStart, winEnd, limit,
		)
		if err != nil {
			return CohortReport{}, err
		}
		for gRows.Next() {
			var pid string
			if err := gRows.Scan(&pid); err != nil {
				gRows.Close()
				return CohortReport{}, err
			}
			addCandidate(pid)
		}
		if err := gRows.Err(); err != nil {
			gRows.Close()
			return CohortReport{}, err
		}
		gRows.Close()

		lRows, err := s.DB.QueryContext(ctx,
			"SELECT DISTINCT player_id FROM inventory_ledger WHERE game_id=? AND item=? AND created_at>=? AND created_at<=? ORDER BY player_id LIMIT ?",
			gm.Game, itemID, winStart, winEnd, limit,
		)
		if err != nil {
			return CohortReport{}, err
		}
		for lRows.Next() {
			var pid string
			if err := lRows.Scan(&pid); err != nil {
				lRows.Close()
				return CohortReport{}, err
			}
			addCandidate(pid)
		}
		if err := lRows.Err(); err != nil {
			lRows.Close()
			return CohortReport{}, err
		}
		lRows.Close()
	}

	members := make([]CohortMember, 0, len(candidates))
	var t1, t2, t3 int
	for _, pid := range candidates {
		var granted, consumed, curBal int64
		var unclaimedMails, scoreCount int

		if itemID != "" {
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(amount),0) FROM grants WHERE game_id=? AND player_id=? AND item=? AND created_at>=? AND created_at<=?",
				gm.Game, pid, itemID, winStart, winEnd,
			).Scan(&granted)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(-delta),0) FROM inventory_ledger WHERE game_id=? AND player_id=? AND item=? AND delta<0 AND created_at>=? AND created_at<=?",
				gm.Game, pid, itemID, winStart, winEnd,
			).Scan(&consumed)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(amount,0) FROM inventory WHERE game_id=? AND player_id=? AND item=?",
				gm.Game, pid, itemID,
			).Scan(&curBal)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM mail m JOIN grants g ON g.id=m.grant_id LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? AND g.item=? AND m.claimed=FALSE AND COALESCE(st.deleted_at,0)=0",
				gm.Game, pid, itemID,
			).Scan(&unclaimedMails)
		} else {
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(amount),0) FROM grants WHERE game_id=? AND player_id=? AND created_at>=? AND created_at<=?",
				gm.Game, pid, winStart, winEnd,
			).Scan(&granted)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(-delta),0) FROM inventory_ledger WHERE game_id=? AND player_id=? AND delta<0 AND created_at>=? AND created_at<=?",
				gm.Game, pid, winStart, winEnd,
			).Scan(&consumed)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(amount),0) FROM inventory WHERE game_id=? AND player_id=?",
				gm.Game, pid,
			).Scan(&curBal)
			_ = s.DB.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM mail m LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? AND m.claimed=FALSE AND COALESCE(st.deleted_at,0)=0",
				gm.Game, pid,
			).Scan(&unclaimedMails)
		}

		_ = s.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM scores WHERE game_id=? AND player_id=? AND reached_at>=?",
			gm.Game, pid, winStart,
		).Scan(&scoreCount)

		hasSpillover := scoreCount > 0
		hasConsumed := consumed > 0
		tier, label, route := classifyCohortMember(hasSpillover, hasConsumed)
		switch tier {
		case 1:
			t1++
		case 2:
			t2++
		case 3:
			t3++
		}

		var ev []string
		if unclaimedMails > 0 {
			ev = append(ev, fmt.Sprintf("unclaimed_mails=%d", unclaimedMails))
		}
		if curBal > 0 {
			ev = append(ev, fmt.Sprintf("balance=%d", curBal))
		}
		if consumed > 0 {
			ev = append(ev, fmt.Sprintf("consumed=%d", consumed))
		}
		if hasSpillover {
			ev = append(ev, fmt.Sprintf("leaderboard_scores=%d", scoreCount))
		}

		members = append(members, CohortMember{
			PlayerID:         pid,
			Tier:             tier,
			TierLabel:        label,
			GrantedAmount:    granted,
			ConsumedAmount:   consumed,
			CurrentBalance:   curBal,
			UnclaimedMails:   unclaimedMails,
			HasSpillover:     hasSpillover,
			Evidence:         ev,
			RecommendedRoute: route,
		})
	}

	recs := []string{}
	if t1 > 0 {
		recs = append(recs, fmt.Sprintf("Tier 1（%d 人未消费）：建议执行 mail_revoke + inventory_clawback(strict/clamp_zero)", t1))
	}
	if t2 > 0 {
		recs = append(recs, fmt.Sprintf("Tier 2（%d 人已消费）：建议执行 inventory_clawback(allow_debt) + 可选 save_rollback", t2))
	}
	if t3 > 0 {
		recs = append(recs, fmt.Sprintf("Tier 3（%d 人已外溢至榜单）：建议标红并人工复核 / propose_player_freeze", t3))
	}

	cohortID := "coh-" + random()[:16]
	summaryObj := map[string]any{
		"csv_checksum":        csvChecksum,
		"recommended_actions": recs,
	}
	summaryRaw, _ := json.Marshal(summaryObj)
	membersRaw, _ := json.Marshal(members)
	if len(members) == 0 {
		membersRaw = []byte("[]")
	}

	if _, err := s.DB.ExecContext(ctx,
		"INSERT INTO remediation_cohorts(id,game_id,created_by,source,item_id,window_start,window_end,total_players,tier1_count,tier2_count,tier3_count,summary,members,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		cohortID, gm.Game, gm.ID, source, itemID, winStart, winEnd, len(members), t1, t2, t3, summaryRaw, membersRaw, now,
	); err != nil {
		return CohortReport{}, err
	}

	sample := members
	if len(sample) > 25 {
		sample = sample[:25]
	}
	return CohortReport{
		CohortID:           cohortID,
		GameID:             gm.Game,
		Source:             source,
		CSVChecksum:        csvChecksum,
		ItemID:             itemID,
		WindowStart:        winStart,
		WindowEnd:          winEnd,
		TotalPlayers:       len(members),
		Tier1Count:         t1,
		Tier2Count:         t2,
		Tier3Count:         t3,
		SampleMembers:      sample,
		RecommendedActions: recs,
		CreatedAt:          now,
	}, nil
}

func (s *Service) resolveRemediationPlayers(ctx context.Context, gameID, cohortID string, explicitPlayers []string, tiers []int) ([]string, string, error) {
	if len(explicitPlayers) > 0 {
		seen := make(map[string]struct{}, len(explicitPlayers))
		out := make([]string, 0, len(explicitPlayers))
		for _, p := range explicitPlayers {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
		return out, "", nil
	}
	if strings.TrimSpace(cohortID) == "" {
		return nil, "", bad(400, "cohort_or_players_required")
	}
	var membersRaw, summaryRaw []byte
	err := s.DB.QueryRowContext(ctx,
		"SELECT members,summary FROM remediation_cohorts WHERE game_id=? AND id=?",
		gameID, strings.TrimSpace(cohortID),
	).Scan(&membersRaw, &summaryRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", bad(404, "cohort_not_found")
	}
	if err != nil {
		return nil, "", err
	}
	var members []CohortMember
	if err := json.Unmarshal(membersRaw, &members); err != nil {
		return nil, "", err
	}
	var summaryMap map[string]any
	_ = json.Unmarshal(summaryRaw, &summaryMap)
	csvChecksum, _ := summaryMap["csv_checksum"].(string)

	tierFilter := map[int]bool{}
	for _, t := range tiers {
		tierFilter[t] = true
	}
	out := make([]string, 0, len(members))
	for _, m := range members {
		if len(tierFilter) > 0 && !tierFilter[m.Tier] {
			continue
		}
		out = append(out, m.PlayerID)
	}
	return out, csvChecksum, nil
}

func (s *Service) findRevocableMails(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, gameID, playerID string, act RemediationAction, forUpdate bool) ([]string, error) {
	query := "SELECT m.id FROM mail m JOIN grants g ON g.id=m.grant_id LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? AND g.item=? AND m.claimed=FALSE AND COALESCE(st.deleted_at,0)=0"
	args := []any{gameID, playerID, act.Item}
	if prefix := strings.TrimSpace(act.GrantKeyPrefix); prefix != "" {
		query += " AND g.business_key LIKE ?"
		args = append(args, prefix+"%")
	}
	if act.WindowStart > 0 {
		query += " AND g.created_at>=?"
		args = append(args, act.WindowStart)
	}
	if act.WindowEnd > 0 {
		query += " AND g.created_at<=?"
		args = append(args, act.WindowEnd)
	}
	query += " ORDER BY m.id"
	if forUpdate {
		query += " FOR UPDATE"
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) dryRunRemediation(ctx context.Context, gameID string, req RemediationBatchRequest) (RemediationDryRun, error) {
	if err := validateRemediationActions(ctx, s.DB, gameID, req.Actions); err != nil {
		return RemediationDryRun{}, err
	}
	players, _, err := s.resolveRemediationPlayers(ctx, gameID, req.CohortID, req.Players, req.Tiers)
	if err != nil {
		return RemediationDryRun{}, err
	}
	if len(players) == 0 {
		return RemediationDryRun{}, bad(400, "no_target_players")
	}
	validPlayers, err := s.filterExistingProfiles(ctx, gameID, players)
	if err != nil {
		return RemediationDryRun{}, err
	}
	if len(validPlayers) != len(players) {
		return RemediationDryRun{}, bad(400, "unknown_player")
	}

	summary := RemediationDryRunSummary{
		TotalPlayers: len(players),
	}
	previews := make([]RemediationPlayerDiff, 0, min(20, len(players)))

	for _, pid := range players {
		diff := RemediationPlayerDiff{
			PlayerID:        pid,
			Outcome:         "direct",
			InventoryBefore: map[string]int64{},
			InventoryAfter:  map[string]int64{},
			DebtBefore:      map[string]int64{},
			DebtAfter:       map[string]int64{},
		}
		simBal := map[string]int64{}
		simDebt := map[string]int64{}

		loadItemState := func(item string) error {
			if _, ok := diff.InventoryBefore[item]; ok {
				return nil
			}
			var bal, debt int64
			if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=?),0)", gameID, pid, item).Scan(&bal); err != nil {
				return err
			}
			if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=?),0)", gameID, pid, item).Scan(&debt); err != nil {
				return err
			}
			diff.InventoryBefore[item] = bal
			diff.InventoryAfter[item] = bal
			diff.DebtBefore[item] = debt
			diff.DebtAfter[item] = debt
			simBal[item] = bal
			simDebt[item] = debt
			return nil
		}

		for _, act := range req.Actions {
			switch act.Type {
			case "inventory_clawback":
				if err := loadItemState(act.Item); err != nil {
					return RemediationDryRun{}, err
				}
				bal := simBal[act.Item]
				policy := act.ConflictPolicy
				if policy == "" {
					policy = "clamp_zero"
				}
				if bal >= act.Amount {
					simBal[act.Item] = bal - act.Amount
					diff.InventoryAfter[act.Item] = simBal[act.Item]
					summary.TotalClawback += act.Amount
				} else {
					switch policy {
					case "strict":
						diff.Outcome = "manual_review"
						diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_insufficient_balance(%d<%d)", act.Item, bal, act.Amount))
					case "clamp_zero":
						summary.TotalClawback += bal
						simBal[act.Item] = 0
						diff.InventoryAfter[act.Item] = 0
						if diff.Outcome == "direct" {
							diff.Outcome = "clamped_or_debt"
						}
						diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_clamped_to_zero(deduct=%d)", act.Item, bal))
					case "allow_debt":
						deficit := act.Amount - bal
						summary.TotalClawback += bal
						summary.TotalNewDebt += deficit
						simBal[act.Item] = 0
						simDebt[act.Item] += deficit
						diff.InventoryAfter[act.Item] = 0
						diff.DebtAfter[act.Item] = simDebt[act.Item]
						if diff.Outcome == "direct" {
							diff.Outcome = "clamped_or_debt"
						}
						diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_debt_added(%d)", act.Item, deficit))
					}
				}
			case "mail_revoke":
				mailIDs, err := s.findRevocableMails(ctx, s.DB, gameID, pid, act, false)
				if err != nil {
					return RemediationDryRun{}, err
				}
				diff.MailsToRevoke = append(diff.MailsToRevoke, mailIDs...)
				summary.MailsToRevoke += len(mailIDs)
			case "save_rollback":
				slot := strings.TrimSpace(act.Slot)
				if slot == "" {
					slot = "main"
				}
				var curRev int64
				var deleted bool
				err := s.DB.QueryRowContext(ctx, "SELECT revision,deleted FROM saves WHERE game_id=? AND player_id=? AND slot=?", gameID, pid, slot).Scan(&curRev, &deleted)
				if errors.Is(err, sql.ErrNoRows) {
					diff.Outcome = "manual_review"
					diff.Reasons = append(diff.Reasons, "save_not_found:"+slot)
				} else if err != nil {
					return RemediationDryRun{}, err
				} else {
					target := act.TargetRevision
					if target <= 0 {
						target = curRev - act.RollbackSteps
					}
					var histDeleted bool
					hErr := s.DB.QueryRowContext(ctx, "SELECT deleted FROM save_history WHERE game_id=? AND player_id=? AND slot=? AND revision=?", gameID, pid, slot, target).Scan(&histDeleted)
					if hErr != nil || histDeleted {
						diff.Outcome = "manual_review"
						diff.Reasons = append(diff.Reasons, fmt.Sprintf("save_history_missing:%s@%d", slot, target))
					} else {
						curCopy := curRev
						tgtCopy := target
						diff.SaveBeforeRev = &curCopy
						diff.SaveTargetRev = &tgtCopy
						summary.SavesToRollback++
					}
				}
			case "reward_grant":
				summary.GrantsToIssue++
			}
		}

		switch diff.Outcome {
		case "direct":
			summary.DirectSucceedCount++
		case "clamped_or_debt":
			summary.ClampedOrDebtCount++
		case "manual_review":
			summary.ManualReviewCount++
		}
		if len(previews) < 20 {
			previews = append(previews, diff)
		}
	}

	summary.RiskLevel, summary.RecommendedCanary = computeRemediationRisk(summary.TotalPlayers, req.Actions)
	summary.SummaryText = fmt.Sprintf(
		"共 %d 人：%d 人可直接执行，%d 人需扣至 0/记欠债，%d 人需人工介入（回收 %d，新增欠债 %d，作废邮件 %d，回滚存档 %d，补发 %d）",
		summary.TotalPlayers, summary.DirectSucceedCount, summary.ClampedOrDebtCount, summary.ManualReviewCount,
		summary.TotalClawback, summary.TotalNewDebt, summary.MailsToRevoke, summary.SavesToRollback, summary.GrantsToIssue,
	)
	return RemediationDryRun{Summary: summary, PlayerPreviews: previews}, nil
}

func (s *Service) handleRemediationBatchMessage(ctx context.Context, msg mq.Message) error {
	var p remediationJobMessage
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		return err
	}
	if s.DB == nil {
		return nil
	}

	now := time.Now().Unix()
	_, _ = s.DB.ExecContext(ctx, "UPDATE remediation_jobs SET state='running',updated_at=? WHERE id=?", now, p.JobID)

	if p.Mode == "undo" {
		return s.executeUndoJob(ctx, p)
	}

	targetPlayers := p.Players
	if p.Phase == "canary" && p.CanarySize > 0 && p.CanarySize < len(p.Players) {
		targetPlayers = p.Players[:p.CanarySize]
	}

	var lastErr string
	for _, pid := range targetPlayers {
		if err := s.executeRemediationPlayer(ctx, p, pid); err != nil {
			lastErr = err.Error()
			if p.Phase == "canary" {
				break
			}
		}
	}

	succeeded, skipped, failed := s.countRemediationItemStatuses(ctx, p.JobID)
	finalState := "completed"
	canaryPassed := p.CanarySize > 0 && failed == 0
	if p.Phase == "canary" {
		if failed > 0 {
			finalState = "failed"
			canaryPassed = false
		} else {
			finalState = "canary_paused"
			canaryPassed = true
		}
	} else {
		if failed > 0 && succeeded == 0 && skipped == 0 {
			finalState = "failed"
		} else if failed > 0 {
			finalState = "partial_failed"
		}
	}
	_, _ = s.DB.ExecContext(ctx,
		"UPDATE remediation_jobs SET state=?,canary_passed=?,succeeded_players=?,skipped_players=?,failed_players=?,last_error=?,updated_at=? WHERE id=?",
		finalState, canaryPassed, succeeded, skipped, failed, lastErr, time.Now().Unix(), p.JobID,
	)
	return nil
}

func (s *Service) countRemediationItemStatuses(ctx context.Context, jobID string) (succeeded, skipped, failed int) {
	rows, err := s.DB.QueryContext(ctx, "SELECT status,COUNT(*) FROM remediation_item_logs WHERE job_id=? GROUP BY status", jobID)
	if err != nil {
		return 0, 0, 0
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var cnt int
		if rows.Scan(&st, &cnt) == nil {
			switch st {
			case "succeeded":
				succeeded = cnt
			case "skipped":
				skipped = cnt
			case "failed":
				failed = cnt
			}
		}
	}
	return succeeded, skipped, failed
}

func (s *Service) executeRemediationPlayer(ctx context.Context, msg remediationJobMessage, pid string) error {
	now := time.Now().Unix()
	idemKey := pid
	beforeSnap := map[string]any{"inventory": map[string]int64{}, "debts": map[string]int64{}}
	afterSnap := map[string]any{"inventory": map[string]int64{}, "debts": map[string]int64{}, "applied_actions": []appliedActionRecord{}}

	var alreadyLogged bool
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var existingStatus string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM remediation_item_logs WHERE job_id=? AND idempotency_key=? FOR UPDATE", msg.JobID, idemKey).Scan(&existingStatus); err == nil {
			alreadyLogged = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		beforeInv := beforeSnap["inventory"].(map[string]int64)
		beforeDebt := beforeSnap["debts"].(map[string]int64)
		afterInv := afterSnap["inventory"].(map[string]int64)
		afterDebt := afterSnap["debts"].(map[string]int64)
		var applied []appliedActionRecord

		for idx, act := range msg.Actions {
			switch act.Type {
			case "inventory_clawback":
				if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO inventory(game_id,player_id,item,amount) VALUES(?,?,?,0)", msg.GameID, pid, act.Item); err != nil {
					return err
				}
				var bal, debt int64
				if err := tx.QueryRowContext(ctx, "SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", msg.GameID, pid, act.Item).Scan(&bal); err != nil {
					return err
				}
				if err := tx.QueryRowContext(ctx, "SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", msg.GameID, pid, act.Item).Scan(&debt); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if _, ok := beforeInv[act.Item]; !ok {
					beforeInv[act.Item] = bal
					beforeDebt[act.Item] = debt
				}
				policy := act.ConflictPolicy
				if policy == "" {
					policy = "clamp_zero"
				}
				var deduct, debtAdded int64
				if bal >= act.Amount {
					deduct = act.Amount
				} else {
					switch policy {
					case "strict":
						return bad(409, "insufficient_balance_strict")
					case "clamp_zero":
						deduct = bal
					case "allow_debt":
						deduct = bal
						debtAdded = act.Amount - bal
					}
				}
				newBal := bal - deduct
				newDebt := debt + debtAdded
				if deduct > 0 {
					if _, err := tx.ExecContext(ctx, "UPDATE inventory SET amount=? WHERE game_id=? AND player_id=? AND item=?", newBal, msg.GameID, pid, act.Item); err != nil {
						return err
					}
					bKey := fmt.Sprintf("rem:%s:%d", msg.JobID, idx)
					if _, err := tx.ExecContext(ctx,
						"INSERT INTO inventory_ledger(game_id,player_id,item,delta,balance,business_key,reason,created_at) VALUES(?,?,?,?,?,?,?,?)",
						msg.GameID, pid, act.Item, -deduct, newBal, bKey, "remediation_clawback", now,
					); err != nil {
						return err
					}
				}
				if debtAdded > 0 {
					if _, err := tx.ExecContext(ctx,
						"INSERT INTO player_debts(game_id,player_id,item,amount,updated_at) VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE amount=amount+VALUES(amount),updated_at=VALUES(updated_at)",
						msg.GameID, pid, act.Item, debtAdded, now,
					); err != nil {
						return err
					}
				}
				afterInv[act.Item] = newBal
				afterDebt[act.Item] = newDebt
				applied = append(applied, appliedActionRecord{
					Type:            "inventory_clawback",
					Item:            act.Item,
					RequestedAmount: act.Amount,
					DeductedAmount:  deduct,
					DebtAdded:       debtAdded,
				})

			case "mail_revoke":
				mailIDs, err := s.findRevocableMails(ctx, tx, msg.GameID, pid, act, true)
				if err != nil {
					return err
				}
				for _, mid := range mailIDs {
					if _, err := tx.ExecContext(ctx,
						"INSERT INTO mail_states(mail_id,read_at,deleted_at) VALUES(?,0,?) ON DUPLICATE KEY UPDATE deleted_at=IF(deleted_at=0,VALUES(deleted_at),deleted_at)",
						mid, now,
					); err != nil {
						return err
					}
				}
				applied = append(applied, appliedActionRecord{
					Type:           "mail_revoke",
					Item:           act.Item,
					RevokedMailIDs: mailIDs,
				})

			case "save_rollback":
				slot := strings.TrimSpace(act.Slot)
				if slot == "" {
					slot = "main"
				}
				var curRev int64
				if err := tx.QueryRowContext(ctx, "SELECT revision FROM saves WHERE game_id=? AND player_id=? AND slot=? FOR UPDATE", msg.GameID, pid, slot).Scan(&curRev); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return bad(404, "save_not_found")
					}
					return err
				}
				targetRev := act.TargetRevision
				if targetRev <= 0 {
					targetRev = curRev - act.RollbackSteps
				}
				var histBody []byte
				var histSchema int
				var histChecksum string
				var histDeleted bool
				if err := tx.QueryRowContext(ctx,
					"SELECT body,schema_version,checksum,deleted FROM save_history WHERE game_id=? AND player_id=? AND slot=? AND revision=?",
					msg.GameID, pid, slot, targetRev,
				).Scan(&histBody, &histSchema, &histChecksum, &histDeleted); err != nil || histDeleted {
					return bad(404, "save_history_not_found")
				}
				nextRev := curRev + 1
				if _, err := tx.ExecContext(ctx,
					"UPDATE saves SET revision=?,schema_version=?,body=?,checksum=?,deleted=FALSE WHERE game_id=? AND player_id=? AND slot=?",
					nextRev, histSchema, histBody, histChecksum, msg.GameID, pid, slot,
				); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx,
					"INSERT INTO save_history(game_id,player_id,slot,revision,schema_version,body,checksum,deleted) VALUES(?,?,?,?,?,?,?,FALSE)",
					msg.GameID, pid, slot, nextRev, histSchema, histBody, histChecksum,
				); err != nil {
					return err
				}
				beforeSnap["save_"+slot] = curRev
				afterSnap["save_"+slot] = nextRev
				applied = append(applied, appliedActionRecord{
					Type:                 "save_rollback",
					Slot:                 slot,
					BeforeRevision:       curRev,
					AfterRevision:        nextRev,
					RestoredFromRevision: targetRev,
				})

			case "reward_grant":
				bKey := fmt.Sprintf("rem:%s:%d", msg.JobID, idx)
				if err := grant(ctx, tx, msg.GameID, pid, bKey, act.Item, act.Amount); err != nil {
					return err
				}
				grantID := hash(msg.GameID + "/" + pid + "/" + bKey)[:48]
				applied = append(applied, appliedActionRecord{
					Type:          "reward_grant",
					Item:          act.Item,
					GrantedMailID: grantID,
					GrantAmount:   act.Amount,
				})
			}
		}

		afterSnap["applied_actions"] = applied
		bRaw, _ := json.Marshal(beforeSnap)
		aRaw, _ := json.Marshal(afterSnap)
		_, err := tx.ExecContext(ctx,
			"INSERT INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,?,'succeeded',?,?,?,?)",
			msg.JobID, msg.GameID, pid, idemKey, msg.Phase, bRaw, aRaw, "", now,
		)
		return err
	})

	if alreadyLogged {
		return nil
	}
	if err != nil {
		status := "failed"
		var p Problem
		if errors.As(err, &p) && p.Code == "insufficient_balance_strict" {
			status = "skipped"
		}
		detail := err.Error()
		if len(detail) > 500 {
			detail = detail[:500]
		}
		_, _ = s.DB.ExecContext(ctx,
			"INSERT IGNORE INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,?,?,JSON_OBJECT(),JSON_OBJECT(),?,?)",
			msg.JobID, msg.GameID, pid, idemKey, msg.Phase, status, detail, time.Now().Unix(),
		)
		if status == "skipped" {
			return nil
		}
		return err
	}
	return nil
}

func (s *Service) executeUndoJob(ctx context.Context, msg remediationJobMessage) error {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT player_id,after_snapshot FROM remediation_item_logs WHERE job_id=? AND status='succeeded' ORDER BY id ASC",
		msg.ParentJobID,
	)
	if err != nil {
		_, _ = s.DB.ExecContext(ctx, "UPDATE remediation_jobs SET state='failed',last_error=?,updated_at=? WHERE id=?", err.Error(), time.Now().Unix(), msg.JobID)
		return err
	}
	type itemEntry struct {
		pid      string
		afterRaw []byte
	}
	var entries []itemEntry
	for rows.Next() {
		var e itemEntry
		if err := rows.Scan(&e.pid, &e.afterRaw); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, e)
	}
	rows.Close()

	_, _ = s.DB.ExecContext(ctx, "UPDATE remediation_jobs SET total_players=?,updated_at=? WHERE id=?", len(entries), time.Now().Unix(), msg.JobID)

	var lastErr string
	for _, entry := range entries {
		if err := s.executeUndoPlayer(ctx, msg, entry.pid, entry.afterRaw); err != nil {
			lastErr = err.Error()
		}
	}
	succeeded, skipped, failed := s.countRemediationItemStatuses(ctx, msg.JobID)
	finalState := "completed"
	if failed > 0 && succeeded == 0 {
		finalState = "failed"
	} else if failed > 0 {
		finalState = "partial_failed"
	}
	_, _ = s.DB.ExecContext(ctx,
		"UPDATE remediation_jobs SET state=?,succeeded_players=?,skipped_players=?,failed_players=?,last_error=?,updated_at=? WHERE id=?",
		finalState, succeeded, skipped, failed, lastErr, time.Now().Unix(), msg.JobID,
	)
	return nil
}

func (s *Service) executeUndoPlayer(ctx context.Context, msg remediationJobMessage, pid string, parentAfterRaw []byte) error {
	var parentAfter struct {
		AppliedActions []appliedActionRecord `json:"applied_actions"`
	}
	if err := json.Unmarshal(parentAfterRaw, &parentAfter); err != nil {
		return err
	}
	now := time.Now().Unix()
	idemKey := "undo:" + pid
	var alreadyLogged bool

	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var existing string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM remediation_item_logs WHERE job_id=? AND idempotency_key=? FOR UPDATE", msg.JobID, idemKey).Scan(&existing); err == nil {
			alreadyLogged = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		undoSummary := map[string]any{"reversed_actions": len(parentAfter.AppliedActions)}
		for i := len(parentAfter.AppliedActions) - 1; i >= 0; i-- {
			act := parentAfter.AppliedActions[i]
			switch act.Type {
			case "inventory_clawback":
				if act.DeductedAmount > 0 {
					if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO inventory(game_id,player_id,item,amount) VALUES(?,?,?,0)", msg.GameID, pid, act.Item); err != nil {
						return err
					}
					var bal int64
					if err := tx.QueryRowContext(ctx, "SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", msg.GameID, pid, act.Item).Scan(&bal); err != nil {
						return err
					}
					newBal := bal + act.DeductedAmount
					if _, err := tx.ExecContext(ctx, "UPDATE inventory SET amount=? WHERE game_id=? AND player_id=? AND item=?", newBal, msg.GameID, pid, act.Item); err != nil {
						return err
					}
					bKey := fmt.Sprintf("undo:%s:%d", msg.JobID, i)
					if _, err := tx.ExecContext(ctx,
						"INSERT INTO inventory_ledger(game_id,player_id,item,delta,balance,business_key,reason,created_at) VALUES(?,?,?,?,?,?,?,?)",
						msg.GameID, pid, act.Item, act.DeductedAmount, newBal, bKey, "remediation_undo", now,
					); err != nil {
						return err
					}
				}
				if act.DebtAdded > 0 {
					var debt int64
					if err := tx.QueryRowContext(ctx, "SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", msg.GameID, pid, act.Item).Scan(&debt); err == nil {
						remaining := max(int64(0), debt-act.DebtAdded)
						if remaining == 0 {
							_, _ = tx.ExecContext(ctx, "DELETE FROM player_debts WHERE game_id=? AND player_id=? AND item=?", msg.GameID, pid, act.Item)
						} else {
							_, _ = tx.ExecContext(ctx, "UPDATE player_debts SET amount=?,updated_at=? WHERE game_id=? AND player_id=? AND item=?", remaining, now, msg.GameID, pid, act.Item)
						}
					}
				}
			case "mail_revoke":
				for _, mid := range act.RevokedMailIDs {
					if _, err := tx.ExecContext(ctx, "UPDATE mail_states SET deleted_at=0 WHERE mail_id=?", mid); err != nil {
						return err
					}
				}
			case "save_rollback":
				slot := act.Slot
				if slot == "" {
					slot = "main"
				}
				var curRev int64
				if err := tx.QueryRowContext(ctx, "SELECT revision FROM saves WHERE game_id=? AND player_id=? AND slot=? FOR UPDATE", msg.GameID, pid, slot).Scan(&curRev); err != nil {
					return err
				}
				var histBody []byte
				var histSchema int
				var histChecksum string
				var histDeleted bool
				if err := tx.QueryRowContext(ctx,
					"SELECT body,schema_version,checksum,deleted FROM save_history WHERE game_id=? AND player_id=? AND slot=? AND revision=?",
					msg.GameID, pid, slot, act.BeforeRevision,
				).Scan(&histBody, &histSchema, &histChecksum, &histDeleted); err != nil {
					return err
				}
				nextRev := curRev + 1
				if _, err := tx.ExecContext(ctx,
					"UPDATE saves SET revision=?,schema_version=?,body=?,checksum=?,deleted=? WHERE game_id=? AND player_id=? AND slot=?",
					nextRev, histSchema, histBody, histChecksum, histDeleted, msg.GameID, pid, slot,
				); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx,
					"INSERT INTO save_history(game_id,player_id,slot,revision,schema_version,body,checksum,deleted) VALUES(?,?,?,?,?,?,?,?)",
					msg.GameID, pid, slot, nextRev, histSchema, histBody, histChecksum, histDeleted,
				); err != nil {
					return err
				}
			case "reward_grant":
				if act.GrantedMailID != "" {
					var claimed bool
					if err := tx.QueryRowContext(ctx, "SELECT claimed FROM mail WHERE id=? FOR UPDATE", act.GrantedMailID).Scan(&claimed); err == nil && !claimed {
						_, _ = tx.ExecContext(ctx,
							"INSERT INTO mail_states(mail_id,read_at,deleted_at) VALUES(?,0,?) ON DUPLICATE KEY UPDATE deleted_at=IF(deleted_at=0,VALUES(deleted_at),deleted_at)",
							act.GrantedMailID, now,
						)
					}
				}
			}
		}

		afterRaw, _ := json.Marshal(undoSummary)
		_, err := tx.ExecContext(ctx,
			"INSERT INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,'undo','succeeded',?,?,?,?)",
			msg.JobID, msg.GameID, pid, idemKey, parentAfterRaw, afterRaw, "", now,
		)
		return err
	})

	if alreadyLogged {
		return nil
	}
	if err != nil {
		detail := err.Error()
		if len(detail) > 500 {
			detail = detail[:500]
		}
		_, _ = s.DB.ExecContext(ctx,
			"INSERT IGNORE INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,'undo','failed',JSON_OBJECT(),JSON_OBJECT(),?,?)",
			msg.JobID, msg.GameID, pid, idemKey, detail, time.Now().Unix(),
		)
		return err
	}
	return nil
}

func (s *Service) remediationRoutes(m *http.ServeMux) {
	base := "/gm/games/{game}/remediation"

	s.handle(m, "POST "+base+"/cohorts/analyze", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "read")
		if err != nil {
			return nil, err
		}
		var b CohortAnalyzeRequest
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return s.analyzeAnomalyCohort(r.Context(), a, b)
	})

	s.handle(m, "GET "+base+"/cohorts", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "read")
		if err != nil {
			return nil, err
		}
		rows, err := s.queryRowsGeneric(r.Context(),
			"SELECT id,created_by,source,item_id,window_start,window_end,total_players,tier1_count,tier2_count,tier3_count,summary,created_at FROM remediation_cohorts WHERE game_id=? ORDER BY created_at DESC,id DESC LIMIT 50",
			a.Game,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"cohorts": rows}, nil
	})

	s.handle(m, "POST "+base+"/dry-run", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "read")
		if err != nil {
			return nil, err
		}
		var b RemediationBatchRequest
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return s.dryRunRemediation(r.Context(), a.Game, b)
	})

	s.handle(m, "GET "+base+"/jobs", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "read")
		if err != nil {
			return nil, err
		}
		rows, err := s.queryRowsGeneric(r.Context(),
			"SELECT id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,succeeded_players,skipped_players,failed_players,dry_run_summary,actions_dsl,last_error,created_at,updated_at FROM remediation_jobs WHERE game_id=? ORDER BY created_at DESC,id DESC LIMIT 50",
			a.Game,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"jobs": rows}, nil
	})

	s.handle(m, "GET "+base+"/jobs/{job}", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "read")
		if err != nil {
			return nil, err
		}
		jobID := r.PathValue("job")
		jobs, err := s.queryRowsGeneric(r.Context(),
			"SELECT id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,succeeded_players,skipped_players,failed_players,dry_run_summary,actions_dsl,last_error,created_at,updated_at FROM remediation_jobs WHERE game_id=? AND id=?",
			a.Game, jobID,
		)
		if err != nil {
			return nil, err
		}
		if len(jobs) == 0 {
			return nil, bad(404, "remediation_job_not_found")
		}
		limit := 100
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, convErr := strconv.Atoi(raw); convErr == nil && n >= 1 && n <= 500 {
				limit = n
			}
		}
		items, err := s.queryRowsGeneric(r.Context(),
			"SELECT id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at FROM remediation_item_logs WHERE game_id=? AND job_id=? ORDER BY id ASC LIMIT ?",
			a.Game, jobID, limit,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"job": jobs[0], "items": items}, nil
	})

	s.handle(m, "POST "+base+"/jobs/{job}/continue", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "approve")
		if err != nil {
			return nil, err
		}
		var b struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		reason := strings.TrimSpace(b.Reason)
		if len(reason) < 3 || len(reason) > 256 {
			return nil, bad(400, "reason_required")
		}
		jobID := r.PathValue("job")
		err = s.transaction(r.Context(), func(tx *sql.Tx) error {
			var requestID, cohortID, state string
			var canarySize int
			var canaryPassed bool
			var actionsRaw []byte
			if err := tx.QueryRowContext(r.Context(),
				"SELECT request_id,cohort_id,state,canary_size,canary_passed,actions_dsl FROM remediation_jobs WHERE game_id=? AND id=? FOR UPDATE",
				a.Game, jobID,
			).Scan(&requestID, &cohortID, &state, &canarySize, &canaryPassed, &actionsRaw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return bad(404, "remediation_job_not_found")
				}
				return err
			}
			if state != "canary_paused" || !canaryPassed {
				return bad(409, "remediation_job_not_canary_paused")
			}
			var reqPayloadRaw []byte
			if err := tx.QueryRowContext(r.Context(), "SELECT payload FROM gm_requests WHERE game_id=? AND id=?", a.Game, requestID).Scan(&reqPayloadRaw); err != nil {
				return err
			}
			var reqPayload RemediationBatchRequest
			if err := json.Unmarshal(reqPayloadRaw, &reqPayload); err != nil {
				return err
			}
			players, _, err := s.resolveRemediationPlayers(r.Context(), a.Game, reqPayload.CohortID, reqPayload.Players, reqPayload.Tiers)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(r.Context(), "UPDATE remediation_jobs SET state='queued',updated_at=? WHERE id=?", time.Now().Unix(), jobID); err != nil {
				return err
			}
			if err := mq.EnqueueTx(r.Context(), tx, "outbox-"+jobID+"-full", mq.TopicRemediationBatch, a.Game, remediationJobMessage{
				JobID:      jobID,
				GameID:     a.Game,
				RequestID:  requestID,
				CohortID:   cohortID,
				Mode:       "remediation",
				Phase:      "full",
				Players:    players,
				Actions:    reqPayload.Actions,
				CanarySize: canarySize,
			}); err != nil {
				return err
			}
			return audit(r, tx, a, "remediation_canary_promoted", reason, map[string]any{"job_id": jobID, "request_id": requestID})
		})
		if err == nil && s.OutboxRelay != nil {
			s.OutboxRelay.Wake()
		}
		return map[string]any{"ok": true, "job_id": jobID}, err
	})

	s.handle(m, "POST "+base+"/jobs/{job}/undo-request", func(r *http.Request) (any, error) {
		a, err := s.gm(r, "write")
		if err != nil {
			return nil, err
		}
		var b struct {
			RequestID string `json:"request_id"`
			Reason    string `json:"reason"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		reason := strings.TrimSpace(b.Reason)
		if len(reason) < 3 || len(reason) > 256 {
			return nil, bad(400, "reason_required")
		}
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "undo-" + random()[:16]
		}
		payload, _ := json.Marshal(RemediationUndoRequest{SourceJobID: r.PathValue("job")})
		createdID, err := s.createGMRequest(r.Context(), a, reqID, "remediation_undo", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{"request_id": createdID, "kind": "remediation_undo", "state": "pending"}, nil
	})
}

package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"strings"
)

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
		return nil, "", gamebackend.Bad(400, "cohort_or_players_required")
	}
	var membersRaw, summaryRaw []byte
	err := s.Backend.DBHandle().QueryRowContext(ctx,
		"SELECT members,summary FROM remediation_cohorts WHERE game_id=? AND id=?",
		gameID, strings.TrimSpace(cohortID),
	).Scan(&membersRaw, &summaryRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", gamebackend.Bad(404, "cohort_not_found")
	}
	if err != nil {
		return nil, "", err
	}
	var members []CohortMember
	if err := json.Unmarshal(membersRaw, &members); err != nil {
		return nil, "", err
	}
	var summaryMap map[string]any
	if len(summaryRaw) > 0 {
		if err := json.Unmarshal(summaryRaw, &summaryMap); err != nil {
			return nil, "", err
		}
	}
	csvChecksum, _ := summaryMap["csv_checksum"].(string)

	tierFilter := map[int]bool{}
	for _, t := range tiers {
		tierFilter[t] = true
	}
	out := make([]string, 0, len(members))
	for _, m := range members {
		if len(tierFilter) == 0 || tierFilter[m.Tier] {
			out = append(out, m.PlayerID)
		}
	}
	return out, csvChecksum, nil
}

func findRevocableMails(ctx context.Context, q interface {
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

func (s *Service) DryRunRemediation(ctx context.Context, gameID string, req RemediationBatchRequest) (RemediationDryRun, error) {
	db := s.Backend.DBHandle()
	if err := ValidateRemediationActions(ctx, db, gameID, req.Actions); err != nil {
		return RemediationDryRun{}, err
	}
	players, _, err := s.resolveRemediationPlayers(ctx, gameID, req.CohortID, req.Players, req.Tiers)
	if err != nil {
		return RemediationDryRun{}, err
	}
	if len(players) == 0 {
		return RemediationDryRun{}, gamebackend.Bad(400, "no_target_players")
	}
	validPlayers, err := s.Backend.FilterExistingProfiles(ctx, gameID, players)
	if err != nil {
		return RemediationDryRun{}, err
	}
	if len(validPlayers) != len(players) {
		return RemediationDryRun{}, gamebackend.Bad(400, "unknown_player")
	}

	summary := RemediationDryRunSummary{TotalPlayers: len(players)}
	previews := make([]RemediationPlayerDiff, 0, min(20, len(players)))
	for _, pid := range players {
		diff, err := simulatePlayerDryRun(ctx, db, gameID, pid, req.Actions, &summary)
		if err != nil {
			return RemediationDryRun{}, err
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

	summary.RiskLevel, summary.RecommendedCanary = ComputeRemediationRisk(summary.TotalPlayers, req.Actions)
	summary.SummaryText = fmt.Sprintf(
		"共 %d 人：%d 人可直接执行，%d 人需扣至 0/记欠债，%d 人需人工介入（回收 %d，新增欠债 %d，作废邮件 %d，回滚存档 %d，补发 %d）",
		summary.TotalPlayers, summary.DirectSucceedCount, summary.ClampedOrDebtCount, summary.ManualReviewCount,
		summary.TotalClawback, summary.TotalNewDebt, summary.MailsToRevoke, summary.SavesToRollback, summary.GrantsToIssue,
	)
	return RemediationDryRun{Summary: summary, PlayerPreviews: previews}, nil
}

func simulatePlayerDryRun(ctx context.Context, db *sql.DB, gameID, pid string, actions []RemediationAction, summary *RemediationDryRunSummary) (RemediationPlayerDiff, error) {
	diff := RemediationPlayerDiff{
		PlayerID: pid, Outcome: "direct",
		InventoryBefore: map[string]int64{}, InventoryAfter: map[string]int64{},
		DebtBefore: map[string]int64{}, DebtAfter: map[string]int64{},
	}
	for _, act := range actions {
		switch act.Type {
		case "inventory_clawback":
			if err := simulateClawbackAction(ctx, db, gameID, pid, act, &diff, summary); err != nil {
				return diff, err
			}
		case "mail_revoke":
			mailIDs, err := findRevocableMails(ctx, db, gameID, pid, act, false)
			if err != nil {
				return diff, err
			}
			diff.MailsToRevoke = append(diff.MailsToRevoke, mailIDs...)
			summary.MailsToRevoke += len(mailIDs)
		case "save_rollback":
			if err := simulateSaveRollbackAction(ctx, db, gameID, pid, act, &diff, summary); err != nil {
				return diff, err
			}
		case "reward_grant":
			summary.GrantsToIssue++
		}
	}
	return diff, nil
}

func simulateClawbackAction(ctx context.Context, db *sql.DB, gameID, pid string, act RemediationAction, diff *RemediationPlayerDiff, summary *RemediationDryRunSummary) error {
	if _, ok := diff.InventoryBefore[act.Item]; !ok {
		var bal, debt int64
		if err := db.QueryRowContext(ctx, "SELECT COALESCE((SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=?),0)", gameID, pid, act.Item).Scan(&bal); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, "SELECT COALESCE((SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=?),0)", gameID, pid, act.Item).Scan(&debt); err != nil {
			return err
		}
		diff.InventoryBefore[act.Item] = bal
		diff.InventoryAfter[act.Item] = bal
		diff.DebtBefore[act.Item] = debt
		diff.DebtAfter[act.Item] = debt
	}
	bal := diff.InventoryAfter[act.Item]
	policy := act.ConflictPolicy
	if policy == "" {
		policy = "clamp_zero"
	}
	if bal >= act.Amount {
		diff.InventoryAfter[act.Item] = bal - act.Amount
		summary.TotalClawback += act.Amount
		return nil
	}
	switch policy {
	case "strict":
		diff.Outcome = "manual_review"
		diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_insufficient_balance(%d<%d)", act.Item, bal, act.Amount))
	case "clamp_zero":
		summary.TotalClawback += bal
		diff.InventoryAfter[act.Item] = 0
		if diff.Outcome == "direct" {
			diff.Outcome = "clamped_or_debt"
		}
		diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_clamped_to_zero(deduct=%d)", act.Item, bal))
	case "allow_debt":
		deficit := act.Amount - bal
		summary.TotalClawback += bal
		summary.TotalNewDebt += deficit
		diff.InventoryAfter[act.Item] = 0
		diff.DebtAfter[act.Item] += deficit
		if diff.Outcome == "direct" {
			diff.Outcome = "clamped_or_debt"
		}
		diff.Reasons = append(diff.Reasons, fmt.Sprintf("%s_debt_added(%d)", act.Item, deficit))
	}
	return nil
}

func simulateSaveRollbackAction(ctx context.Context, db *sql.DB, gameID, pid string, act RemediationAction, diff *RemediationPlayerDiff, summary *RemediationDryRunSummary) error {
	slot := strings.TrimSpace(act.Slot)
	if slot == "" {
		slot = "main"
	}
	var curRev int64
	var deleted bool
	err := db.QueryRowContext(ctx, "SELECT revision,deleted FROM saves WHERE game_id=? AND player_id=? AND slot=?", gameID, pid, slot).Scan(&curRev, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		diff.Outcome = "manual_review"
		diff.Reasons = append(diff.Reasons, "save_not_found:"+slot)
		return nil
	}
	if err != nil {
		return err
	}
	target := act.TargetRevision
	if target <= 0 {
		target = curRev - act.RollbackSteps
	}
	var histDeleted bool
	hErr := db.QueryRowContext(ctx, "SELECT deleted FROM save_history WHERE game_id=? AND player_id=? AND slot=? AND revision=?", gameID, pid, slot, target).Scan(&histDeleted)
	if hErr != nil && !errors.Is(hErr, sql.ErrNoRows) {
		return hErr
	}
	if errors.Is(hErr, sql.ErrNoRows) || histDeleted {
		diff.Outcome = "manual_review"
		diff.Reasons = append(diff.Reasons, fmt.Sprintf("save_history_missing:%s@%d", slot, target))
		return nil
	}
	diff.SaveBeforeRev = &curRev
	diff.SaveTargetRev = &target
	summary.SavesToRollback++
	return nil
}

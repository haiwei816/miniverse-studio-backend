package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/mq"
	"strings"
	"time"
)

func (s *Service) HandleRemediationBatchMessage(ctx context.Context, msg mq.Message) error {
	var p remediationJobMessage
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		return err
	}
	db := s.Backend.DBHandle()
	if db == nil {
		return nil
	}
	_, _ = db.ExecContext(ctx, "UPDATE remediation_jobs SET state='running',updated_at=? WHERE id=?", time.Now().Unix(), p.JobID)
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

	succeeded, skipped, failed := countRemediationItemStatuses(ctx, db, p.JobID)
	finalState, canaryPassed := resolveRemediationJobState(p, succeeded, skipped, failed)
	_, _ = db.ExecContext(ctx,
		"UPDATE remediation_jobs SET state=?,canary_passed=?,succeeded_players=?,skipped_players=?,failed_players=?,last_error=?,updated_at=? WHERE id=?",
		finalState, canaryPassed, succeeded, skipped, failed, lastErr, time.Now().Unix(), p.JobID,
	)
	return nil
}

func resolveRemediationJobState(p remediationJobMessage, succeeded, skipped, failed int) (string, bool) {
	canaryPassed := p.CanarySize > 0 && failed == 0
	if p.Phase == "canary" {
		if failed > 0 {
			return "failed", false
		}
		return "canary_paused", true
	}
	if failed > 0 && succeeded == 0 && skipped == 0 {
		return "failed", canaryPassed
	}
	if failed > 0 {
		return "partial_failed", canaryPassed
	}
	return "completed", canaryPassed
}

func countRemediationItemStatuses(ctx context.Context, db *sql.DB, jobID string) (succeeded, skipped, failed int) {
	rows, err := db.QueryContext(ctx, "SELECT status,COUNT(*) FROM remediation_item_logs WHERE job_id=? GROUP BY status", jobID)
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
	beforeSnap := map[string]any{"inventory": map[string]int64{}, "debts": map[string]int64{}}
	afterSnap := map[string]any{"inventory": map[string]int64{}, "debts": map[string]int64{}}
	var alreadyLogged bool

	err := s.Backend.Transaction(ctx, func(tx *sql.Tx) error {
		var existing string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM remediation_item_logs WHERE job_id=? AND idempotency_key=? FOR UPDATE", msg.JobID, pid).Scan(&existing); err == nil {
			alreadyLogged = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		applied, err := s.applyPlayerActionsTx(ctx, tx, msg, pid, now, beforeSnap, afterSnap)
		if err != nil {
			return err
		}
		afterSnap["applied_actions"] = applied
		bRaw, _ := json.Marshal(beforeSnap)
		aRaw, _ := json.Marshal(afterSnap)
		_, err = tx.ExecContext(ctx,
			"INSERT INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,?,'succeeded',?,?,?,?)",
			msg.JobID, msg.GameID, pid, pid, msg.Phase, bRaw, aRaw, "", now,
		)
		return err
	})
	if alreadyLogged {
		return nil
	}
	if err != nil {
		return s.recordRemediationPlayerError(ctx, msg, pid, err)
	}
	return nil
}

func (s *Service) applyPlayerActionsTx(ctx context.Context, tx *sql.Tx, msg remediationJobMessage, pid string, now int64, beforeSnap, afterSnap map[string]any) ([]appliedActionRecord, error) {
	var applied []appliedActionRecord
	for idx, act := range msg.Actions {
		var rec appliedActionRecord
		var err error
		switch act.Type {
		case "inventory_clawback":
			rec, err = applyClawbackTx(ctx, tx, msg.JobID, msg.GameID, pid, idx, act, now, beforeSnap, afterSnap)
		case "mail_revoke":
			rec, err = applyMailRevokeTx(ctx, tx, msg.GameID, pid, act, now)
		case "save_rollback":
			rec, err = applySaveRollbackTx(ctx, tx, msg.GameID, pid, act, beforeSnap, afterSnap)
		case "reward_grant":
			rec, err = s.applyRewardGrantTx(ctx, tx, msg.JobID, msg.GameID, pid, idx, act)
		}
		if err != nil {
			return nil, err
		}
		applied = append(applied, rec)
	}
	return applied, nil
}

func (s *Service) recordRemediationPlayerError(ctx context.Context, msg remediationJobMessage, pid string, err error) error {
	status := "failed"
	var p gamebackend.Problem
	if errors.As(err, &p) && p.Code == "insufficient_balance_strict" {
		status = "skipped"
	}
	detail := err.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, _ = s.Backend.DBHandle().ExecContext(ctx,
		"INSERT IGNORE INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,?,?,JSON_OBJECT(),JSON_OBJECT(),?,?)",
		msg.JobID, msg.GameID, pid, pid, msg.Phase, status, detail, time.Now().Unix(),
	)
	if status == "skipped" {
		return nil
	}
	return err
}

func applyClawbackTx(ctx context.Context, tx *sql.Tx, jobID, gameID, pid string, idx int, act RemediationAction, now int64, beforeSnap, afterSnap map[string]any) (appliedActionRecord, error) {
	if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO inventory(game_id,player_id,item,amount) VALUES(?,?,?,0)", gameID, pid, act.Item); err != nil {
		return appliedActionRecord{}, err
	}
	var bal, debt int64
	if err := tx.QueryRowContext(ctx, "SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", gameID, pid, act.Item).Scan(&bal); err != nil {
		return appliedActionRecord{}, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", gameID, pid, act.Item).Scan(&debt); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return appliedActionRecord{}, err
	}
	beforeInv := beforeSnap["inventory"].(map[string]int64)
	beforeDebt := beforeSnap["debts"].(map[string]int64)
	if _, ok := beforeInv[act.Item]; !ok {
		beforeInv[act.Item] = bal
		beforeDebt[act.Item] = debt
	}
	deduct, debtAdded, err := computeClawbackDelta(bal, act)
	if err != nil {
		return appliedActionRecord{}, err
	}
	newBal := bal - deduct
	if deduct > 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE inventory SET amount=? WHERE game_id=? AND player_id=? AND item=?", newBal, gameID, pid, act.Item); err != nil {
			return appliedActionRecord{}, err
		}
		bKey := fmt.Sprintf("rem:%s:%d", jobID, idx)
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO inventory_ledger(game_id,player_id,item,delta,balance,business_key,reason,created_at) VALUES(?,?,?,?,?,?,?,?)",
			gameID, pid, act.Item, -deduct, newBal, bKey, "remediation_clawback", now,
		); err != nil {
			return appliedActionRecord{}, err
		}
	}
	if debtAdded > 0 {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO player_debts(game_id,player_id,item,amount,updated_at) VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE amount=amount+VALUES(amount),updated_at=VALUES(updated_at)",
			gameID, pid, act.Item, debtAdded, now,
		); err != nil {
			return appliedActionRecord{}, err
		}
	}
	afterSnap["inventory"].(map[string]int64)[act.Item] = newBal
	afterSnap["debts"].(map[string]int64)[act.Item] = debt + debtAdded
	return appliedActionRecord{Type: "inventory_clawback", Item: act.Item, RequestedAmount: act.Amount, DeductedAmount: deduct, DebtAdded: debtAdded}, nil
}

func computeClawbackDelta(bal int64, act RemediationAction) (deduct, debtAdded int64, err error) {
	if bal >= act.Amount {
		return act.Amount, 0, nil
	}
	policy := act.ConflictPolicy
	if policy == "" {
		policy = "clamp_zero"
	}
	switch policy {
	case "strict":
		return 0, 0, gamebackend.Bad(409, "insufficient_balance_strict")
	case "clamp_zero":
		return bal, 0, nil
	case "allow_debt":
		return bal, act.Amount - bal, nil
	default:
		return 0, 0, gamebackend.Bad(400, "invalid_conflict_policy")
	}
}

func applyMailRevokeTx(ctx context.Context, tx *sql.Tx, gameID, pid string, act RemediationAction, now int64) (appliedActionRecord, error) {
	mailIDs, err := findRevocableMails(ctx, tx, gameID, pid, act, true)
	if err != nil {
		return appliedActionRecord{}, err
	}
	for _, mid := range mailIDs {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO mail_states(mail_id,read_at,deleted_at) VALUES(?,0,?) ON DUPLICATE KEY UPDATE deleted_at=IF(deleted_at=0,VALUES(deleted_at),deleted_at)",
			mid, now,
		); err != nil {
			return appliedActionRecord{}, err
		}
	}
	return appliedActionRecord{Type: "mail_revoke", Item: act.Item, RevokedMailIDs: mailIDs}, nil
}

func applySaveRollbackTx(ctx context.Context, tx *sql.Tx, gameID, pid string, act RemediationAction, beforeSnap, afterSnap map[string]any) (appliedActionRecord, error) {
	slot := strings.TrimSpace(act.Slot)
	if slot == "" {
		slot = "main"
	}
	var curRev int64
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM saves WHERE game_id=? AND player_id=? AND slot=? FOR UPDATE", gameID, pid, slot).Scan(&curRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return appliedActionRecord{}, gamebackend.Bad(404, "save_not_found")
		}
		return appliedActionRecord{}, err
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
		gameID, pid, slot, targetRev,
	).Scan(&histBody, &histSchema, &histChecksum, &histDeleted); err != nil || histDeleted {
		return appliedActionRecord{}, gamebackend.Bad(404, "save_history_not_found")
	}
	nextRev := curRev + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE saves SET revision=?,schema_version=?,body=?,checksum=?,deleted=FALSE WHERE game_id=? AND player_id=? AND slot=?",
		nextRev, histSchema, histBody, histChecksum, gameID, pid, slot,
	); err != nil {
		return appliedActionRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO save_history(game_id,player_id,slot,revision,schema_version,body,checksum,deleted) VALUES(?,?,?,?,?,?,?,FALSE)",
		gameID, pid, slot, nextRev, histSchema, histBody, histChecksum,
	); err != nil {
		return appliedActionRecord{}, err
	}
	beforeSnap["save_"+slot] = curRev
	afterSnap["save_"+slot] = nextRev
	return appliedActionRecord{Type: "save_rollback", Slot: slot, BeforeRevision: curRev, AfterRevision: nextRev, RestoredFromRevision: targetRev}, nil
}

func (s *Service) applyRewardGrantTx(ctx context.Context, tx *sql.Tx, jobID, gameID, pid string, idx int, act RemediationAction) (appliedActionRecord, error) {
	bKey := fmt.Sprintf("rem:%s:%d", jobID, idx)
	if err := s.Backend.GrantTx(ctx, tx, gameID, pid, bKey, act.Item, act.Amount); err != nil {
		return appliedActionRecord{}, err
	}
	grantID := gamebackend.HashHex(gameID + "/" + pid + "/" + bKey)[:48]
	return appliedActionRecord{Type: "reward_grant", Item: act.Item, GrantedMailID: grantID, GrantAmount: act.Amount}, nil
}

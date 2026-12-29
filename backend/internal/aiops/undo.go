package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"time"
)

func (s *Service) executeUndoJob(ctx context.Context, msg remediationJobMessage) error {
	db := s.Backend.DBHandle()
	rows, err := db.QueryContext(ctx,
		"SELECT player_id,after_snapshot FROM remediation_item_logs WHERE job_id=? AND status='succeeded' ORDER BY id ASC",
		msg.ParentJobID,
	)
	if err != nil {
		errMsg := err.Error()
		if len(errMsg) > 500 {
			errMsg = errMsg[:500]
		}
		_, _ = db.ExecContext(ctx, "UPDATE remediation_jobs SET state='running',last_error=?,updated_at=? WHERE id=?", errMsg, time.Now().Unix(), msg.JobID)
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if _, err := db.ExecContext(ctx, "UPDATE remediation_jobs SET total_players=?,updated_at=? WHERE id=?", len(entries), time.Now().Unix(), msg.JobID); err != nil {
		return err
	}

	var lastErr string
	var retryableErr error
	for _, entry := range entries {
		if err := s.executeUndoPlayer(ctx, msg, entry.pid, entry.afterRaw); err != nil {
			lastErr = err.Error()
			var p gamebackend.Problem
			if !errors.As(err, &p) && retryableErr == nil {
				retryableErr = err
			}
		}
	}
	succeeded, skipped, failed, countErr := countRemediationItemStatuses(ctx, db, msg.JobID)
	if countErr != nil {
		return countErr
	}
	finalState := "completed"
	if retryableErr != nil {
		// Keep state non-'failed' while MQ retries so duplicate undo approvals remain blocked.
		finalState = "running"
	} else if failed > 0 && succeeded == 0 {
		finalState = "failed"
	} else if failed > 0 {
		finalState = "partial_failed"
	}
	if _, err := db.ExecContext(ctx,
		"UPDATE remediation_jobs SET state=?,succeeded_players=?,skipped_players=?,failed_players=?,last_error=?,updated_at=? WHERE id=?",
		finalState, succeeded, skipped, failed, lastErr, time.Now().Unix(), msg.JobID,
	); err != nil {
		return err
	}
	if retryableErr == nil && finalState == "failed" && succeeded == 0 {
		if _, err := db.ExecContext(ctx,
			"UPDATE remediation_jobs SET state='completed',updated_at=? WHERE game_id=? AND id=? AND state='undone'",
			time.Now().Unix(), msg.GameID, msg.ParentJobID,
		); err != nil {
			return err
		}
	}
	return retryableErr
}

func (s *Service) executeUndoPlayer(ctx context.Context, msg remediationJobMessage, pid string, parentAfterRaw []byte) error {
	var parentAfter struct {
		AppliedActions []appliedActionRecord `json:"applied_actions"`
	}
	if err := json.Unmarshal(parentAfterRaw, &parentAfter); err != nil {
		return err
	}
	now := time.Now().Unix()
	idemKey := "undo:" + msg.ParentJobID + ":" + pid
	var alreadyLogged bool

	err := s.Backend.Transaction(ctx, func(tx *sql.Tx) error {
		alreadyLogged = false
		// Prevent duplicate undo execution across distinct undo jobs for the same parent job.
		var priorStatus string
		if err := tx.QueryRowContext(ctx,
			"SELECT status FROM remediation_item_logs WHERE game_id=? AND idempotency_key=? AND status IN ('succeeded','skipped') FOR UPDATE",
			msg.GameID, idemKey,
		).Scan(&priorStatus); err == nil {
			alreadyLogged = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var existing string
		hasExisting := false
		if err := tx.QueryRowContext(ctx, "SELECT status FROM remediation_item_logs WHERE job_id=? AND idempotency_key=? FOR UPDATE", msg.JobID, idemKey).Scan(&existing); err == nil {
			if existing == "succeeded" || existing == "skipped" {
				alreadyLogged = true
				return nil
			}
			hasExisting = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for i := len(parentAfter.AppliedActions) - 1; i >= 0; i-- {
			if err := undoSingleActionTx(ctx, tx, msg.ParentJobID, msg.GameID, pid, i, parentAfter.AppliedActions[i], now); err != nil {
				return err
			}
		}
		afterRaw, _ := json.Marshal(map[string]any{"reversed_actions": len(parentAfter.AppliedActions)})
		if hasExisting {
			_, err := tx.ExecContext(ctx,
				"UPDATE remediation_item_logs SET status='succeeded',before_snapshot=?,after_snapshot=?,detail='',created_at=? WHERE job_id=? AND idempotency_key=?",
				parentAfterRaw, afterRaw, now, msg.JobID, idemKey,
			)
			return err
		}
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
		if _, logErr := s.Backend.DBHandle().ExecContext(ctx,
			"INSERT INTO remediation_item_logs(job_id,game_id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at) VALUES(?,?,?,?,'undo','failed',JSON_OBJECT(),JSON_OBJECT(),?,?) ON DUPLICATE KEY UPDATE status=IF(status IN ('succeeded','skipped'),status,'failed'),detail=IF(status IN ('succeeded','skipped'),detail,VALUES(detail)),created_at=IF(status IN ('succeeded','skipped'),created_at,VALUES(created_at))",
			msg.JobID, msg.GameID, pid, idemKey, detail, time.Now().Unix(),
		); logErr != nil {
			return errors.Join(err, logErr)
		}
		return err
	}
	return nil
}

func undoSingleActionTx(ctx context.Context, tx *sql.Tx, parentJobID, gameID, pid string, idx int, act appliedActionRecord, now int64) error {
	switch act.Type {
	case "inventory_clawback":
		return undoClawbackTx(ctx, tx, parentJobID, gameID, pid, idx, act, now)
	case "mail_revoke":
		return undoMailRevokeTx(ctx, tx, act)
	case "save_rollback":
		return undoSaveRollbackTx(ctx, tx, gameID, pid, act)
	case "reward_grant":
		return undoRewardGrantTx(ctx, tx, act, now)
	}
	return nil
}

func undoClawbackTx(ctx context.Context, tx *sql.Tx, parentJobID, gameID, pid string, idx int, act appliedActionRecord, now int64) error {
	if act.DeductedAmount > 0 {
		if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO inventory(game_id,player_id,item,amount) VALUES(?,?,?,0)", gameID, pid, act.Item); err != nil {
			return err
		}
		var bal int64
		if err := tx.QueryRowContext(ctx, "SELECT amount FROM inventory WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", gameID, pid, act.Item).Scan(&bal); err != nil {
			return err
		}
		newBal := bal + act.DeductedAmount
		if _, err := tx.ExecContext(ctx, "UPDATE inventory SET amount=? WHERE game_id=? AND player_id=? AND item=?", newBal, gameID, pid, act.Item); err != nil {
			return err
		}
		bKey := fmt.Sprintf("undo:%s:%d", parentJobID, idx)
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO inventory_ledger(game_id,player_id,item,delta,balance,business_key,reason,created_at) VALUES(?,?,?,?,?,?,?,?)",
			gameID, pid, act.Item, act.DeductedAmount, newBal, bKey, "remediation_undo", now,
		); err != nil {
			return err
		}
	}
	if act.DebtAdded > 0 {
		var debt int64
		err := tx.QueryRowContext(ctx, "SELECT amount FROM player_debts WHERE game_id=? AND player_id=? AND item=? FOR UPDATE", gameID, pid, act.Item).Scan(&debt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			remaining := max(int64(0), debt-act.DebtAdded)
			if remaining == 0 {
				if _, err := tx.ExecContext(ctx, "DELETE FROM player_debts WHERE game_id=? AND player_id=? AND item=?", gameID, pid, act.Item); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, "UPDATE player_debts SET amount=?,updated_at=? WHERE game_id=? AND player_id=? AND item=?", remaining, now, gameID, pid, act.Item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func undoMailRevokeTx(ctx context.Context, tx *sql.Tx, act appliedActionRecord) error {
	for _, mid := range act.RevokedMailIDs {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_states SET deleted_at=0 WHERE mail_id=?", mid); err != nil {
			return err
		}
	}
	return nil
}

func undoSaveRollbackTx(ctx context.Context, tx *sql.Tx, gameID, pid string, act appliedActionRecord) error {
	slot := act.Slot
	if slot == "" {
		slot = "main"
	}
	var curRev int64
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM saves WHERE game_id=? AND player_id=? AND slot=? FOR UPDATE", gameID, pid, slot).Scan(&curRev); err != nil {
		return err
	}
	var histBody []byte
	var histSchema int
	var histChecksum string
	var histDeleted bool
	if err := tx.QueryRowContext(ctx,
		"SELECT body,schema_version,checksum,deleted FROM save_history WHERE game_id=? AND player_id=? AND slot=? AND revision=?",
		gameID, pid, slot, act.BeforeRevision,
	).Scan(&histBody, &histSchema, &histChecksum, &histDeleted); err != nil {
		return err
	}
	nextRev := curRev + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE saves SET revision=?,schema_version=?,body=?,checksum=?,deleted=? WHERE game_id=? AND player_id=? AND slot=?",
		nextRev, histSchema, histBody, histChecksum, histDeleted, gameID, pid, slot,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO save_history(game_id,player_id,slot,revision,schema_version,body,checksum,deleted) VALUES(?,?,?,?,?,?,?,?)",
		gameID, pid, slot, nextRev, histSchema, histBody, histChecksum, histDeleted,
	)
	return err
}

func undoRewardGrantTx(ctx context.Context, tx *sql.Tx, act appliedActionRecord, now int64) error {
	if act.GrantedMailID == "" {
		return nil
	}
	var claimed bool
	err := tx.QueryRowContext(ctx, "SELECT claimed FROM mail WHERE id=? FOR UPDATE", act.GrantedMailID).Scan(&claimed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && !claimed {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO mail_states(mail_id,read_at,deleted_at) VALUES(?,0,?) ON DUPLICATE KEY UPDATE deleted_at=IF(deleted_at=0,VALUES(deleted_at),deleted_at)",
			act.GrantedMailID, now,
		); err != nil {
			return err
		}
	}
	return nil
}

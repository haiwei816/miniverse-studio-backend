package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/mq"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Service) registerRemediationHooks() {
	s.Backend.RegisterMQTopic(mq.TopicRemediationBatch, "miniverse-remediation-workers", s.HandleRemediationBatchMessage)
	s.Backend.RegisterRequestKind("remediation_batch", gamebackend.CustomRequestHandler{
		Validate:    s.validateRemediationBatchRequest,
		ApproveTx:   s.approveRemediationBatchTx,
		AfterCommit: func(_ context.Context, _ string, _ json.RawMessage) { s.Backend.WakeOutbox() },
	})
	s.Backend.RegisterRequestKind("remediation_undo", gamebackend.CustomRequestHandler{
		Validate:    s.validateRemediationUndoRequest,
		ApproveTx:   s.approveRemediationUndoTx,
		AfterCommit: func(_ context.Context, _ string, _ json.RawMessage) { s.Backend.WakeOutbox() },
	})
	s.Backend.RegisterRequestKind("instance_drain", gamebackend.CustomRequestHandler{
		Validate:  s.validateInstanceDrainRequest,
		ApproveTx: s.approveInstanceDrainTx,
		AfterCommit: func(ctx context.Context, _ string, raw json.RawMessage) {
			if s.Realtime == nil {
				return
			}
			var req struct {
				InstanceID string `json:"instance_id"`
				Reason     string `json:"reason"`
			}
			if json.Unmarshal(raw, &req) == nil {
				_ = s.Realtime.RequestInstanceDrain(ctx, req.InstanceID, req.Reason)
			}
		},
	})
}

func (s *Service) validateInstanceDrainRequest(_ context.Context, _ string, raw json.RawMessage) error {
	var req struct {
		InstanceID string `json:"instance_id"`
		Reason     string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || len(strings.TrimSpace(req.Reason)) < 3 {
		return gamebackend.Bad(400, "invalid_instance_drain")
	}
	return nil
}

func (s *Service) approveInstanceDrainTx(ctx context.Context, tx *sql.Tx, gm gamebackend.GM, _ string, reason string, raw json.RawMessage) error {
	var req map[string]any
	_ = json.Unmarshal(raw, &req)
	return s.Backend.AuditCtx(ctx, tx, gm, "approve_instance_drain", reason, req)
}

func (s *Service) validateRemediationBatchRequest(ctx context.Context, gameID string, raw json.RawMessage) error {
	var b RemediationBatchRequest
	if err := json.Unmarshal(raw, &b); err != nil {
		return gamebackend.Bad(400, "invalid_remediation_request")
	}
	db := s.Backend.DBHandle()
	if err := ValidateRemediationActions(ctx, db, gameID, b.Actions); err != nil {
		return err
	}
	if b.CanarySize < 0 || b.CanarySize > 500 {
		return gamebackend.Bad(400, "invalid_canary_size")
	}
	players, _, err := s.resolveRemediationPlayers(ctx, gameID, b.CohortID, b.Players, b.Tiers)
	if err != nil {
		return err
	}
	if len(players) < 1 || len(players) > 50000 {
		return gamebackend.Bad(400, "no_target_players")
	}
	validPlayers, err := s.Backend.FilterExistingProfiles(ctx, gameID, players)
	if err != nil {
		return err
	}
	if len(validPlayers) != len(players) {
		return gamebackend.Bad(400, "unknown_player")
	}
	return nil
}

func (s *Service) validateRemediationUndoRequest(ctx context.Context, gameID string, raw json.RawMessage) error {
	var b RemediationUndoRequest
	if err := json.Unmarshal(raw, &b); err != nil || strings.TrimSpace(b.SourceJobID) == "" || len(b.SourceJobID) > 64 {
		return gamebackend.Bad(400, "invalid_remediation_undo")
	}
	var mode, state string
	err := s.Backend.DBHandle().QueryRowContext(ctx, "SELECT mode,state FROM remediation_jobs WHERE game_id=? AND id=?", gameID, strings.TrimSpace(b.SourceJobID)).Scan(&mode, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return gamebackend.Bad(404, "remediation_job_not_found")
	}
	if err != nil {
		return err
	}
	if mode != "remediation" {
		return gamebackend.Bad(400, "invalid_undo_source")
	}
	if state != "completed" && state != "partial_failed" && state != "canary_paused" {
		return gamebackend.Bad(409, "remediation_job_not_undoable")
	}
	var existingUndo int
	if err := s.Backend.DBHandle().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM remediation_jobs WHERE game_id=? AND parent_job_id=? AND mode='undo' AND state<>'failed'",
		gameID, strings.TrimSpace(b.SourceJobID),
	).Scan(&existingUndo); err != nil {
		return err
	}
	if existingUndo > 0 {
		return gamebackend.Bad(409, "remediation_job_already_undone")
	}
	return nil
}

func (s *Service) approveRemediationBatchTx(ctx context.Context, tx *sql.Tx, a gamebackend.GM, reqID, _ string, raw json.RawMessage) error {
	var v RemediationBatchRequest
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	players, _, err := s.resolveRemediationPlayers(ctx, a.Game, v.CohortID, v.Players, v.Tiers)
	if err != nil {
		return err
	}
	if len(players) == 0 {
		return gamebackend.Bad(400, "no_target_players")
	}
	riskLevel, recCanary := ComputeRemediationRisk(len(players), v.Actions)
	canarySize := v.CanarySize
	if canarySize == 0 && len(players) > 500 {
		canarySize = recCanary
	}
	phase := "full"
	if canarySize > 0 && canarySize < len(players) {
		phase = "canary"
	}
	drySummaryRaw := []byte("{}")
	if v.DryRunSummary != nil {
		if m, mErr := json.Marshal(v.DryRunSummary); mErr == nil {
			drySummaryRaw = m
		}
	}
	actionsRaw, _ := json.Marshal(v.Actions)
	if len(actionsRaw) == 0 {
		actionsRaw = []byte("[]")
	}
	jobID := "rem-" + gamebackend.RandomHex()[:16]
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO remediation_jobs(id,game_id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,dry_run_summary,actions_dsl,created_at,updated_at) VALUES(?,?,?,?,'','remediation',?,?,FALSE,'queued',?,?,?,?,?)",
		jobID, a.Game, reqID, strings.TrimSpace(v.CohortID), riskLevel, canarySize, len(players), drySummaryRaw, actionsRaw, now, now,
	); err != nil {
		return err
	}
	return mq.EnqueueTx(ctx, tx, "outbox-"+jobID, mq.TopicRemediationBatch, a.Game, remediationJobMessage{
		JobID: jobID, GameID: a.Game, RequestID: reqID, CohortID: strings.TrimSpace(v.CohortID),
		Mode: "remediation", Phase: phase, Players: players, Actions: v.Actions, CanarySize: canarySize,
	})
}

func (s *Service) approveRemediationUndoTx(ctx context.Context, tx *sql.Tx, a gamebackend.GM, reqID, _ string, raw json.RawMessage) error {
	var v RemediationUndoRequest
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	srcID := strings.TrimSpace(v.SourceJobID)
	var srcMode, srcState string
	if err := tx.QueryRowContext(ctx, "SELECT mode,state FROM remediation_jobs WHERE game_id=? AND id=? FOR UPDATE", a.Game, srcID).Scan(&srcMode, &srcState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return gamebackend.Bad(404, "remediation_job_not_found")
		}
		return err
	}
	if srcMode != "remediation" {
		return gamebackend.Bad(400, "invalid_undo_source")
	}
	if srcState != "completed" && srcState != "partial_failed" && srcState != "canary_paused" {
		return gamebackend.Bad(409, "remediation_job_not_undoable")
	}
	var existingUndo int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM remediation_jobs WHERE game_id=? AND parent_job_id=? AND mode='undo' AND state<>'failed' FOR UPDATE",
		a.Game, srcID,
	).Scan(&existingUndo); err != nil {
		return err
	}
	if existingUndo > 0 {
		return gamebackend.Bad(409, "remediation_job_already_undone")
	}
	jobID := "rem-" + gamebackend.RandomHex()[:16]
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx,
		"UPDATE remediation_jobs SET state='undone',updated_at=? WHERE game_id=? AND id=?",
		now, a.Game, srcID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO remediation_jobs(id,game_id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,dry_run_summary,actions_dsl,created_at,updated_at) VALUES(?,?,?,'',?,'undo','normal',0,FALSE,'queued',0,JSON_OBJECT(),JSON_ARRAY(),?,?)",
		jobID, a.Game, reqID, srcID, now, now,
	); err != nil {
		return err
	}
	return mq.EnqueueTx(ctx, tx, "outbox-"+jobID, mq.TopicRemediationBatch, a.Game, remediationJobMessage{
		JobID: jobID, GameID: a.Game, RequestID: reqID, ParentJobID: srcID, Mode: "undo", Phase: "full",
	})
}

func (s *Service) remediationRoutes(m *http.ServeMux) {
	base := "/gm/games/{game}/remediation"
	s.Backend.Handle(m, "POST "+base+"/cohorts/analyze", func(r *http.Request) (any, error) {
		a, err := s.Backend.AuthorizeGM(r, "read")
		if err != nil {
			return nil, err
		}
		var b CohortAnalyzeRequest
		if err := gamebackend.DecodeJSON(r, &b); err != nil {
			return nil, err
		}
		return s.AnalyzeAnomalyCohort(r.Context(), a, b)
	})
	s.Backend.Handle(m, "GET "+base+"/cohorts", func(r *http.Request) (any, error) {
		a, err := s.Backend.AuthorizeGM(r, "read")
		if err != nil {
			return nil, err
		}
		rows, err := s.Backend.QueryRowsGeneric(r.Context(),
			"SELECT id,created_by,source,item_id,window_start,window_end,total_players,tier1_count,tier2_count,tier3_count,summary,created_at FROM remediation_cohorts WHERE game_id=? ORDER BY created_at DESC,id DESC LIMIT 50",
			a.Game,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"cohorts": rows}, nil
	})
	s.Backend.Handle(m, "POST "+base+"/dry-run", func(r *http.Request) (any, error) {
		a, err := s.Backend.AuthorizeGM(r, "read")
		if err != nil {
			return nil, err
		}
		var b RemediationBatchRequest
		if err := gamebackend.DecodeJSON(r, &b); err != nil {
			return nil, err
		}
		return s.DryRunRemediation(r.Context(), a.Game, b)
	})
	s.Backend.Handle(m, "GET "+base+"/jobs", func(r *http.Request) (any, error) {
		a, err := s.Backend.AuthorizeGM(r, "read")
		if err != nil {
			return nil, err
		}
		rows, err := s.Backend.QueryRowsGeneric(r.Context(),
			"SELECT id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,succeeded_players,skipped_players,failed_players,dry_run_summary,actions_dsl,last_error,created_at,updated_at FROM remediation_jobs WHERE game_id=? ORDER BY created_at DESC,id DESC LIMIT 50",
			a.Game,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"jobs": rows}, nil
	})
	s.Backend.Handle(m, "GET "+base+"/jobs/{job}", s.handleGetRemediationJob)
	s.Backend.Handle(m, "POST "+base+"/jobs/{job}/continue", s.handleContinueCanaryJob)
	s.Backend.Handle(m, "POST "+base+"/jobs/{job}/undo-request", s.handleCreateUndoRequest)
}

func (s *Service) handleGetRemediationJob(r *http.Request) (any, error) {
	a, err := s.Backend.AuthorizeGM(r, "read")
	if err != nil {
		return nil, err
	}
	jobID := r.PathValue("job")
	jobs, err := s.Backend.QueryRowsGeneric(r.Context(),
		"SELECT id,request_id,cohort_id,parent_job_id,mode,risk_level,canary_size,canary_passed,state,total_players,succeeded_players,skipped_players,failed_players,dry_run_summary,actions_dsl,last_error,created_at,updated_at FROM remediation_jobs WHERE game_id=? AND id=?",
		a.Game, jobID,
	)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, gamebackend.Bad(404, "remediation_job_not_found")
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n >= 1 && n <= 500 {
			limit = n
		}
	}
	items, err := s.Backend.QueryRowsGeneric(r.Context(),
		"SELECT id,player_id,idempotency_key,phase,status,before_snapshot,after_snapshot,detail,created_at FROM remediation_item_logs WHERE game_id=? AND job_id=? ORDER BY id ASC LIMIT ?",
		a.Game, jobID, limit,
	)
	if err != nil {
		return nil, err
	}
	return map[string]any{"job": jobs[0], "items": items}, nil
}

func (s *Service) handleContinueCanaryJob(r *http.Request) (any, error) {
	a, err := s.Backend.AuthorizeGM(r, "approve")
	if err != nil {
		return nil, err
	}
	var b struct {
		Reason string `json:"reason"`
	}
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(b.Reason)
	if len(reason) < 3 || len(reason) > 256 {
		return nil, gamebackend.Bad(400, "reason_required")
	}
	jobID := r.PathValue("job")
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		var requestID, cohortID, state string
		var canarySize int
		var canaryPassed bool
		var actionsRaw []byte
		if err := tx.QueryRowContext(r.Context(),
			"SELECT request_id,cohort_id,state,canary_size,canary_passed,actions_dsl FROM remediation_jobs WHERE game_id=? AND id=? FOR UPDATE",
			a.Game, jobID,
		).Scan(&requestID, &cohortID, &state, &canarySize, &canaryPassed, &actionsRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return gamebackend.Bad(404, "remediation_job_not_found")
			}
			return err
		}
		if state != "canary_paused" || !canaryPassed {
			return gamebackend.Bad(409, "remediation_job_not_canary_paused")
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
			JobID: jobID, GameID: a.Game, RequestID: requestID, CohortID: cohortID,
			Mode: "remediation", Phase: "full", Players: players, Actions: reqPayload.Actions, CanarySize: canarySize,
		}); err != nil {
			return err
		}
		return s.Backend.Audit(r, tx, a, "remediation_canary_promoted", reason, map[string]any{"job_id": jobID, "request_id": requestID})
	})
	if err == nil {
		s.Backend.WakeOutbox()
	}
	return map[string]any{"ok": true, "job_id": jobID}, err
}

func (s *Service) handleCreateUndoRequest(r *http.Request) (any, error) {
	a, err := s.Backend.AuthorizeGM(r, "write")
	if err != nil {
		return nil, err
	}
	var b struct {
		RequestID string `json:"request_id"`
		Reason    string `json:"reason"`
	}
	if err := gamebackend.DecodeJSON(r, &b); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(b.Reason)
	if len(reason) < 3 || len(reason) > 256 {
		return nil, gamebackend.Bad(400, "reason_required")
	}
	reqID := strings.TrimSpace(b.RequestID)
	if reqID == "" {
		reqID = "undo-" + gamebackend.RandomHex()[:16]
	}
	payload, _ := json.Marshal(RemediationUndoRequest{SourceJobID: r.PathValue("job")})
	createdID, err := s.Backend.CreateGMRequest(r.Context(), a, reqID, "remediation_undo", reason, payload)
	if err != nil {
		return nil, err
	}
	return map[string]any{"request_id": createdID, "kind": "remediation_undo", "state": "pending"}, nil
}

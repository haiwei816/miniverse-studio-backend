package aiops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"miniverse/backend/internal/aigateway"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/mcp"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type mcpGMKey struct{}

func withMCPGM(ctx context.Context, gm gamebackend.GM) context.Context {
	return context.WithValue(ctx, mcpGMKey{}, gm)
}

func mcpGMFromCtx(ctx context.Context) (gamebackend.GM, bool) {
	gm, ok := ctx.Value(mcpGMKey{}).(gamebackend.GM)
	return gm, ok && gm.ID != ""
}

func sanitizeAIReason(prefix, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 3 {
		return "", gamebackend.Bad(400, "reason_required")
	}
	if !strings.HasPrefix(trimmed, prefix) {
		trimmed = prefix + " " + trimmed
	}
	if len(trimmed) <= 250 {
		return trimmed, nil
	}
	limit := 250
	for limit > 0 && !utf8.ValidString(trimmed[:limit]) {
		limit--
	}
	return trimmed[:limit], nil
}

func (s *Service) newMCPServer() *mcp.Server {
	srv := mcp.NewServer("miniverse-ops-mcp", "1.0.0", func(ctx context.Context, tool mcp.ToolSpec) bool {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return false
		}
		if tool.ReadOnly {
			return true
		}
		// Only admin and operator may propose pending changes; reviewer and support cannot.
		return gm.Role == "admin" || gm.Role == "operator"
	})
	srv.SetResourceFilter(func(ctx context.Context, res mcp.ResourceSpec) bool {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return false
		}
		if res.URI == "miniverse://health/snapshot" {
			return gm.Role == "admin"
		}
		return true
	})
	srv.SetErrorSanitizer(func(err error) string {
		var p gamebackend.Problem
		if errors.As(err, &p) {
			return p.Code
		}
		return "internal_error"
	})
	s.registerReadMCPTools(srv)
	s.registerRemediationMCPTools(srv)
	s.registerWriteMCPTools(srv)
	s.registerMCPResources(srv)
	return srv
}

func (s *Service) registerReadMCPTools(srv *mcp.Server) {
	srv.RegisterTool(mcp.ToolSpec{
		Name:        "inspect_realtime_rooms",
		Description: "查询实时联机网关与房间调度节点（Real-Time Runtime）的实例状态（Running/Draining/Shutdown）、活跃房间数、当前 Tick 与 WS 延迟指标。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"game_id": map[string]any{"type": "string", "description": "可选，按游戏 ID 过滤活跃房间"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID string `json:"game_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if strings.TrimSpace(b.GameID) != "" {
			if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
				return nil, err
			}
			if s.Realtime == nil {
				return map[string]any{"enabled": false, "rooms": []any{}, "instances": []any{}}, nil
			}
			snap := s.Realtime.InspectRealtime(ctx, strings.TrimSpace(b.GameID))
			if gm.Role == "admin" {
				return snap, nil
			}
			return sanitizeRealtimeSnapshotForNonAdmin(snap), nil
		}
		if s.Realtime == nil {
			return map[string]any{"enabled": false, "rooms": []any{}, "instances": []any{}}, nil
		}
		snap := s.Realtime.InspectRealtime(ctx, "")
		if gm.Role == "admin" {
			return snap, nil
		}
		rows, err := s.Backend.QueryRowsGeneric(ctx, "SELECT game_id FROM gm_access WHERE admin_id=?", gm.ID)
		if err != nil {
			return nil, err
		}
		allowed := make(map[string]bool, len(rows))
		for _, row := range rows {
			if gid := strings.TrimSpace(fmt.Sprint(row["game_id"])); gid != "" {
				allowed[gid] = true
			}
		}
		if len(allowed) == 0 {
			return nil, gamebackend.Bad(403, "game_forbidden")
		}
		filtered := make([]any, 0)
		switch rooms := snap["rooms"].(type) {
		case []map[string]any:
			for _, rm := range rooms {
				if gid, _ := rm["game_id"].(string); allowed[gid] {
					filtered = append(filtered, rm)
				}
			}
		case []any:
			for _, item := range rooms {
				if rm, ok := item.(map[string]any); ok {
					if gid, _ := rm["game_id"].(string); allowed[gid] {
						filtered = append(filtered, rm)
					}
				}
			}
		}
		out := sanitizeRealtimeSnapshotForNonAdmin(snap)
		out["rooms"] = filtered
		return out, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "inspect_service_health",
		Description: "检查 API、MySQL 数据库连接池、迁移版本、近 5 分钟请求/错误率/P95 延迟、死锁重试、限流与 C++ RuleCore 实时连通性。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"game_id": map[string]any{"type": "string", "description": "可选，指定游戏 ID 时顺带核验当前账号对该游戏的访问权限"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID string `json:"game_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if strings.TrimSpace(b.GameID) != "" {
			if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
				return nil, err
			}
		}
		if gm.Role != "admin" {
			return nil, gamebackend.Bad(403, "admin_required_for_global_health")
		}
		return s.Backend.InspectServiceHealth(ctx), nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "diagnose_player",
		Description: "按 game_id 和 player_id 聚合查询玩家档案、云存档、活动进度、发奖流水、邮箱状态、背包库存、近期行为事件、排行榜成绩、回放记录与近期异常日志。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "player_id"},
			"properties": map[string]any{
				"game_id":   map[string]any{"type": "string"},
				"player_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID   string `json:"game_id"`
			PlayerID string `json:"player_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.PlayerID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		return s.Backend.PlayerDiagnostics(ctx, b.GameID, b.PlayerID)
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "query_ops_logs",
		Description: "按游戏、玩家、request_id、错误码或分类检索运行期业务异常日志（ops_events）。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id":    map[string]any{"type": "string"},
				"player_id":  map[string]any{"type": "string"},
				"request_id": map[string]any{"type": "string"},
				"error_code": map[string]any{"type": "string"},
				"category":   map[string]any{"type": "string"},
				"since":      map[string]any{"type": "integer"},
				"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID    string `json:"game_id"`
			PlayerID  string `json:"player_id"`
			RequestID string `json:"request_id"`
			ErrorCode string `json:"error_code"`
			Category  string `json:"category"`
			Since     int64  `json:"since"`
			Limit     int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		limit := b.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		events, err := s.Backend.QueryOpsEvents(ctx, b.GameID, b.PlayerID, b.RequestID, b.ErrorCode, b.Category, b.Since, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": events, "count": len(events)}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "trace_request",
		Description: "根据 X-Request-ID 横向关联指定游戏下的异常事件（ops_events）与 GM 操作审计记录（audits）。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "request_id"},
			"properties": map[string]any{
				"game_id":    map[string]any{"type": "string"},
				"request_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID    string `json:"game_id"`
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.RequestID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		return s.Backend.TraceRequestByID(ctx, b.GameID, b.RequestID)
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "explain_reward_issue",
		Description: "专项排查“玩家反馈完成活动/任务未收到道具奖励”的根因，串联活动开放时间窗、事件上报、进度、发奖流水、邮件过期/领取/删除与库存入账。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "player_id"},
			"properties": map[string]any{
				"game_id":     map[string]any{"type": "string"},
				"player_id":   map[string]any{"type": "string"},
				"activity_id": map[string]any{"type": "string", "description": "可选，不传则检查该游戏所有活动"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID     string `json:"game_id"`
			PlayerID   string `json:"player_id"`
			ActivityID string `json:"activity_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.PlayerID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		return s.explainRewardIssue(ctx, b.GameID, b.PlayerID, b.ActivityID)
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "query_telemetry_summary",
		Description: "按游戏、客户端版本与时间窗查询 Steam/SDK 行为埋点汇总、DAU 与对局退局率漏斗（match_start/match_end）。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id":        map[string]any{"type": "string"},
				"client_version": map[string]any{"type": "string"},
				"since":          map[string]any{"type": "integer"},
				"until":          map[string]any{"type": "integer"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID        string `json:"game_id"`
			ClientVersion string `json:"client_version"`
			Since         int64  `json:"since"`
			Until         int64  `json:"until"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		since := b.Since
		if since <= 0 {
			since = now - 7*86400
		}
		until := b.Until
		if until <= 0 {
			until = now + 60
		}
		if s.Telemetry == nil {
			return map[string]any{"enabled": false, "game_id": strings.TrimSpace(b.GameID)}, nil
		}
		return s.Telemetry.TelemetryOverview(ctx, strings.TrimSpace(b.GameID), strings.TrimSpace(b.ClientVersion), since, until)
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "list_player_feedback",
		Description: "按游戏、分类（bug/balance/suggestion/other）、状态与客户端版本检索玩家内嵌反馈列表。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id":        map[string]any{"type": "string"},
				"category":       map[string]any{"type": "string"},
				"status":         map[string]any{"type": "string"},
				"client_version": map[string]any{"type": "string"},
				"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID        string `json:"game_id"`
			Category      string `json:"category"`
			Status        string `json:"status"`
			ClientVersion string `json:"client_version"`
			Limit         int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		limit := b.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		if s.Telemetry == nil {
			return map[string]any{"enabled": false, "game_id": strings.TrimSpace(b.GameID), "items": []any{}, "count": 0}, nil
		}
		items, err := s.Telemetry.ListPlayerFeedback(
			ctx,
			strings.TrimSpace(b.GameID),
			strings.TrimSpace(b.Category),
			strings.TrimSpace(b.Status),
			strings.TrimSpace(b.ClientVersion),
			limit,
			0,
		)
		if err != nil {
			return nil, err
		}
		return map[string]any{"game_id": strings.TrimSpace(b.GameID), "items": items, "count": len(items)}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "query_audit_trail",
		Description: "查询指定游戏的近期 GM 审计日志与审批工单状态。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id": map[string]any{"type": "string"},
				"action":  map[string]any{"type": "string"},
				"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID string `json:"game_id"`
			Action string `json:"action"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		limit := b.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		auditQuery := "SELECT id,admin_id,action,reason,details,created_at FROM audits WHERE game_id=?"
		auditArgs := []any{b.GameID}
		if b.Action != "" {
			auditQuery += " AND action=?"
			auditArgs = append(auditArgs, b.Action)
		}
		auditQuery += " ORDER BY id DESC LIMIT ?"
		auditArgs = append(auditArgs, limit)
		audits, err := s.Backend.QueryRowsGeneric(ctx, auditQuery, auditArgs...)
		if err != nil {
			return nil, err
		}
		reqs, err := s.Backend.QueryRowsGeneric(ctx, "SELECT id,kind,creator,COALESCE(reviewer,'') AS reviewer,state,reason,created_at FROM gm_requests WHERE game_id=? ORDER BY created_at DESC,id LIMIT ?", b.GameID, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"audits": audits, "requests": reqs}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "inspect_mq_and_jobs",
		Description: "查询 Transactional Outbox 事件积压/死信(DLQ)状态与大批量发奖任务(batch_grant_jobs)执行进度。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID string `json:"game_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		outboxStats, err := s.Backend.QueryRowsGeneric(ctx, "SELECT status,COUNT(*) AS cnt FROM outbox_events WHERE partition_key=? GROUP BY status", b.GameID)
		if err != nil {
			return nil, err
		}
		jobs, err := s.Backend.QueryRowsGeneric(ctx, "SELECT id,request_id,item,amount,total_players,succeeded_players,failed_players,state,last_error,created_at FROM batch_grant_jobs WHERE game_id=? ORDER BY created_at DESC LIMIT 20", b.GameID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"outbox_stats": outboxStats, "batch_jobs": jobs}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "search_runbook",
		Description: "渐进式检索运维 Runbook 知识库分块（BM25/关键词重排），按需返回最相关的 Top-K 排障指引以节省上下文 Token。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"query"},
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"top_k": map[string]any{"type": "integer", "minimum": 1, "maximum": 5},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		if _, ok := mcpGMFromCtx(ctx); !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			Query string `json:"query"`
			TopK  int    `json:"top_k"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.Query) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if b.TopK <= 0 || b.TopK > 5 {
			b.TopK = 2
		}
		return map[string]any{"chunks": searchRunbookChunks(b.Query, b.TopK)}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "inspect_player_summary",
		Description: "轻量级渐进式玩家摘要：仅返回玩家名称、未领/过期邮件计数与最近 3 条异常错误码，避免直接调用全量 diagnose_player 导致上下文膨胀。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "player_id"},
			"properties": map[string]any{
				"game_id":   map[string]any{"type": "string"},
				"player_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID   string `json:"game_id"`
			PlayerID string `json:"player_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.PlayerID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		var name string
		if err := s.Backend.DBHandle().QueryRowContext(ctx, "SELECT name FROM profiles WHERE game_id=? AND player_id=?", b.GameID, b.PlayerID).Scan(&name); err != nil {
			return nil, gamebackend.Bad(404, "player_not_found")
		}
		var unclaimed, expired int64
		now := time.Now().Unix()
		_ = s.Backend.DBHandle().QueryRowContext(ctx, "SELECT COALESCE(SUM(claimed=FALSE AND expires_at>?),0),COALESCE(SUM(claimed=FALSE AND expires_at<=?),0) FROM mail WHERE game_id=? AND player_id=?", now, now, b.GameID, b.PlayerID).Scan(&unclaimed, &expired)
		opsEvents, _ := s.Backend.QueryOpsEvents(ctx, b.GameID, b.PlayerID, "", "", "", 0, 3)
		return map[string]any{
			"game_id": b.GameID, "player_id": b.PlayerID, "name": name,
			"unclaimed_mails": unclaimed, "expired_mails": expired, "recent_ops_events": opsEvents,
		}, nil
	})
}

func (s *Service) registerRemediationMCPTools(srv *mcp.Server) {
	remediationActionSchema := map[string]any{
		"type":     "object",
		"required": []string{"type"},
		"properties": map[string]any{
			"type":             map[string]any{"type": "string", "enum": []string{"inventory_clawback", "mail_revoke", "save_rollback", "reward_grant"}},
			"item":             map[string]any{"type": "string"},
			"amount":           map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000},
			"conflict_policy":  map[string]any{"type": "string", "enum": []string{"strict", "clamp_zero", "allow_debt"}},
			"grant_key_prefix": map[string]any{"type": "string"},
			"window_start":     map[string]any{"type": "integer"},
			"window_end":       map[string]any{"type": "integer"},
			"slot":             map[string]any{"type": "string"},
			"target_revision":  map[string]any{"type": "integer", "minimum": 1},
			"rollback_steps":   map[string]any{"type": "integer", "minimum": 1},
		},
	}

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "analyze_anomaly_cohort",
		Description: "只读群体影响评估：根据 CSV 玩家列表或 item_id + 时间窗口扫描流水与榜单，自动按 Tier 1(未消费)/Tier 2(已消费)/Tier 3(已进榜外溢) 分层统计并生成 cohort_id。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id"},
			"properties": map[string]any{
				"game_id":      map[string]any{"type": "string"},
				"csv_text":     map[string]any{"type": "string", "description": "可选：异常玩家 CSV 文本（每行首列为 player_id）"},
				"item_id":      map[string]any{"type": "string", "description": "可选：按道具 ID 扫描 grants/inventory_ledger"},
				"window_start": map[string]any{"type": "integer"},
				"window_end":   map[string]any{"type": "integer"},
				"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 5000},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID      string `json:"game_id"`
			CSVText     string `json:"csv_text"`
			ItemID      string `json:"item_id"`
			WindowStart int64  `json:"window_start"`
			WindowEnd   int64  `json:"window_end"`
			Limit       int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read")
		if err != nil {
			return nil, err
		}
		return s.AnalyzeAnomalyCohort(ctx, authGM, CohortAnalyzeRequest{
			CSVText: b.CSVText, ItemID: b.ItemID, WindowStart: b.WindowStart, WindowEnd: b.WindowEnd, Limit: b.Limit,
		})
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "dry_run_remediation",
		Description: "只读修复试跑（Dry-Run Diff）：针对 cohort_id 或玩家列表模拟执行修复 DSL，返回直接成功/扣至0或记欠债/人工复核统计及逐玩家改前改后预览，不修改数据库。",
		ReadOnly:    true,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "actions"},
			"properties": map[string]any{
				"game_id":   map[string]any{"type": "string"},
				"cohort_id": map[string]any{"type": "string"},
				"players":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"tiers":     map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 1, "maximum": 3}},
				"actions":   map[string]any{"type": "array", "minItems": 1, "maxItems": 10, "items": remediationActionSchema},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID   string              `json:"game_id"`
			CohortID string              `json:"cohort_id"`
			Players  []string            `json:"players"`
			Tiers    []int               `json:"tiers"`
			Actions  []RemediationAction `json:"actions"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		if _, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "read"); err != nil {
			return nil, err
		}
		return s.DryRunRemediation(ctx, b.GameID, RemediationBatchRequest{
			CohortID: b.CohortID, Players: b.Players, Tiers: b.Tiers, Actions: b.Actions,
		})
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "propose_remediation_batch",
		Description: "受控写操作：基于已核实的 cohort_id（或带 checksum 的 CSV 列表）与 Dry-Run 预览，创建 state=pending 的批量修复工单（remediation_batch），须经人类 reviewer 批准后方可通过 Outbox 异步执行。",
		ReadOnly:    false,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "actions", "reason"},
			"properties": map[string]any{
				"game_id":      map[string]any{"type": "string"},
				"cohort_id":    map[string]any{"type": "string"},
				"csv_checksum": map[string]any{"type": "string"},
				"players":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"tiers":        map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 1, "maximum": 3}},
				"actions":      map[string]any{"type": "array", "minItems": 1, "maxItems": 10, "items": remediationActionSchema},
				"canary_size":  map[string]any{"type": "integer", "minimum": 0, "maximum": 500},
				"dry_run_summary": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"total_players": map[string]any{"type": "integer", "minimum": 1},
						"summary_text":  map[string]any{"type": "string"},
					},
				},
				"reason":     map[string]any{"type": "string", "minLength": 3, "maxLength": 240},
				"request_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID        string                    `json:"game_id"`
			CohortID      string                    `json:"cohort_id"`
			CSVChecksum   string                    `json:"csv_checksum"`
			Players       []string                  `json:"players"`
			Tiers         []int                     `json:"tiers"`
			Actions       []RemediationAction       `json:"actions"`
			CanarySize    int                       `json:"canary_size"`
			DryRunSummary *RemediationDryRunSummary `json:"dry_run_summary"`
			Reason        string                    `json:"reason"`
			RequestID     string                    `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "write")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(b.CohortID) == "" && (strings.TrimSpace(b.CSVChecksum) == "" || len(b.Players) == 0) {
			return nil, gamebackend.Bad(400, "cohort_grounding_required")
		}
		if b.DryRunSummary == nil || b.DryRunSummary.TotalPlayers <= 0 {
			return nil, gamebackend.Bad(400, "dry_run_required")
		}
		if ok, reason := aigateway.CheckToolPolicy("propose_remediation_batch", args); !ok {
			return nil, gamebackend.Bad(400, reason)
		}
		reason, err := sanitizeAIReason("[AI-MCP]", b.Reason)
		if err != nil {
			return nil, err
		}
		reqObj := RemediationBatchRequest{
			CohortID: strings.TrimSpace(b.CohortID), CSVChecksum: strings.TrimSpace(b.CSVChecksum),
			Players: b.Players, Tiers: b.Tiers, Actions: b.Actions, CanarySize: b.CanarySize,
		}
		dryRun, err := s.DryRunRemediation(ctx, b.GameID, reqObj)
		if err != nil {
			return nil, err
		}
		if dryRun.Summary.RiskLevel == "high" && reqObj.CanarySize < 1 {
			reqObj.CanarySize = dryRun.Summary.RecommendedCanary
		}
		reqObj.DryRunSummary = &dryRun.Summary
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "mcp-rem-" + gamebackend.RandomHex()[:16]
		}
		payload, _ := json.Marshal(reqObj)
		createdID, err := s.Backend.CreateGMRequest(ctx, authGM, reqID, "remediation_batch", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"request_id": createdID, "kind": "remediation_batch", "state": "pending", "creator": authGM.ID,
			"requires_human_approval": true, "risk_level": dryRun.Summary.RiskLevel,
			"canary_size": reqObj.CanarySize, "dry_run_summary": dryRun.Summary,
		}, nil
	})
}

func (s *Service) registerWriteMCPTools(srv *mcp.Server) {
	srv.RegisterTool(mcp.ToolSpec{
		Name:        "propose_reward_compensation",
		Description: "受控写操作：为单个玩家创建一笔状态为 pending 的道具补发审批单（必须由另一位人类 reviewer 审核批准后才会发奖，AI 无权直接发奖或自审）。",
		ReadOnly:    false,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "player_id", "item", "amount", "reason"},
			"properties": map[string]any{
				"game_id":    map[string]any{"type": "string"},
				"player_id":  map[string]any{"type": "string"},
				"item":       map[string]any{"type": "string"},
				"amount":     map[string]any{"type": "integer", "minimum": 1, "maximum": aigateway.MaxAIRecordRewardAmount},
				"reason":     map[string]any{"type": "string", "minLength": 3, "maxLength": 240},
				"request_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID    string `json:"game_id"`
			PlayerID  string `json:"player_id"`
			Item      string `json:"item"`
			Amount    int64  `json:"amount"`
			Reason    string `json:"reason"`
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.PlayerID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "write")
		if err != nil {
			return nil, err
		}
		if ok, reason := aigateway.CheckToolPolicy("propose_reward_compensation", args); !ok {
			return nil, gamebackend.Bad(400, reason)
		}
		reason, err := sanitizeAIReason("[AI-MCP]", b.Reason)
		if err != nil {
			return nil, err
		}
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "mcp-rw-" + gamebackend.RandomHex()[:16]
		}
		payload, _ := json.Marshal(gamebackend.RewardRequest{Players: []string{b.PlayerID}, Item: b.Item, Amount: b.Amount})
		createdID, err := s.Backend.CreateGMRequest(ctx, authGM, reqID, "reward", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"request_id": createdID, "kind": "reward", "state": "pending",
			"creator": authGM.ID, "requires_human_approval": true,
		}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "propose_activity_stop",
		Description: "受控写操作：创建一笔状态为 pending 的“停用异常活动”审批单，必须经人类 reviewer 批准后生效。",
		ReadOnly:    false,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "activity_id", "reason"},
			"properties": map[string]any{
				"game_id":     map[string]any{"type": "string"},
				"activity_id": map[string]any{"type": "string"},
				"reason":      map[string]any{"type": "string", "minLength": 3, "maxLength": 240},
				"request_id":  map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID     string `json:"game_id"`
			ActivityID string `json:"activity_id"`
			Reason     string `json:"reason"`
			RequestID  string `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.ActivityID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "write")
		if err != nil {
			return nil, err
		}
		reason, err := sanitizeAIReason("[AI-MCP]", b.Reason)
		if err != nil {
			return nil, err
		}
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "mcp-stop-" + gamebackend.RandomHex()[:16]
		}
		payload, _ := json.Marshal(gamebackend.ActivityStopRequest{ActivityID: b.ActivityID})
		createdID, err := s.Backend.CreateGMRequest(ctx, authGM, reqID, "activity_stop", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"request_id": createdID, "kind": "activity_stop", "state": "pending",
			"creator": authGM.ID, "requires_human_approval": true,
		}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "propose_player_freeze",
		Description: "受控写操作：创建一笔状态为 pending 的“封禁/冻结异常玩家”审批单，必须经人类 reviewer 批准后生效。",
		ReadOnly:    false,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "player_id", "reason"},
			"properties": map[string]any{
				"game_id":    map[string]any{"type": "string"},
				"player_id":  map[string]any{"type": "string"},
				"reason":     map[string]any{"type": "string", "minLength": 3, "maxLength": 240},
				"expires_at": map[string]any{"type": "integer"},
				"request_id": map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID    string `json:"game_id"`
			PlayerID  string `json:"player_id"`
			Reason    string `json:"reason"`
			ExpiresAt *int64 `json:"expires_at"`
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.PlayerID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "write")
		if err != nil {
			return nil, err
		}
		if ok, reason := aigateway.CheckToolPolicy("propose_player_freeze", args); !ok {
			return nil, gamebackend.Bad(400, reason)
		}
		reason, err := sanitizeAIReason("[AI-MCP]", b.Reason)
		if err != nil {
			return nil, err
		}
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "mcp-ban-" + gamebackend.RandomHex()[:16]
		}
		payload, _ := json.Marshal(gamebackend.PlayerBanRequest{PlayerID: b.PlayerID, Reason: reason, ExpiresAt: b.ExpiresAt})
		createdID, err := s.Backend.CreateGMRequest(ctx, authGM, reqID, "player_ban", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"request_id": createdID, "kind": "player_ban", "state": "pending",
			"creator": authGM.ID, "requires_human_approval": true,
		}, nil
	})

	srv.RegisterTool(mcp.ToolSpec{
		Name:        "propose_instance_drain",
		Description: "受控写操作：创建一笔状态为 pending 的“摘流实时房服实例（Draining）”审批单，停止分配新房间并等待运行中房间自然结算，必须经人类 reviewer 批准后生效。",
		ReadOnly:    false,
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"game_id", "instance_id", "reason"},
			"properties": map[string]any{
				"game_id":     map[string]any{"type": "string"},
				"instance_id": map[string]any{"type": "string"},
				"reason":      map[string]any{"type": "string", "minLength": 3, "maxLength": 240},
				"request_id":  map[string]any{"type": "string"},
			},
		},
	}, func(ctx context.Context, args json.RawMessage) (any, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return nil, gamebackend.Bad(401, "gm_unauthorized")
		}
		var b struct {
			GameID     string `json:"game_id"`
			InstanceID string `json:"instance_id"`
			Reason     string `json:"reason"`
			RequestID  string `json:"request_id"`
		}
		if err := json.Unmarshal(args, &b); err != nil || strings.TrimSpace(b.GameID) == "" || strings.TrimSpace(b.InstanceID) == "" {
			return nil, gamebackend.Bad(400, "invalid_arguments")
		}
		authGM, err := s.Backend.AuthorizeGMGame(ctx, gm, b.GameID, "write")
		if err != nil {
			return nil, err
		}
		if ok, reason := aigateway.CheckToolPolicy("propose_instance_drain", args); !ok {
			return nil, gamebackend.Bad(400, reason)
		}
		instID := strings.TrimSpace(b.InstanceID)
		if s.Realtime != nil {
			snap := s.Realtime.InspectRealtime(ctx, "")
			known := false
			if selfID, _ := snap["instance_id"].(string); selfID != "" && selfID == instID {
				known = true
			}
			if !known {
				if rawInsts, hasList := snap["instances"]; hasList {
					if instJSON, mErr := json.Marshal(rawInsts); mErr == nil {
						var insts []struct {
							InstanceID string `json:"instance_id"`
						}
						if json.Unmarshal(instJSON, &insts) == nil {
							for _, inst := range insts {
								if inst.InstanceID == instID {
									known = true
									break
								}
							}
						}
					}
					if !known {
						return nil, gamebackend.Bad(404, "realtime_instance_not_found")
					}
				}
			}
		}
		reason, err := sanitizeAIReason("[AI-MCP]", b.Reason)
		if err != nil {
			return nil, err
		}
		reqID := strings.TrimSpace(b.RequestID)
		if reqID == "" {
			reqID = "mcp-drain-" + gamebackend.RandomHex()[:16]
		}
		payload, _ := json.Marshal(map[string]string{
			"instance_id": instID,
			"reason":      reason,
		})
		createdID, err := s.Backend.CreateGMRequest(ctx, authGM, reqID, "instance_drain", reason, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"request_id": createdID, "kind": "instance_drain", "state": "pending",
			"creator": authGM.ID, "requires_human_approval": true,
		}, nil
	})
}

func (s *Service) registerMCPResources(srv *mcp.Server) {
	srv.RegisterResource(mcp.ResourceSpec{
		URI: "miniverse://health/snapshot", Name: "Service Health Snapshot",
		Description: "当前进程健康度、数据库连接池、迁移版本、延迟分位数及 RuleCore 状态快照。",
		MimeType:    "application/json",
	}, func(ctx context.Context) (string, error) {
		raw, err := json.MarshalIndent(s.Backend.InspectServiceHealth(ctx), "", "  ")
		return string(raw), err
	})
	srv.RegisterResource(mcp.ResourceSpec{
		URI: "miniverse://ops/runbook", Name: "MiniVerse Ops Troubleshooting Runbook",
		Description: "MiniVerse 多游戏服务端标准排障指南、常见错误码与受控审批说明。",
		MimeType:    "text/markdown",
	}, func(_ context.Context) (string, error) {
		return opsRunbookMarkdown, nil
	})
	srv.RegisterResource(mcp.ResourceSpec{
		URI: "miniverse://ops/games", Name: "Authorized Games List",
		Description: "当前 GM 账号拥有访问权限的游戏列表。",
		MimeType:    "application/json",
	}, func(ctx context.Context) (string, error) {
		gm, ok := mcpGMFromCtx(ctx)
		if !ok {
			return "", gamebackend.Bad(401, "gm_unauthorized")
		}
		rows, err := s.Backend.QueryRowsGeneric(ctx, "SELECT g.id AS game_id,g.name,g.config_version FROM games g JOIN gm_access a ON a.game_id=g.id WHERE a.admin_id=? AND g.active=TRUE ORDER BY g.id", gm.ID)
		if err != nil {
			return "", err
		}
		raw, err := json.MarshalIndent(rows, "", "  ")
		return string(raw), err
	})
}

func (s *Service) mcpRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /gm/mcp", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		r = r.WithContext(ctx)

		tel := s.Backend.TelemetryRecorder()
		if !s.Backend.AllowRequest(s.Backend.ClientIP(r), time.Now()) {
			if tel != nil {
				tel.RecordRateLimit()
				tel.RecordRequest("POST /gm/mcp", r.Method, 429, time.Since(start))
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate_limited"})
			return
		}
		gm, err := s.Backend.GMSession(r)
		if err != nil {
			status, code := 401, "gm_unauthorized"
			var p gamebackend.Problem
			if errors.As(err, &p) {
				status, code = p.Status, p.Code
			}
			if tel != nil {
				tel.RecordRequest("POST /gm/mcp", r.Method, status, time.Since(start))
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil || len(body) > 1<<20 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_mcp_request"})
			return
		}
		resp, hasResp := s.newMCPServer().HandleRequest(withMCPGM(r.Context(), gm), body)
		if tel != nil {
			tel.RecordRequest("POST /gm/mcp", r.Method, 200, time.Since(start))
		}
		if !hasResp {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(resp)
	})
}

func sanitizeRealtimeSnapshotForNonAdmin(snap map[string]any) map[string]any {
	out := make(map[string]any, len(snap))
	for k, v := range snap {
		out[k] = v
	}
	rawInsts, ok := snap["instances"]
	if !ok || rawInsts == nil {
		return out
	}
	b, err := json.Marshal(rawInsts)
	if err != nil {
		delete(out, "instances")
		return out
	}
	var instMaps []map[string]any
	if err := json.Unmarshal(b, &instMaps); err != nil {
		delete(out, "instances")
		return out
	}
	for _, im := range instMaps {
		delete(im, "internal_url")
	}
	out["instances"] = instMaps
	return out
}

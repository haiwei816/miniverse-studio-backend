package aiops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"strings"
	"time"
)

const opsRunbookMarkdown = `# MiniVerse Ops Troubleshooting Runbook

## 1. 常见错误码与排障顺序
- **rulecore_unavailable (503)**: Go 到 C++20 RuleCore gRPC 服务超时或不可达。先调用 inspect_service_health 检查 rulecore_reachable 与 rulecore_errors，再查 query_ops_logs。普通云存档与活动不依赖 RuleCore。
- **revision_conflict (409)**: 玩家多端并发或离线旧存档覆盖。使用 diagnose_player 对比 saves.revision 与 save_history_recent，引导客户端拉取云端版本后解决冲突。
- **mail_expired (410) / 奖励未到账**: 使用 explain_reward_issue 依次核对活动时间窗（UTC）、client_allowed、事件去重、activity_progress、grants、mail 状态（未领/已过期/未领先删/已领入账）。
- **rate_limited (429) / auth_rate_limited (429)**: 单 IP 或账号触发频控（普通 600/min，登录 30/min）。通过 query_ops_logs 按 IP/接口统计突增来源。
- **transaction_busy (503)**: MySQL 死锁/锁超时重试耗尽，结合 telemetry.deadlock_retries 与近期并发写热点分析。
- **rulecore_circuit_open (503)**: RuleCore 连续失败触发三态熔断器快速失败保护，等待 3 秒冷却后自动进入 Half-Open 探测恢复。
- **outbox_dlq / batch_grant_jobs**: 大批量发奖由 Transactional Outbox + Kafka 异步分批执行，失败超限转入 DLQ，可通过 inspect_mq_and_jobs 核查。
- **activity_not_open (409)**: 道具绑定了 required_activity_id，但目标活动未启用或未到开放时间窗；消耗被事前门禁拦截并自动记入 ops_events(category=item_activity_gate)。
- **线上误发/道具提前流出修复**: 先用 analyze_anomaly_cohort 按 CSV 或道具流水圈定波及人群与 Tier1/2/3 分层，再用 dry_run_remediation 生成改前/改后 Diff，最后通过 propose_remediation_batch 提交 pending 工单（高风险强制灰度 Canary，支持基于快照一键 Undo）。

## 2. 受控运维护栏
- AI / MCP 仅允许执行只读诊断工具，或生成 state=pending 的审批草案（propose_reward_compensation / propose_activity_stop / propose_player_freeze / propose_remediation_batch）。
- 任何写操作必须由另一位具备 approve 权限的管理员（reviewer / admin）核对证据后人工批准。
`

func searchRunbookChunks(query string, topK int) []map[string]any {
	type chunk struct {
		id    string
		title string
		body  string
	}
	chunks := []chunk{
		{id: "rulecore_unavailable", title: "rulecore_unavailable / rulecore_circuit_open (503)", body: "Go 到 C++20 RuleCore gRPC 服务超时、不可达或触发三态熔断器。调用 inspect_service_health 核查 rulecore_reachable 与 rulecore_circuit_opens，普通云存档与活动不受影响。"},
		{id: "revision_conflict", title: "revision_conflict (409)", body: "玩家多端并发或离线旧存档覆盖。使用 inspect_player_summary 或 diagnose_player 对比 saves.revision，引导客户端拉取云端版本解决冲突。"},
		{id: "reward_mail_expired", title: "mail_expired (410) / 奖励未到账", body: "使用 explain_reward_issue 依次核对活动时间窗（UTC）、client_allowed、事件去重、activity_progress、grants 与 mail 状态（未领/已过期/已领入账）。"},
		{id: "rate_limited", title: "rate_limited (429) / 限流采样", body: "触发单机或 Redis 两级限流（普通 600/min，登录 30/min）。系统采用 429 突发采样与异步微批写入 ops_events 保护 MySQL 连接池。"},
		{id: "outbox_dlq", title: "outbox / batch_grant_jobs 异步发奖", body: "大批量或全服补偿通过 Outbox + Kafka 异步分批执行。使用 inspect_mq_and_jobs 检查 outbox_events 待投递/DLQ 计数及 batch_grant_jobs 进度。"},
		{id: "hitl_guardrails", title: "AI 四钩子护栏与双人审批", body: "AI Gateway 在 LLMInput/ToolPreInvoke/ToolPostInvoke/LLMOutput 执行 PII 脱敏、Schema 校验、单笔额度限制（<=10000）与 Groundedness 校验，写操作仅生成 pending 工单。"},
		{id: "item_activity_gate", title: "activity_not_open (409) / 道具-活动前置门禁", body: "items.required_activity_id 绑定活动后，/inventory/consume 在目标活动未启用或未到时间窗时返回 409 activity_not_open；策划侧可通过 /planner/preflight 拦截提前投放冲突。"},
		{id: "remediation_workbench", title: "AI 受控批量修复工作台 (analyze_anomaly_cohort / dry_run_remediation / propose_remediation_batch)", body: "先调用 analyze_anomaly_cohort 对 CSV 或道具流水做 Tier1/2/3 分层评估，再调用 dry_run_remediation 试跑 Diff，最后用 propose_remediation_batch 提交 pending 审批单（支持欠债扣减、灰度 Canary 与基于快照的一键 Undo）。"},
	}
	qLower := strings.ToLower(query)
	terms := strings.Fields(strings.NewReplacer(",", " ", "，", " ", ":", " ", "_", " ").Replace(qLower))
	type scored struct {
		c     chunk
		score int
	}
	var ranked []scored
	for _, c := range chunks {
		hay := strings.ToLower(c.id + " " + c.title + " " + c.body)
		sc := 0
		if strings.Contains(hay, qLower) {
			sc += 5
		}
		for _, t := range terms {
			if len(t) >= 2 && strings.Contains(hay, t) {
				sc += 2
			}
		}
		ranked = append(ranked, scored{c: c, score: sc})
	}
	for i := 0; i < len(ranked); i++ {
		for j := i + 1; j < len(ranked); j++ {
			if ranked[j].score > ranked[i].score {
				ranked[i], ranked[j] = ranked[j], ranked[i]
			}
		}
	}
	out := make([]map[string]any, 0, min(topK, len(ranked)))
	for i := 0; i < len(ranked) && i < topK; i++ {
		out = append(out, map[string]any{
			"chunk_id": ranked[i].c.id,
			"title":    ranked[i].c.title,
			"score":    ranked[i].score,
			"content":  ranked[i].c.body,
		})
	}
	return out
}

func (s *Service) explainRewardIssue(ctx context.Context, game, player, activityID string) (map[string]any, error) {
	db := s.Backend.DBHandle()
	var profileName string
	if err := db.QueryRowContext(ctx, "SELECT name FROM profiles WHERE game_id=? AND player_id=?", game, player).Scan(&profileName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return map[string]any{
				"game_id": game, "player_id": player, "profile_found": false,
				"findings":      []string{"player_profile_missing"},
				"likely_causes": []string{"该玩家在当前游戏尚无档案，请核对 player_id 或确认其是否首次登录。"},
			}, nil
		}
		return nil, err
	}

	acts, err := loadActivitiesForExplain(ctx, db, game, activityID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	progressList, findings, causes, err := evaluateActivityProgress(ctx, db, game, player, acts, now)
	if err != nil {
		return nil, err
	}
	mails, err := s.Backend.QueryRowsGeneric(ctx,
		"SELECT m.id,m.title,m.claimed,COALESCE(st.deleted_at,0)>0 AS deleted,m.expires_at,g.business_key,g.item,g.amount FROM mail m JOIN grants g ON g.id=m.grant_id LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? ORDER BY g.created_at DESC,m.id LIMIT 20",
		game, player,
	)
	if err != nil {
		return nil, err
	}
	mailSummary := summarizeExplainMails(mails, now.Unix(), &findings, &causes)
	inv, err := s.Backend.QueryRowsGeneric(ctx, "SELECT item,amount FROM inventory WHERE game_id=? AND player_id=? ORDER BY item", game, player)
	if err != nil {
		return nil, err
	}
	ledger, err := s.Backend.QueryRowsGeneric(ctx, "SELECT id,item,delta,balance,reason,business_key,created_at FROM inventory_ledger WHERE game_id=? AND player_id=? ORDER BY id DESC LIMIT 10", game, player)
	if err != nil {
		return nil, err
	}
	opsEvents, err := s.Backend.QueryOpsEvents(ctx, game, player, "", "", "", 0, 10)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"game_id": game, "player_id": player, "profile_name": profileName,
		"activities": progressList, "mail_summary": mailSummary, "mails": mails,
		"inventory": inv, "inventory_ledger": ledger, "recent_ops_events": opsEvents,
		"findings": findings, "likely_causes": causes,
	}, nil
}

type explainActRow struct {
	cfg    gamebackend.Activity
	active bool
}

func loadActivitiesForExplain(ctx context.Context, db *sql.DB, game, activityID string) ([]explainActRow, error) {
	actQuery := "SELECT id,version,config,active FROM activities WHERE game_id=?"
	actArgs := []any{game}
	if trimmed := strings.TrimSpace(activityID); trimmed != "" {
		actQuery += " AND id=?"
		actArgs = append(actArgs, trimmed)
	}
	rows, err := db.QueryContext(ctx, actQuery+" ORDER BY id", actArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var acts []explainActRow
	for rows.Next() {
		var id string
		var version int
		var raw []byte
		var active bool
		if err = rows.Scan(&id, &version, &raw, &active); err != nil {
			return nil, err
		}
		cfg, _ := gamebackend.ReadActivity(raw)
		if cfg.ID == "" {
			cfg.ID = id
		}
		if cfg.Version == 0 {
			cfg.Version = version
		}
		acts = append(acts, explainActRow{cfg: cfg, active: active})
	}
	return acts, rows.Err()
}

func evaluateActivityProgress(ctx context.Context, db *sql.DB, game, player string, acts []explainActRow, now time.Time) ([]map[string]any, []string, []string, error) {
	nowUnix := now.Unix()
	findings, causes := []string{}, []string{}
	if len(acts) == 0 {
		findings = append(findings, "no_matching_activity")
		causes = append(causes, "游戏中没有匹配的运营活动配置。")
	}
	progressList := []map[string]any{}
	for _, a := range acts {
		bucket := "all"
		if a.cfg.Kind == "daily" || a.cfg.Kind == "signin" {
			bucket = now.UTC().Format("2006-01-02")
		}
		var prog, evtCount int64
		if err := db.QueryRowContext(ctx, "SELECT progress FROM activity_progress WHERE game_id=? AND player_id=? AND activity_id=? AND version=? AND bucket=?", game, player, a.cfg.ID, a.cfg.Version, bucket).Scan(&prog); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, err
		}
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events WHERE game_id=? AND player_id=? AND event_type=?", game, player, a.cfg.Event).Scan(&evtCount); err != nil {
			return nil, nil, nil, err
		}
		inWindow := nowUnix >= a.cfg.Starts && nowUnix < a.cfg.Ends
		progressList = append(progressList, map[string]any{
			"activity_id": a.cfg.ID, "version": a.cfg.Version, "kind": a.cfg.Kind, "event_type": a.cfg.Event,
			"bucket": bucket, "active": a.active, "in_time_window": inWindow, "client_allowed": a.cfg.ClientAllowed,
			"progress": prog, "target": a.cfg.Target, "matching_events": evtCount, "reward_item": a.cfg.Item, "reward_amount": a.cfg.Amount,
		})
		switch {
		case !a.active:
			findings = append(findings, "activity_inactive:"+a.cfg.ID)
			causes = append(causes, fmt.Sprintf("活动 %s 当前处于停用状态（active=false）。", a.cfg.ID))
		case !inWindow:
			findings = append(findings, "activity_outside_window:"+a.cfg.ID)
			causes = append(causes, fmt.Sprintf("活动 %s 不在当前服务端 UTC 开放时间窗内。", a.cfg.ID))
		case !a.cfg.ClientAllowed:
			findings = append(findings, "client_events_blocked:"+a.cfg.ID)
			causes = append(causes, fmt.Sprintf("活动 %s 未允许客户端事件推进（client_allowed=false）。", a.cfg.ID))
		case prog < a.cfg.Target:
			findings = append(findings, "incomplete_progress:"+a.cfg.ID)
			causes = append(causes, fmt.Sprintf("活动 %s 当前周期(%s)进度未达标（%d/%d），请确认事件上报或去重情况。", a.cfg.ID, bucket, prog, a.cfg.Target))
		default:
			key := fmt.Sprintf("activity:%s:%d:%s", a.cfg.ID, a.cfg.Version, bucket)
			var grantID string
			if err := db.QueryRowContext(ctx, "SELECT id FROM grants WHERE game_id=? AND player_id=? AND business_key=?", game, player, key).Scan(&grantID); errors.Is(err, sql.ErrNoRows) {
				findings = append(findings, "grant_missing_after_completion:"+a.cfg.ID)
				causes = append(causes, fmt.Sprintf("活动 %s 进度已达标（%d/%d）但未查到发奖流水(%s)。", a.cfg.ID, prog, a.cfg.Target, key))
			} else if err != nil {
				return nil, nil, nil, err
			}
		}
	}
	return progressList, findings, causes, nil
}

func summarizeExplainMails(mails []map[string]any, nowUnix int64, findings, causes *[]string) map[string]int {
	unclaimedActive, expiredMails, claimedMails := 0, 0, 0
	for _, m := range mails {
		claimed, _ := m["claimed"].(int64)
		if cb, ok := m["claimed"].(bool); ok && cb {
			claimed = 1
		}
		deleted, _ := m["deleted"].(int64)
		exp, _ := m["expires_at"].(int64)
		if claimed == 1 {
			claimedMails++
		} else if exp > 0 && exp <= nowUnix {
			expiredMails++
		} else if deleted == 0 {
			unclaimedActive++
		}
	}
	if unclaimedActive > 0 {
		*findings = append(*findings, "reward_mail_unclaimed")
		*causes = append(*causes, fmt.Sprintf("玩家邮箱中有 %d 封未过期且未领取的奖励邮件，道具需点击领取后才会进入背包库存。", unclaimedActive))
	}
	if expiredMails > 0 {
		*findings = append(*findings, "reward_mail_expired")
		*causes = append(*causes, fmt.Sprintf("玩家有 %d 封已过期的未领奖励邮件，无法再直接领取，可结合工单评估补发。", expiredMails))
	}
	if unclaimedActive == 0 && expiredMails == 0 && claimedMails > 0 {
		*findings = append(*findings, "reward_already_claimed")
		*causes = append(*causes, fmt.Sprintf("已有 %d 封奖励邮件被领取，请核对库存与账本流水（inventory_ledger）确认具体变动。", claimedMails))
	}
	return map[string]int{"total": len(mails), "unclaimed_active": unclaimedActive, "expired_unclaimed": expiredMails, "claimed": claimedMails}
}

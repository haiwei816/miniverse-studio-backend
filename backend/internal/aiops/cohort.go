package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"miniverse/backend/internal/gamebackend"
	"strings"
	"time"
)

func (s *Service) AnalyzeAnomalyCohort(ctx context.Context, gm gamebackend.GM, req CohortAnalyzeRequest) (CohortReport, error) {
	now := time.Now().Unix()
	winEnd := req.WindowEnd
	if winEnd <= 0 {
		winEnd = now
	}
	winStart := max(int64(0), req.WindowStart)
	if winEnd < winStart {
		return CohortReport{}, gamebackend.Bad(400, "invalid_time_window")
	}
	limit := req.Limit
	if limit <= 0 || limit > 5000 {
		limit = 500
	}

	itemID := strings.TrimSpace(req.ItemID)
	csvPlayers, csvChecksum := ParseCohortCSV(req.CSVText)
	if len(csvPlayers) == 0 && itemID == "" {
		return CohortReport{}, gamebackend.Bad(400, "cohort_input_required")
	}

	source, candidates, err := s.discoverCohortCandidates(ctx, gm.Game, itemID, csvPlayers, winStart, winEnd, limit)
	if err != nil {
		return CohortReport{}, err
	}

	db := s.Backend.DBHandle()
	members := make([]CohortMember, 0, len(candidates))
	var t1, t2, t3 int
	for _, pid := range candidates {
		m, err := classifyCohortPlayer(ctx, db, gm.Game, pid, itemID, winStart, winEnd)
		if err != nil {
			return CohortReport{}, err
		}
		switch m.Tier {
		case 1:
			t1++
		case 2:
			t2++
		case 3:
			t3++
		}
		members = append(members, m)
	}

	recs := buildCohortRecommendations(t1, t2, t3)
	cohortID := "coh-" + gamebackend.RandomHex()[:16]
	if err := persistCohort(ctx, db, cohortID, gm, source, itemID, csvChecksum, winStart, winEnd, t1, t2, t3, recs, members, now); err != nil {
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

func (s *Service) discoverCohortCandidates(ctx context.Context, gameID, itemID string, csvPlayers []string, winStart, winEnd int64, limit int) (string, []string, error) {
	if len(csvPlayers) > 0 {
		valid, err := s.Backend.FilterExistingProfiles(ctx, gameID, csvPlayers)
		return "csv_import", valid, err
	}
	db := s.Backend.DBHandle()
	seen := make(map[string]struct{})
	var candidates []string
	queries := []string{
		"SELECT DISTINCT player_id FROM grants WHERE game_id=? AND item=? AND created_at>=? AND created_at<=? ORDER BY player_id LIMIT ?",
		"SELECT DISTINCT player_id FROM inventory_ledger WHERE game_id=? AND item=? AND created_at>=? AND created_at<=? ORDER BY player_id LIMIT ?",
	}
	for _, q := range queries {
		rows, err := db.QueryContext(ctx, q, gameID, itemID, winStart, winEnd, limit)
		if err != nil {
			return "", nil, err
		}
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				rows.Close()
				return "", nil, err
			}
			if _, ok := seen[pid]; !ok && len(candidates) < limit {
				seen[pid] = struct{}{}
				candidates = append(candidates, pid)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", nil, err
		}
	}
	return "ledger_scan", candidates, nil
}

func classifyCohortPlayer(ctx context.Context, db *sql.DB, gameID, pid, itemID string, winStart, winEnd int64) (CohortMember, error) {
	var granted, consumed, curBal int64
	var unclaimedMails, scoreCount int

	scanInt64 := func(query string, dst *int64, args ...any) error {
		err := db.QueryRowContext(ctx, query, args...).Scan(dst)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	}
	scanInt := func(query string, dst *int, args ...any) error {
		err := db.QueryRowContext(ctx, query, args...).Scan(dst)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	}

	if itemID != "" {
		if err := scanInt64("SELECT COALESCE(SUM(amount),0) FROM grants WHERE game_id=? AND player_id=? AND item=? AND created_at>=? AND created_at<=?", &granted, gameID, pid, itemID, winStart, winEnd); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt64("SELECT COALESCE(SUM(-delta),0) FROM inventory_ledger WHERE game_id=? AND player_id=? AND item=? AND delta<0 AND created_at>=? AND created_at<=?", &consumed, gameID, pid, itemID, winStart, winEnd); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt64("SELECT COALESCE(amount,0) FROM inventory WHERE game_id=? AND player_id=? AND item=?", &curBal, gameID, pid, itemID); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt("SELECT COUNT(*) FROM mail m JOIN grants g ON g.id=m.grant_id LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? AND g.item=? AND m.claimed=FALSE AND COALESCE(st.deleted_at,0)=0", &unclaimedMails, gameID, pid, itemID); err != nil {
			return CohortMember{}, err
		}
	} else {
		if err := scanInt64("SELECT COALESCE(SUM(amount),0) FROM grants WHERE game_id=? AND player_id=? AND created_at>=? AND created_at<=?", &granted, gameID, pid, winStart, winEnd); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt64("SELECT COALESCE(SUM(-delta),0) FROM inventory_ledger WHERE game_id=? AND player_id=? AND delta<0 AND created_at>=? AND created_at<=?", &consumed, gameID, pid, winStart, winEnd); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt64("SELECT COALESCE(SUM(amount),0) FROM inventory WHERE game_id=? AND player_id=?", &curBal, gameID, pid); err != nil {
			return CohortMember{}, err
		}
		if err := scanInt("SELECT COUNT(*) FROM mail m LEFT JOIN mail_states st ON st.mail_id=m.id WHERE m.game_id=? AND m.player_id=? AND m.claimed=FALSE AND COALESCE(st.deleted_at,0)=0", &unclaimedMails, gameID, pid); err != nil {
			return CohortMember{}, err
		}
	}
	if err := scanInt("SELECT COUNT(*) FROM scores WHERE game_id=? AND player_id=? AND reached_at>=?", &scoreCount, gameID, pid, winStart); err != nil {
		return CohortMember{}, err
	}

	hasSpillover := scoreCount > 0
	tier, label, route := ClassifyCohortMember(hasSpillover, consumed > 0)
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
	return CohortMember{
		PlayerID: pid, Tier: tier, TierLabel: label, GrantedAmount: granted,
		ConsumedAmount: consumed, CurrentBalance: curBal, UnclaimedMails: unclaimedMails,
		HasSpillover: hasSpillover, Evidence: ev, RecommendedRoute: route,
	}, nil
}

func buildCohortRecommendations(t1, t2, t3 int) []string {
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
	return recs
}

func persistCohort(ctx context.Context, db *sql.DB, cohortID string, gm gamebackend.GM, source, itemID, csvChecksum string, winStart, winEnd int64, t1, t2, t3 int, recs []string, members []CohortMember, now int64) error {
	summaryRaw, _ := json.Marshal(map[string]any{
		"csv_checksum":        csvChecksum,
		"recommended_actions": recs,
	})
	membersRaw, _ := json.Marshal(members)
	if len(members) == 0 {
		membersRaw = []byte("[]")
	}
	_, err := db.ExecContext(ctx,
		"INSERT INTO remediation_cohorts(id,game_id,created_by,source,item_id,window_start,window_end,total_players,tier1_count,tier2_count,tier3_count,summary,members,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		cohortID, gm.Game, gm.ID, source, itemID, winStart, winEnd, len(members), t1, t2, t3, summaryRaw, membersRaw, now,
	)
	return err
}

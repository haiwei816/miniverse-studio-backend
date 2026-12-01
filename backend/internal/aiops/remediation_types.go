package aiops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"miniverse/backend/internal/gamebackend"
	"strings"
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

func ParseCohortCSV(csvText string) ([]string, string) {
	normalized := strings.ReplaceAll(strings.TrimSpace(csvText), "\r\n", "\n")
	if normalized == "" {
		return nil, ""
	}
	sum := sha256.Sum256([]byte(normalized))
	checksum := hex.EncodeToString(sum[:16])

	seen := make(map[string]struct{})
	players := make([]string, 0)
	for _, line := range strings.Split(normalized, "\n") {
		field := extractCSVPlayerField(line)
		if field == "" {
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

func extractCSVPlayerField(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}
	field := line
	if idx := strings.IndexAny(field, ",;\t"); idx >= 0 {
		field = field[:idx]
	}
	field = strings.TrimSpace(strings.Trim(field, `"'`))
	if field == "" || len(field) > 64 {
		return ""
	}
	switch strings.ToLower(field) {
	case "player_id", "playerid", "uid", "id":
		return ""
	}
	return field
}

func ClassifyCohortMember(hasSpillover, hasConsumed bool) (int, string, string) {
	if hasSpillover {
		return 3, "high_spillover", "player_freeze_and_manual_review"
	}
	if hasConsumed {
		return 2, "consumed", "clamp_zero_or_allow_debt_and_save_rollback"
	}
	return 1, "unconsumed", "mail_revoke_and_inventory_clawback"
}

func ComputeRemediationRisk(totalPlayers int, actions []RemediationAction) (string, int) {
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

func ValidateRemediationActions(ctx context.Context, db *sql.DB, gameID string, actions []RemediationAction) error {
	if len(actions) < 1 || len(actions) > 10 {
		return gamebackend.Bad(400, "invalid_remediation_actions")
	}
	checked := map[string]bool{}
	for _, act := range actions {
		if err := validateSingleAction(ctx, db, gameID, act, checked); err != nil {
			return err
		}
	}
	return nil
}

func validateSingleAction(ctx context.Context, db *sql.DB, gameID string, act RemediationAction, checked map[string]bool) error {
	checkItem := func(item string) error {
		item = strings.TrimSpace(item)
		if item == "" || len(item) > 64 {
			return gamebackend.Bad(400, "invalid_remediation_item")
		}
		if checked[item] || db == nil {
			return nil
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM items WHERE game_id=? AND id=?", gameID, item).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return gamebackend.Bad(400, "unknown_item")
		}
		checked[item] = true
		return nil
	}

	switch act.Type {
	case "inventory_clawback":
		if err := checkItem(act.Item); err != nil {
			return err
		}
		if act.Amount < 1 || act.Amount > 1000000 {
			return gamebackend.Bad(400, "invalid_remediation_amount")
		}
		switch act.ConflictPolicy {
		case "", "strict", "clamp_zero", "allow_debt":
		default:
			return gamebackend.Bad(400, "invalid_conflict_policy")
		}
	case "mail_revoke":
		if err := checkItem(act.Item); err != nil {
			return err
		}
		if len(act.GrantKeyPrefix) > 64 {
			return gamebackend.Bad(400, "invalid_remediation_action")
		}
	case "save_rollback":
		if len(strings.TrimSpace(act.Slot)) > 64 {
			return gamebackend.Bad(400, "invalid_slot")
		}
		if act.TargetRevision <= 0 && act.RollbackSteps <= 0 {
			return gamebackend.Bad(400, "invalid_save_rollback")
		}
	case "reward_grant":
		if err := checkItem(act.Item); err != nil {
			return err
		}
		if act.Amount < 1 || act.Amount > 1000000 {
			return gamebackend.Bad(400, "invalid_remediation_amount")
		}
	default:
		return gamebackend.Bad(400, "invalid_remediation_action_type")
	}
	return nil
}

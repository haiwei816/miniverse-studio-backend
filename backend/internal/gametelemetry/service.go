package gametelemetry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"miniverse/backend/internal/gamebackend"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxTelemetryBatchSize  = 50
	maxTelemetryPropsBytes = 4096
	maxFeedbackMetaBytes   = 4096
	maxLiveConfigBytes     = 65536
	feedbackWindowSec      = 600
	feedbackMaxPerWindow   = 3
	maxTelemetryWindowSec  = 90 * 86400
	maxClientTSPastSec     = 30 * 86400
	maxClientTSFutureSec   = 86400
)

var validTelemetryNameRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,64}$`)

type telemetryEventInput struct {
	EventID       string         `json:"event_id,omitempty"`
	SessionID     string         `json:"session_id,omitempty"`
	ClientVersion string         `json:"client_version,omitempty"`
	EventName     string         `json:"event_name"`
	Props         map[string]any `json:"props,omitempty"`
	ClientTS      int64          `json:"client_ts,omitempty"`
}

type telemetryBatchRequest struct {
	BatchID string                `json:"batch_id,omitempty"`
	Events  []telemetryEventInput `json:"events"`
}

type statReportRequest struct {
	Value float64 `json:"value"`
}

type statDefUpsertRequest struct {
	AggMode        string  `json:"agg_mode"`
	MinValue       float64 `json:"min_value"`
	MaxValue       float64 `json:"max_value"`
	MaxDelta       float64 `json:"max_delta"`
	MinIntervalSec int     `json:"min_interval_sec"`
	Description    string  `json:"description"`
	Reason         string  `json:"reason"`
}

type feedbackCreateRequest struct {
	Category      string         `json:"category"`
	ClientVersion string         `json:"client_version,omitempty"`
	Scene         string         `json:"scene,omitempty"`
	Message       string         `json:"message"`
	Meta          map[string]any `json:"meta,omitempty"`
}

type feedbackUpdateRequest struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type liveConfigRecord struct {
	GameID    string         `json:"game_id"`
	Env       string         `json:"env"`
	Version   int64          `json:"version"`
	ETag      string         `json:"etag"`
	Config    map[string]any `json:"config"`
	UpdatedBy string         `json:"updated_by,omitempty"`
	UpdatedAt int64          `json:"updated_at"`
}

type liveConfigUpdateRequest struct {
	Config map[string]any `json:"config"`
	Reason string         `json:"reason"`
}

// Service owns Steam P2P telemetry, game stats, player feedback, and live config.
type Service struct {
	Backend BackendPort
}

func New(backend BackendPort) *Service {
	return &Service{Backend: backend}
}

func (s *Service) Routes(m *http.ServeMux) {
	if s == nil || s.Backend == nil {
		return
	}
	s.Backend.Handle(m, "POST /v1/games/{game}/telemetry/events:batch", s.handleTelemetryBatch)
	s.Backend.Handle(m, "POST /v1/games/{game}/stats/{stat}/report", s.handleStatReport)
	s.Backend.Handle(m, "POST /v1/games/{game}/feedback", s.handleFeedbackSubmit)
	s.Backend.HandleRaw(m, "GET /v1/games/{game}/live-config", s.handlePlayerLiveConfig)

	s.Backend.Handle(m, "GET /gm/games/{game}/telemetry/overview", s.handleGMTelemetryOverview)
	s.Backend.Handle(m, "GET /gm/games/{game}/stats", s.handleGMStatsList)
	s.Backend.Handle(m, "PUT /gm/games/{game}/stats/{stat}", s.handleGMStatUpsert)
	s.Backend.HandleRaw(m, "GET /gm/games/{game}/feedback", s.handleGMFeedbackListOrCSV)
	s.Backend.Handle(m, "PATCH /gm/games/{game}/feedback/{id}", s.handleGMFeedbackUpdate)
	s.Backend.Handle(m, "GET /gm/games/{game}/live-config", s.handleGMLiveConfigGet)
	s.Backend.Handle(m, "PUT /gm/games/{game}/live-config", s.handleGMLiveConfigPut)
}

func (s *Service) handleTelemetryBatch(r *http.Request) (any, error) {
	gameID, playerID, err := s.Backend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	var req telemetryBatchRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	if len(req.Events) == 0 || len(req.Events) > maxTelemetryBatchSize {
		return nil, gamebackend.Bad(400, "invalid_batch_size")
	}
	batchID := strings.TrimSpace(req.BatchID)
	if len(batchID) > 64 {
		return nil, gamebackend.Bad(400, "invalid_batch_id")
	}

	type preparedEvent struct {
		id        string
		sessionID string
		version   string
		name      string
		propsJSON []byte
		clientTS  int64
	}
	now := time.Now().Unix()
	prepared := make([]preparedEvent, 0, len(req.Events))
	for _, ev := range req.Events {
		name := strings.TrimSpace(ev.EventName)
		if !validTelemetryNameRe.MatchString(name) {
			return nil, gamebackend.Bad(400, "invalid_event_name")
		}
		ver := strings.TrimSpace(ev.ClientVersion)
		if len(ver) > 32 {
			return nil, gamebackend.Bad(400, "invalid_client_version")
		}
		sess := strings.TrimSpace(ev.SessionID)
		if len(sess) > 64 {
			return nil, gamebackend.Bad(400, "invalid_session_id")
		}
		if ev.ClientTS != 0 && (ev.ClientTS < now-maxClientTSPastSec || ev.ClientTS > now+maxClientTSFutureSec) {
			return nil, gamebackend.Bad(400, "invalid_client_ts")
		}
		props := ev.Props
		if props == nil {
			props = map[string]any{}
		}
		rawProps, err := json.Marshal(props)
		if err != nil || len(rawProps) > maxTelemetryPropsBytes {
			return nil, gamebackend.Bad(400, "props_too_large")
		}
		evID := strings.TrimSpace(ev.EventID)
		if evID == "" {
			evID = gamebackend.RandomHex()
		} else if len(evID) > 64 {
			return nil, gamebackend.Bad(400, "invalid_event_id")
		}
		prepared = append(prepared, preparedEvent{
			id:        evID,
			sessionID: sess,
			version:   ver,
			name:      name,
			propsJSON: rawProps,
			clientTS:  ev.ClientTS,
		})
	}

	deduped := false
	inserted := 0
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		if batchID != "" {
			res, err := tx.ExecContext(
				r.Context(),
				"INSERT IGNORE INTO telemetry_batches(game_id,player_id,batch_id,created_at) VALUES(?,?,?,?)",
				gameID, playerID, batchID, now,
			)
			if err != nil {
				return err
			}
			aff, _ := res.RowsAffected()
			if aff == 0 {
				deduped = true
				return nil
			}
		}
		for _, ev := range prepared {
			res, err := tx.ExecContext(
				r.Context(),
				"INSERT IGNORE INTO telemetry_events(id,game_id,player_id,session_id,client_version,event_name,props_json,client_ts,created_at) VALUES(?,?,?,?,?,?,?,?,?)",
				ev.id, gameID, playerID, ev.sessionID, ev.version, ev.name, ev.propsJSON, ev.clientTS, now,
			)
			if err != nil {
				return err
			}
			aff, _ := res.RowsAffected()
			inserted += int(aff)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accepted":  inserted,
		"duplicate": deduped,
	}, nil
}

func (s *Service) handleStatReport(r *http.Request) (any, error) {
	gameID, playerID, err := s.Backend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	statKey := strings.TrimSpace(r.PathValue("stat"))
	if !validTelemetryNameRe.MatchString(statKey) {
		return nil, gamebackend.Bad(400, "invalid_stat_key")
	}
	var req statReportRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	if math.IsNaN(req.Value) || math.IsInf(req.Value, 0) {
		return nil, gamebackend.Bad(400, "stat_out_of_bounds")
	}

	now := time.Now().Unix()
	var nextPlayerVal float64
	var aggMode string
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		var minVal, maxVal, maxDelta float64
		var minInterval int
		err := tx.QueryRowContext(
			r.Context(),
			"SELECT agg_mode,min_value,max_value,max_delta,min_interval_sec FROM game_stat_defs WHERE game_id=? AND stat_key=?",
			gameID, statKey,
		).Scan(&aggMode, &minVal, &maxVal, &maxDelta, &minInterval)
		if errors.Is(err, sql.ErrNoRows) {
			return gamebackend.Bad(404, "stat_not_defined")
		}
		if err != nil {
			return err
		}

		if aggMode == "inc" {
			if req.Value <= 0 || req.Value > maxDelta {
				return gamebackend.Bad(400, "stat_out_of_bounds")
			}
		} else {
			if req.Value < minVal || req.Value > maxVal {
				return gamebackend.Bad(400, "stat_out_of_bounds")
			}
		}

		// Seed row with INSERT IGNORE before FOR UPDATE to eliminate 1062 races / gap-lock deadlocks on concurrent first reports.
		if _, err := tx.ExecContext(
			r.Context(),
			"INSERT IGNORE INTO player_stats(game_id,player_id,stat_key,val,report_count,last_reported_at,updated_at) VALUES(?,?,?,0,0,0,?)",
			gameID, playerID, statKey, now,
		); err != nil {
			return err
		}

		var curVal float64
		var reportCount, lastReported int64
		if err := tx.QueryRowContext(
			r.Context(),
			"SELECT val,report_count,last_reported_at FROM player_stats WHERE game_id=? AND player_id=? AND stat_key=? FOR UPDATE",
			gameID, playerID, statKey,
		).Scan(&curVal, &reportCount, &lastReported); err != nil {
			return err
		}

		isFirst := reportCount == 0
		if !isFirst && minInterval > 0 && now-lastReported < int64(minInterval) {
			return gamebackend.Bad(429, "stat_report_too_frequent")
		}

		var changed bool
		var totalDelta float64
		var sampleDelta int64
		switch aggMode {
		case "inc":
			nextPlayerVal = curVal + req.Value
			changed = true
			totalDelta = req.Value
			sampleDelta = 1
		case "max":
			if isFirst || req.Value > curVal {
				totalDelta = req.Value - curVal
				nextPlayerVal = req.Value
				changed = true
				if isFirst {
					sampleDelta = 1
				}
			} else {
				nextPlayerVal = curVal
			}
		case "min":
			if isFirst || req.Value < curVal {
				totalDelta = req.Value - curVal
				nextPlayerVal = req.Value
				changed = true
				if isFirst {
					sampleDelta = 1
				}
			} else {
				nextPlayerVal = curVal
			}
		case "set":
			nextPlayerVal = req.Value
			totalDelta = req.Value - curVal
			changed = isFirst || nextPlayerVal != curVal
			if isFirst {
				sampleDelta = 1
			}
		default:
			return gamebackend.Bad(400, "invalid_agg_mode")
		}
		if nextPlayerVal < minVal || nextPlayerVal > maxVal {
			return gamebackend.Bad(400, "stat_out_of_bounds")
		}

		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE player_stats SET val=?,report_count=report_count+1,last_reported_at=?,updated_at=? WHERE game_id=? AND player_id=? AND stat_key=?",
			nextPlayerVal, now, now, gameID, playerID, statKey,
		); err != nil {
			return err
		}

		if !changed {
			return nil
		}

		// Single-statement atomic upsert on global_stats: avoids explicit SELECT ... FOR UPDATE roundtrips and first-insert gap-lock deadlocks.
		_, err = tx.ExecContext(
			r.Context(),
			"INSERT INTO global_stats(game_id,stat_key,total_val,max_val,min_val,sample_count,updated_at) VALUES(?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE total_val=total_val+?,max_val=GREATEST(max_val,VALUES(max_val)),min_val=LEAST(min_val,VALUES(min_val)),sample_count=sample_count+?,updated_at=VALUES(updated_at)",
			gameID, statKey, totalDelta, req.Value, req.Value, sampleDelta, now,
			totalDelta, sampleDelta,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"stat_key": statKey,
		"agg_mode": aggMode,
		"value":    nextPlayerVal,
	}, nil
}

func (s *Service) handleFeedbackSubmit(r *http.Request) (any, error) {
	gameID, playerID, err := s.Backend.ScopePlayer(r)
	if err != nil {
		return nil, err
	}
	var req feedbackCreateRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	cat := strings.ToLower(strings.TrimSpace(req.Category))
	switch cat {
	case "bug", "balance", "suggestion", "other":
	default:
		return nil, gamebackend.Bad(400, "invalid_feedback_category")
	}
	msg := strings.TrimSpace(req.Message)
	if len(msg) < 1 || len(msg) > 2000 {
		return nil, gamebackend.Bad(400, "invalid_feedback_message")
	}
	ver := strings.TrimSpace(req.ClientVersion)
	scene := strings.TrimSpace(req.Scene)
	if len(ver) > 32 || len(scene) > 64 {
		return nil, gamebackend.Bad(400, "invalid_feedback_metadata")
	}
	meta := req.Meta
	if meta == nil {
		meta = map[string]any{}
	}
	metaRaw, err := json.Marshal(meta)
	if err != nil || len(metaRaw) > maxFeedbackMetaBytes {
		return nil, gamebackend.Bad(400, "feedback_meta_too_large")
	}

	now := time.Now().Unix()
	id := "fb_" + gamebackend.RandomHex()[:16]
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		var recentCount int
		if err := tx.QueryRowContext(
			r.Context(),
			"SELECT COUNT(*) FROM player_feedback WHERE game_id=? AND player_id=? AND created_at>=? FOR UPDATE",
			gameID, playerID, now-feedbackWindowSec,
		).Scan(&recentCount); err != nil {
			return err
		}
		if recentCount >= feedbackMaxPerWindow {
			return gamebackend.Bad(429, "feedback_rate_limited")
		}
		_, err := tx.ExecContext(
			r.Context(),
			"INSERT INTO player_feedback(id,game_id,player_id,category,client_version,scene,message,meta_json,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,'open',?,?)",
			id, gameID, playerID, cat, ver, scene, msg, metaRaw, now, now,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "status": "open"}, nil
}

func liveConfigCacheKey(gameID, env string) string {
	return "mv:livecfg:" + gameID + ":" + env
}

func (s *Service) loadLiveConfig(ctx context.Context, gameID, env string) (liveConfigRecord, error) {
	if env == "" {
		env = "default"
	}
	rdb := s.Backend.RedisClient()
	if rdb != nil {
		rCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		cached, err := rdb.Get(rCtx, liveConfigCacheKey(gameID, env)).Result()
		cancel()
		if err == nil {
			var rec liveConfigRecord
			if json.Unmarshal([]byte(cached), &rec) == nil {
				return rec, nil
			}
		}
	}

	var rec liveConfigRecord
	var rawPayload []byte
	err := s.Backend.DBHandle().QueryRowContext(
		ctx,
		"SELECT version,etag,payload_json,updated_by,updated_at FROM live_configs WHERE game_id=? AND env=?",
		gameID, env,
	).Scan(&rec.Version, &rec.ETag, &rawPayload, &rec.UpdatedBy, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		rec = liveConfigRecord{
			GameID:  gameID,
			Env:     env,
			Version: 0,
			ETag:    "v0-" + gameID + "-" + env,
			Config:  map[string]any{},
		}
	} else if err != nil {
		return liveConfigRecord{}, err
	} else {
		rec.GameID = gameID
		rec.Env = env
		if err := json.Unmarshal(rawPayload, &rec.Config); err != nil || rec.Config == nil {
			rec.Config = map[string]any{}
		}
	}

	if rdb != nil {
		if encoded, err := json.Marshal(rec); err == nil {
			rCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
			_ = rdb.Set(rCtx, liveConfigCacheKey(gameID, env), string(encoded), 60*time.Second).Err()
			cancel()
		}
	}
	return rec, nil
}

func etagMatches(ifNoneMatch, etag string) bool {
	if etag == "" || ifNoneMatch == "" {
		return false
	}
	cleanTarget := strings.Trim(strings.TrimPrefix(strings.TrimSpace(etag), "W/"), `"`)
	for _, part := range strings.Split(ifNoneMatch, ",") {
		p := strings.Trim(strings.TrimPrefix(strings.TrimSpace(part), "W/"), `"`)
		if p == "*" || p == cleanTarget {
			return true
		}
	}
	return false
}

func (s *Service) handlePlayerLiveConfig(w http.ResponseWriter, r *http.Request) (int, error) {
	gameID, _, err := s.Backend.ScopePlayer(r)
	if err != nil {
		return 0, err
	}
	rec, err := s.loadLiveConfig(r.Context(), gameID, "default")
	if err != nil {
		return 0, err
	}
	w.Header().Set("ETag", `"`+rec.ETag+`"`)
	w.Header().Set("Cache-Control", "private, max-age=15")
	if etagMatches(r.Header.Get("If-None-Match"), rec.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return http.StatusNotModified, nil
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(rec); err != nil {
		return 0, err
	}
	return http.StatusOK, nil
}

func (s *Service) handleGMTelemetryOverview(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "read")
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	now := time.Now().Unix()
	since := parseInt64Query(q.Get("since"), now-7*86400)
	until := parseInt64Query(q.Get("until"), now+60)
	if until < since {
		return nil, gamebackend.Bad(400, "invalid_time_range")
	}
	if until-since > maxTelemetryWindowSec {
		return nil, gamebackend.Bad(400, "time_range_too_large")
	}
	return s.TelemetryOverview(r.Context(), gm.Game, strings.TrimSpace(q.Get("client_version")), since, until)
}

// TelemetryOverview aggregates DAU, event breakdowns, version distribution, and match abandon-rate funnels.
func (s *Service) TelemetryOverview(ctx context.Context, gameID, clientVersion string, since, until int64) (map[string]any, error) {
	if until <= 0 {
		until = time.Now().Unix() + 60
	}
	if since <= 0 {
		since = until - 7*86400
	}
	if until < since {
		return nil, gamebackend.Bad(400, "invalid_time_range")
	}
	if until-since > maxTelemetryWindowSec {
		return nil, gamebackend.Bad(400, "time_range_too_large")
	}
	where := "game_id=? AND created_at>=? AND created_at<=?"
	args := []any{gameID, since, until}
	if clientVersion != "" {
		where += " AND client_version=?"
		args = append(args, clientVersion)
	}
	db := s.Backend.DBHandle()

	var totalEvents, uniquePlayers int64
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events WHERE "+where,
		args...,
	).Scan(&totalEvents, &uniquePlayers); err != nil {
		return nil, err
	}

	evRows, err := db.QueryContext(
		ctx,
		"SELECT event_name, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events WHERE "+where+" GROUP BY event_name ORDER BY COUNT(*) DESC LIMIT 50",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer evRows.Close()
	eventCounts := make([]map[string]any, 0)
	for evRows.Next() {
		var name string
		var cnt, players int64
		if err := evRows.Scan(&name, &cnt, &players); err != nil {
			return nil, err
		}
		eventCounts = append(eventCounts, map[string]any{
			"event_name":     name,
			"count":          cnt,
			"unique_players": players,
		})
	}
	if err := evRows.Err(); err != nil {
		return nil, err
	}

	verRows, err := db.QueryContext(
		ctx,
		"SELECT client_version, COUNT(*), COUNT(DISTINCT player_id) FROM telemetry_events WHERE "+where+" GROUP BY client_version ORDER BY COUNT(*) DESC LIMIT 20",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer verRows.Close()
	versions := make([]map[string]any, 0)
	for verRows.Next() {
		var ver string
		var cnt, players int64
		if err := verRows.Scan(&ver, &cnt, &players); err != nil {
			return nil, err
		}
		versions = append(versions, map[string]any{
			"client_version": ver,
			"count":          cnt,
			"unique_players": players,
		})
	}
	if err := verRows.Err(); err != nil {
		return nil, err
	}

	// Group by match_id in SQL so paired start/end rows are never split across LIMIT 20000.
	matchRows, err := db.QueryContext(
		ctx,
		"SELECT JSON_UNQUOTE(JSON_EXTRACT(props_json,'$.match_id')) AS match_id, "+
			"MAX(CASE WHEN event_name='match_start' THEN 1 ELSE 0 END) AS has_start, "+
			"MAX(CASE WHEN event_name='match_end' AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(props_json,'$.reason')),'') IN ('','null','completed') THEN 1 ELSE 0 END) AS has_completed, "+
			"MAX(CASE WHEN event_name='match_end' AND JSON_UNQUOTE(JSON_EXTRACT(props_json,'$.reason'))='manual_quit' THEN 1 ELSE 0 END) AS has_manual_quit, "+
			"MAX(CASE WHEN event_name='match_end' AND JSON_UNQUOTE(JSON_EXTRACT(props_json,'$.reason'))='disconnect' THEN 1 ELSE 0 END) AS has_disconnect "+
			"FROM telemetry_events WHERE "+where+" AND event_name IN ('match_start','match_end') "+
			"AND JSON_EXTRACT(props_json,'$.match_id') IS NOT NULL "+
			"AND JSON_UNQUOTE(JSON_EXTRACT(props_json,'$.match_id')) NOT IN ('','null') "+
			"GROUP BY match_id ORDER BY MAX(created_at) DESC LIMIT 20000",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer matchRows.Close()

	var startedCount, completedCount, manualQuitCount, disconnectCount, unmatchedCrashCount int64
	for matchRows.Next() {
		var matchID string
		var hasStart, hasCompleted, hasManualQuit, hasDisconnect int64
		if err := matchRows.Scan(&matchID, &hasStart, &hasCompleted, &hasManualQuit, &hasDisconnect); err != nil {
			return nil, err
		}
		if hasStart == 0 {
			continue
		}
		startedCount++
		switch {
		case hasCompleted == 1:
			completedCount++
		case hasManualQuit == 1:
			manualQuitCount++
		case hasDisconnect == 1:
			disconnectCount++
		default:
			unmatchedCrashCount++
		}
	}
	if err := matchRows.Err(); err != nil {
		return nil, err
	}

	abandonRate := 0.0
	if startedCount > 0 {
		abandonRate = float64(startedCount-completedCount) / float64(startedCount)
	}

	return map[string]any{
		"game_id":        gameID,
		"client_version": clientVersion,
		"since":          since,
		"until":          until,
		"total_events":   totalEvents,
		"unique_players": uniquePlayers,
		"event_counts":   eventCounts,
		"versions":       versions,
		"match_funnel": map[string]any{
			"started_matches":              startedCount,
			"completed_matches":            completedCount,
			"manual_quit_matches":          manualQuitCount,
			"disconnect_matches":           disconnectCount,
			"unmatched_crash_or_force_quit": unmatchedCrashCount,
			"abandon_rate":                 abandonRate,
		},
	}, nil
}

func (s *Service) handleGMStatsList(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "read")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	db := s.Backend.DBHandle()

	defRows, err := db.QueryContext(
		ctx,
		"SELECT stat_key,agg_mode,min_value,max_value,max_delta,min_interval_sec,description,updated_at FROM game_stat_defs WHERE game_id=? ORDER BY stat_key",
		gm.Game,
	)
	if err != nil {
		return nil, err
	}
	defer defRows.Close()
	defs := make([]map[string]any, 0)
	for defRows.Next() {
		var key, mode, desc string
		var minV, maxV, maxD float64
		var minInt int
		var upd int64
		if err := defRows.Scan(&key, &mode, &minV, &maxV, &maxD, &minInt, &desc, &upd); err != nil {
			return nil, err
		}
		defs = append(defs, map[string]any{
			"stat_key":         key,
			"agg_mode":         mode,
			"min_value":        minV,
			"max_value":        maxV,
			"max_delta":        maxD,
			"min_interval_sec": minInt,
			"description":      desc,
			"updated_at":       upd,
		})
	}
	if err := defRows.Err(); err != nil {
		return nil, err
	}

	gRows, err := db.QueryContext(
		ctx,
		"SELECT stat_key,total_val,max_val,min_val,sample_count,updated_at FROM global_stats WHERE game_id=? ORDER BY stat_key",
		gm.Game,
	)
	if err != nil {
		return nil, err
	}
	defer gRows.Close()
	globals := make([]map[string]any, 0)
	for gRows.Next() {
		var key string
		var tot, maxV, minV float64
		var samples, upd int64
		if err := gRows.Scan(&key, &tot, &maxV, &minV, &samples, &upd); err != nil {
			return nil, err
		}
		globals = append(globals, map[string]any{
			"stat_key":     key,
			"total_val":    tot,
			"max_val":      maxV,
			"min_val":      minV,
			"sample_count": samples,
			"updated_at":   upd,
		})
	}
	if err := gRows.Err(); err != nil {
		return nil, err
	}

	return map[string]any{
		"game_id": gm.Game,
		"defs":    defs,
		"globals": globals,
	}, nil
}

func (s *Service) handleGMStatUpsert(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "write")
	if err != nil {
		return nil, err
	}
	statKey := strings.TrimSpace(r.PathValue("stat"))
	if !validTelemetryNameRe.MatchString(statKey) {
		return nil, gamebackend.Bad(400, "invalid_stat_key")
	}
	var req statDefUpsertRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(req.AggMode))
	switch mode {
	case "inc", "max", "min", "set":
	default:
		return nil, gamebackend.Bad(400, "invalid_agg_mode")
	}
	if req.MaxValue < req.MinValue || req.MaxDelta < 0 || req.MinIntervalSec < 0 {
		return nil, gamebackend.Bad(400, "invalid_stat_bounds")
	}
	now := time.Now().Unix()
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			r.Context(),
			"INSERT INTO game_stat_defs(game_id,stat_key,agg_mode,min_value,max_value,max_delta,min_interval_sec,description,updated_at) VALUES(?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE agg_mode=VALUES(agg_mode),min_value=VALUES(min_value),max_value=VALUES(max_value),max_delta=VALUES(max_delta),min_interval_sec=VALUES(min_interval_sec),description=VALUES(description),updated_at=VALUES(updated_at)",
			gm.Game, statKey, mode, req.MinValue, req.MaxValue, req.MaxDelta, req.MinIntervalSec, strings.TrimSpace(req.Description), now,
		); err != nil {
			return err
		}
		return s.Backend.Audit(r, tx, gm, "stat_def_upsert", req.Reason, map[string]any{"stat_key": statKey, "agg_mode": mode})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "stat_key": statKey}, nil
}

// ListPlayerFeedback returns filtered player feedback records for GM views and MCP read tools.
func (s *Service) ListPlayerFeedback(ctx context.Context, gameID, category, status, clientVersion string, limit, offset int) ([]map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where := "game_id=?"
	args := []any{gameID}
	if category != "" {
		where += " AND category=?"
		args = append(args, category)
	}
	if status != "" {
		where += " AND status=?"
		args = append(args, status)
	}
	if clientVersion != "" {
		where += " AND client_version=?"
		args = append(args, clientVersion)
	}
	args = append(args, limit, offset)

	rows, err := s.Backend.DBHandle().QueryContext(
		ctx,
		"SELECT id,player_id,category,client_version,scene,message,meta_json,status,created_at,updated_at FROM player_feedback WHERE "+where+" ORDER BY created_at DESC LIMIT ? OFFSET ?",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id, pid, cat, ver, scene, msg, st string
		var metaRaw []byte
		var createdAt, updatedAt int64
		if err := rows.Scan(&id, &pid, &cat, &ver, &scene, &msg, &metaRaw, &st, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		var meta any
		if len(metaRaw) > 0 {
			_ = json.Unmarshal(metaRaw, &meta)
		}
		out = append(out, map[string]any{
			"id":             id,
			"player_id":      pid,
			"category":       cat,
			"client_version": ver,
			"scene":          scene,
			"message":        msg,
			"meta":           meta,
			"status":         st,
			"created_at":     createdAt,
			"updated_at":     updatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func csvSafeCell(v string) string {
	if v == "" {
		return v
	}
	switch v[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n', '|':
		return "'" + v
	}
	trimmed := strings.TrimLeft(v, " \t\r\n")
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@', '|':
			return "'" + v
		}
	}
	return v
}

func (s *Service) handleGMFeedbackListOrCSV(w http.ResponseWriter, r *http.Request) (int, error) {
	gm, err := s.Backend.GM(r, "read")
	if err != nil {
		return 0, err
	}
	q := r.URL.Query()
	limit := int(parseInt64Query(q.Get("limit"), 50))
	offset := int(parseInt64Query(q.Get("offset"), 0))
	items, err := s.ListPlayerFeedback(
		r.Context(),
		gm.Game,
		strings.TrimSpace(q.Get("category")),
		strings.TrimSpace(q.Get("status")),
		strings.TrimSpace(q.Get("client_version")),
		limit,
		offset,
	)
	if err != nil {
		return 0, err
	}
	if strings.EqualFold(q.Get("format"), "csv") {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-feedback.csv"`, gm.Game))
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"id", "player_id", "category", "status", "client_version", "scene", "message", "created_at"})
		for _, item := range items {
			_ = cw.Write([]string{
				csvSafeCell(fmt.Sprint(item["id"])),
				csvSafeCell(fmt.Sprint(item["player_id"])),
				csvSafeCell(fmt.Sprint(item["category"])),
				csvSafeCell(fmt.Sprint(item["status"])),
				csvSafeCell(fmt.Sprint(item["client_version"])),
				csvSafeCell(fmt.Sprint(item["scene"])),
				csvSafeCell(fmt.Sprint(item["message"])),
				fmt.Sprint(item["created_at"]),
			})
		}
		cw.Flush()
		return http.StatusOK, cw.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"game_id": gm.Game,
		"items":   items,
		"count":   len(items),
	}); err != nil {
		return 0, err
	}
	return http.StatusOK, nil
}

func (s *Service) handleGMFeedbackUpdate(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "write")
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var req feedbackUpdateRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	st := strings.ToLower(strings.TrimSpace(req.Status))
	switch st {
	case "open", "triaged", "resolved":
	default:
		return nil, gamebackend.Bad(400, "invalid_feedback_status")
	}
	now := time.Now().Unix()
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(
			r.Context(),
			"SELECT 1 FROM player_feedback WHERE game_id=? AND id=? FOR UPDATE",
			gm.Game, id,
		).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return gamebackend.Bad(404, "feedback_not_found")
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE player_feedback SET status=?,updated_at=? WHERE game_id=? AND id=?",
			st, now, gm.Game, id,
		); err != nil {
			return err
		}
		return s.Backend.Audit(r, tx, gm, "feedback_status_update", req.Reason, map[string]any{"feedback_id": id, "status": st})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "status": st}, nil
}

func (s *Service) handleGMLiveConfigGet(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "read")
	if err != nil {
		return nil, err
	}
	return s.loadLiveConfig(r.Context(), gm.Game, "default")
}

func (s *Service) handleGMLiveConfigPut(r *http.Request) (any, error) {
	gm, err := s.Backend.GM(r, "write")
	if err != nil {
		return nil, err
	}
	var req liveConfigUpdateRequest
	if err := gamebackend.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	if req.Config == nil {
		return nil, gamebackend.Bad(400, "invalid_live_config")
	}
	payloadRaw, err := json.Marshal(req.Config)
	if err != nil || len(payloadRaw) > maxLiveConfigBytes {
		return nil, gamebackend.Bad(400, "live_config_too_large")
	}

	now := time.Now().Unix()
	var nextVer int64
	var etag string
	err = s.Backend.Transaction(r.Context(), func(tx *sql.Tx) error {
		// Seed placeholder row first so concurrent first writes serialize without gap-lock deadlocks or 1062 errors.
		if _, err := tx.ExecContext(
			r.Context(),
			"INSERT IGNORE INTO live_configs(game_id,env,version,etag,payload_json,updated_by,updated_at) VALUES(?,'default',0,'','{}','',0)",
			gm.Game,
		); err != nil {
			return err
		}
		var curVer int64
		if err := tx.QueryRowContext(
			r.Context(),
			"SELECT version FROM live_configs WHERE game_id=? AND env='default' FOR UPDATE",
			gm.Game,
		).Scan(&curVer); err != nil {
			return err
		}
		nextVer = curVer + 1
		sum := sha256.Sum256(append([]byte(strconv.FormatInt(nextVer, 10)+":"), payloadRaw...))
		etag = fmt.Sprintf("v%d-%s", nextVer, hex.EncodeToString(sum[:8]))
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE live_configs SET version=?,etag=?,payload_json=?,updated_by=?,updated_at=? WHERE game_id=? AND env='default'",
			nextVer, etag, payloadRaw, gm.ID, now, gm.Game,
		); err != nil {
			return err
		}
		return s.Backend.Audit(r, tx, gm, "live_config_update", req.Reason, map[string]any{"version": nextVer, "etag": etag})
	})
	if err != nil {
		return nil, err
	}

	if rdb := s.Backend.RedisClient(); rdb != nil {
		key := liveConfigCacheKey(gm.Game, "default")
		var delErr error
		for attempt := 0; attempt < 2; attempt++ {
			rCtx, cancel := context.WithTimeout(r.Context(), 150*time.Millisecond)
			delErr = rdb.Del(rCtx, key).Err()
			cancel()
			if delErr == nil {
				break
			}
		}
		if delErr != nil {
			slog.Warn("live_config_cache_invalidation_failed", "game_id", gm.Game, "key", key, "error", delErr)
		}
	}

	return liveConfigRecord{
		GameID:    gm.Game,
		Env:       "default",
		Version:   nextVer,
		ETag:      etag,
		Config:    req.Config,
		UpdatedBy: gm.ID,
		UpdatedAt: now,
	}, nil
}

func parseInt64Query(raw string, def int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

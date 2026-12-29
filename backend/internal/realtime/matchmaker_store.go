package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	mqAssignmentPrefix   = "mv:rt:mq:assign:"
	mqPlayerAssignPrefix = "mv:rt:mq:passign:"
	mqQueuePtrPrefix     = "mv:rt:mq:qid:"
	mqRosterPrefix       = "mv:rt:roster:"
	rosterRedisTTL       = 35 * time.Minute
	launchWindowTTL      = 15 * time.Second
)

// -- match_enqueue_v1
var matchEnqueueScript = redis.NewScript(`-- match_enqueue_v1
local cutoff = tonumber(ARGV[2]) - tonumber(ARGV[3])
redis.call("ZREMRANGEBYSCORE", KEYS[1], "-inf", cutoff)
if redis.call("ZCARD", KEYS[1]) == 0 then
	redis.call("DEL", KEYS[2])
end
if redis.call("EXISTS", KEYS[2]) == 0 then
	redis.call("HSET", KEYS[2], "queue_id", ARGV[5], "min_players", ARGV[4], "req", ARGV[6], "created_at", ARGV[2])
end
redis.call("ZADD", KEYS[1], "NX", ARGV[2], ARGV[1])
redis.call("PEXPIRE", KEYS[1], ARGV[3])
redis.call("PEXPIRE", KEYS[2], ARGV[3])
local count = redis.call("ZCARD", KEYS[1])
local reqMin = tonumber(redis.call("HGET", KEYS[2], "min_players") or ARGV[4])
local qid = redis.call("HGET", KEYS[2], "queue_id") or ARGV[5]
if count < reqMin then
	return {"queued", qid, tostring(count), tostring(reqMin)}
end
local popped = redis.call("ZPOPMIN", KEYS[1], reqMin)
local reqJSON = redis.call("HGET", KEYS[2], "req") or ARGV[6]
local players = {}
for i = 1, #popped, 2 do
	table.insert(players, popped[i])
end
redis.call("HSET", KEYS[3], qid, ARGV[2] .. "|" .. table.concat(players, ","))
redis.call("PEXPIRE", KEYS[3], ARGV[7])
local nextQID = ""
if redis.call("ZCARD", KEYS[1]) == 0 then
	redis.call("DEL", KEYS[2])
else
	nextQID = ARGV[5]
	redis.call("HSET", KEYS[2], "queue_id", nextQID)
end
local out = {"matched", qid, reqJSON, nextQID}
for i = 1, #players do
	table.insert(out, players[i])
end
return out
`)

// -- match_rollback_v1
var matchRollbackScript = redis.NewScript(`-- match_rollback_v1
redis.call("HDEL", KEYS[3], ARGV[1])
if redis.call("EXISTS", KEYS[2]) == 0 then
	redis.call("HSET", KEYS[2], "queue_id", ARGV[1], "min_players", ARGV[2], "req", ARGV[3], "created_at", ARGV[4])
end
for i = 6, #ARGV do
	redis.call("ZADD", KEYS[1], "NX", ARGV[4], ARGV[i])
end
redis.call("PEXPIRE", KEYS[1], ARGV[5])
redis.call("PEXPIRE", KEYS[2], ARGV[5])
return 1
`)

type redisQueuePointer struct {
	GameID     string `json:"game_id"`
	Mode       string `json:"mode"`
	MinPlayers int    `json:"min_players"`
	MaxPlayers int    `json:"max_players,omitempty"`
}

type redisAssignmentRecord struct {
	GameID    string                         `json:"game_id"`
	CreatedAt int64                          `json:"created_at"`
	Tickets   map[string]MatchTicketResponse `json:"tickets"`
}

type redisRosterRecord struct {
	GameID      string   `json:"game_id"`
	MatchID     string   `json:"match_id"`
	Mode        string   `json:"mode,omitempty"`
	HostID      string   `json:"host_id,omitempty"`
	MaxPlayers  int      `json:"max_players,omitempty"`
	InstanceID  string   `json:"instance_id"`
	PublicWSURL string   `json:"public_ws_url,omitempty"`
	Roster      []string `json:"roster"`
	Seed        uint32   `json:"seed"`
	MaxTicks    int      `json:"max_ticks"`
}

type redisMatchReqRecord struct {
	GameID           string `json:"game_id"`
	Mode             string `json:"mode,omitempty"`
	MinPlayers       int    `json:"min_players,omitempty"`
	MaxPlayers       int    `json:"max_players,omitempty"`
	MaxTicks         int    `json:"max_ticks,omitempty"`
	Seed             uint32 `json:"seed,omitempty"`
	HostID           string `json:"host_id,omitempty"`
	HostGraceTimeout int64  `json:"host_grace_ns,omitempty"`
}

func encodeRedisMatchReq(req MatchRequest) ([]byte, error) {
	return json.Marshal(redisMatchReqRecord{
		GameID:           req.GameID,
		Mode:             req.Mode,
		MinPlayers:       req.MinPlayers,
		MaxPlayers:       req.MaxPlayers,
		MaxTicks:         req.MaxTicks,
		Seed:             req.Seed,
		HostID:           req.HostID,
		HostGraceTimeout: int64(req.HostGraceTimeout),
	})
}

func decodeRedisMatchReq(raw string, fallback MatchRequest) MatchRequest {
	var rec redisMatchReqRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil || rec.GameID == "" {
		return fallback
	}
	policy := DefaultRewardPolicy(rec.GameID)
	return MatchRequest{
		GameID:           rec.GameID,
		Mode:             rec.Mode,
		MinPlayers:       rec.MinPlayers,
		MaxPlayers:       rec.MaxPlayers,
		MaxTicks:         rec.MaxTicks,
		Seed:             rec.Seed,
		HostID:           rec.HostID,
		HostGraceTimeout: time.Duration(rec.HostGraceTimeout),
		BoardID:          policy.BoardID,
		Season:           policy.Season,
		RewardItem:       policy.RewardItem,
		WinnerReward:     policy.WinnerReward,
	}
}

type enqueueOutcome struct {
	Matched       bool
	QueueID       string
	NextQueueID   string
	QueuedCount   int
	RequiredCount int
	Req           MatchRequest
	Players       []string
}

type redisMatchQueueStore struct {
	rdb *redis.Client
}

func newRedisMatchQueueStore(rdb *redis.Client) *redisMatchQueueStore {
	if rdb == nil {
		return nil
	}
	return &redisMatchQueueStore{rdb: rdb}
}

func mqKeys(qKey string) (zsetKey, metaKey, launchKey string) {
	tag := "{" + qKey + "}"
	return "mv:rt:mq:" + tag + ":zset", "mv:rt:mq:" + tag + ":meta", "mv:rt:mq:" + tag + ":launching"
}

func (s *redisMatchQueueStore) Enqueue(ctx context.Context, qKey string, req MatchRequest, newQueueID string, now time.Time) (enqueueOutcome, error) {
	reqJSON, err := encodeRedisMatchReq(req)
	if err != nil {
		return enqueueOutcome{}, err
	}
	zKey, mKey, lKey := mqKeys(qKey)
	raw, err := matchEnqueueScript.Run(
		ctx, s.rdb,
		[]string{zKey, mKey, lKey},
		req.PlayerID,
		strconv.FormatInt(now.UnixMilli(), 10),
		strconv.FormatInt(queueTTL.Milliseconds(), 10),
		strconv.Itoa(req.MinPlayers),
		newQueueID,
		string(reqJSON),
		strconv.FormatInt(launchWindowTTL.Milliseconds(), 10),
	).Slice()
	if err != nil {
		return enqueueOutcome{}, err
	}
	if len(raw) < 4 {
		return enqueueOutcome{}, errors.New("unexpected_match_enqueue_result")
	}
	kind := fmt.Sprint(raw[0])
	qid := fmt.Sprint(raw[1])
	switch kind {
	case "queued":
		_ = s.rdb.Del(ctx, mqPlayerAssignPrefix+req.GameID+":"+req.PlayerID).Err()
		cnt, _ := strconv.Atoi(fmt.Sprint(raw[2]))
		reqMin, _ := strconv.Atoi(fmt.Sprint(raw[3]))
		return enqueueOutcome{
			Matched:       false,
			QueueID:       qid,
			QueuedCount:   cnt,
			RequiredCount: reqMin,
			Req:           req,
		}, nil
	case "matched":
		storedReq := decodeRedisMatchReq(fmt.Sprint(raw[2]), req)
		nextQID := fmt.Sprint(raw[3])
		players := make([]string, 0, len(raw)-4)
		for _, item := range raw[4:] {
			if pid := fmt.Sprint(item); pid != "" {
				players = append(players, pid)
			}
		}
		return enqueueOutcome{
			Matched:     true,
			QueueID:     qid,
			NextQueueID: nextQID,
			Req:         storedReq,
			Players:     players,
		}, nil
	default:
		return enqueueOutcome{}, errors.New("unknown_match_enqueue_status")
	}
}

func (s *redisMatchQueueStore) Rollback(ctx context.Context, qKey, queueID string, req MatchRequest, players []string, now time.Time) error {
	if len(players) == 0 {
		return nil
	}
	reqJSON, err := encodeRedisMatchReq(req)
	if err != nil {
		return err
	}
	zKey, mKey, lKey := mqKeys(qKey)
	args := make([]any, 0, 5+len(players))
	args = append(args,
		queueID,
		strconv.Itoa(req.MinPlayers),
		string(reqJSON),
		strconv.FormatInt(now.UnixMilli(), 10),
		strconv.FormatInt(queueTTL.Milliseconds(), 10),
	)
	for _, p := range players {
		args = append(args, p)
	}
	rCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return matchRollbackScript.Run(rCtx, s.rdb, []string{zKey, mKey, lKey}, args...).Err()
}

// -- roster_join_v1
var rosterJoinScript = redis.NewScript(`-- roster_join_v1
local raw = redis.call("GET", KEYS[1])
if not raw then
	return {"not_found", ""}
end
local rec = cjson.decode(raw)
if rec["game_id"] ~= ARGV[1] then
	return {"not_found", ""}
end
local roster = rec["roster"] or {}
for i = 1, #roster do
	if roster[i] == ARGV[2] then
		redis.call("PEXPIRE", KEYS[1], tonumber(ARGV[3]))
		return {"ok", raw}
	end
end
local mode = rec["mode"] or "arena-v1"
if mode == "" then
	mode = "arena-v1"
end
if mode ~= "relay-v1" then
	return {"player_not_in_roster", ""}
end
local maxP = tonumber(rec["max_players"] or 4)
if not maxP or maxP <= 0 then
	maxP = 4
end
if #roster >= maxP then
	return {"room_full", ""}
end
table.insert(roster, ARGV[2])
rec["roster"] = roster
local updated = cjson.encode(rec)
redis.call("SET", KEYS[1], updated, "PX", tonumber(ARGV[3]))
return {"ok", updated}
`)

func (s *redisMatchQueueStore) SaveQueuePointer(ctx context.Context, queueID, gameID, mode string, minPlayers, maxPlayers int) error {
	raw, err := json.Marshal(redisQueuePointer{GameID: gameID, Mode: mode, MinPlayers: minPlayers, MaxPlayers: maxPlayers})
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, mqQueuePtrPrefix+queueID, string(raw), queueTTL).Err()
}

func (s *redisMatchQueueStore) SaveAssignment(ctx context.Context, qKey, queueID, gameID string, now time.Time, tickets map[string]MatchTicketResponse) error {
	raw, err := json.Marshal(redisAssignmentRecord{
		GameID:    gameID,
		CreatedAt: now.Unix(),
		Tickets:   tickets,
	})
	if err != nil {
		return err
	}
	assignKey := mqAssignmentPrefix + queueID
	writtenKeys := []string{assignKey}
	if err := s.rdb.Set(ctx, assignKey, string(raw), assignmentTTL).Err(); err != nil {
		return err
	}
	for pid := range tickets {
		pKey := mqPlayerAssignPrefix + gameID + ":" + pid
		if err := s.rdb.Set(ctx, pKey, queueID, assignmentTTL).Err(); err != nil {
			_ = s.rdb.Del(context.Background(), writtenKeys...).Err()
			return err
		}
		writtenKeys = append(writtenKeys, pKey)
	}
	_, _, lKey := mqKeys(qKey)
	if err := s.rdb.HDel(ctx, lKey, queueID).Err(); err != nil {
		_ = s.rdb.Del(context.Background(), writtenKeys...).Err()
		return err
	}
	return nil
}

func (s *redisMatchQueueStore) GetAssignment(ctx context.Context, queueID string) (redisAssignmentRecord, bool, error) {
	val, err := s.rdb.Get(ctx, mqAssignmentPrefix+queueID).Result()
	if errors.Is(err, redis.Nil) {
		return redisAssignmentRecord{}, false, nil
	}
	if err != nil {
		return redisAssignmentRecord{}, false, err
	}
	var rec redisAssignmentRecord
	if err := json.Unmarshal([]byte(val), &rec); err != nil {
		return redisAssignmentRecord{}, false, err
	}
	return rec, true, nil
}

func (s *redisMatchQueueStore) getPlayerAssignment(ctx context.Context, gameID, playerID string) (MatchTicketResponse, bool) {
	qid, err := s.rdb.Get(ctx, mqPlayerAssignPrefix+gameID+":"+playerID).Result()
	if err != nil || qid == "" {
		return MatchTicketResponse{}, false
	}
	rec, ok, err := s.GetAssignment(ctx, qid)
	if err != nil || !ok || rec.GameID != gameID {
		return MatchTicketResponse{}, false
	}
	tkt, found := rec.Tickets[playerID]
	return tkt, found
}

func launchingContainsPlayer(raw string, playerID string, now time.Time) bool {
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 {
		return false
	}
	tsMs, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.UnixMilli()-tsMs > launchWindowTTL.Milliseconds() {
		return false
	}
	for _, p := range strings.Split(parts[1], ",") {
		if p == playerID {
			return true
		}
	}
	return false
}

func (s *redisMatchQueueStore) checkLaunching(ctx context.Context, lKey, queueID, playerID string, minPlayers int, now time.Time) (MatchTicketResponse, bool) {
	if raw, err := s.rdb.HGet(ctx, lKey, queueID).Result(); err == nil {
		if launchingContainsPlayer(raw, playerID, now) {
			return MatchTicketResponse{
				Status:        "matching",
				QueueID:       queueID,
				QueuedCount:   minPlayers,
				RequiredCount: minPlayers,
			}, true
		}
	}
	all, err := s.rdb.HGetAll(ctx, lKey).Result()
	if err != nil {
		return MatchTicketResponse{}, false
	}
	for qid, raw := range all {
		if launchingContainsPlayer(raw, playerID, now) {
			return MatchTicketResponse{
				Status:        "matching",
				QueueID:       qid,
				QueuedCount:   minPlayers,
				RequiredCount: minPlayers,
			}, true
		}
	}
	return MatchTicketResponse{}, false
}

func (s *redisMatchQueueStore) QueueStatus(ctx context.Context, gameID, queueID, playerID string, now time.Time) (MatchTicketResponse, error) {
	matchedOther := false
	rec, ok, aErr := s.GetAssignment(ctx, queueID)
	if aErr != nil {
		return MatchTicketResponse{}, aErr
	}
	if ok {
		if rec.GameID != gameID {
			return MatchTicketResponse{}, ErrQueueNotFound
		}
		if tkt, found := rec.Tickets[playerID]; found {
			return tkt, nil
		}
		matchedOther = true
	}

	ptrRaw, err := s.rdb.Get(ctx, mqQueuePtrPrefix+queueID).Result()
	if errors.Is(err, redis.Nil) {
		if matchedOther {
			if tkt, ok := s.getPlayerAssignment(ctx, gameID, playerID); ok {
				return tkt, nil
			}
			return MatchTicketResponse{}, ErrPlayerNotInMatch
		}
		return MatchTicketResponse{}, ErrQueueNotFound
	}
	if err != nil {
		return MatchTicketResponse{}, err
	}
	var ptr redisQueuePointer
	if err := json.Unmarshal([]byte(ptrRaw), &ptr); err != nil || ptr.GameID != gameID {
		return MatchTicketResponse{}, ErrQueueNotFound
	}

	zKey, mKey, lKey := mqKeys(matchQueueKey(ptr.GameID, ptr.Mode, ptr.MinPlayers, ptr.MaxPlayers))
	if resp, launching := s.checkLaunching(ctx, lKey, queueID, playerID, ptr.MinPlayers, now); launching {
		return resp, nil
	}

	_, zErr := s.rdb.ZScore(ctx, zKey, playerID).Result()
	if zErr == nil {
		activeQID, _ := s.rdb.HGet(ctx, mKey, "queue_id").Result()
		if activeQID == "" {
			activeQID = queueID
		}
		cnt, _ := s.rdb.ZCard(ctx, zKey).Result()
		return MatchTicketResponse{
			Status:        "queued",
			QueueID:       activeQID,
			QueuedCount:   int(cnt),
			RequiredCount: ptr.MinPlayers,
		}, nil
	}
	if !errors.Is(zErr, redis.Nil) {
		return MatchTicketResponse{}, zErr
	}

	// Re-check assignment/launching in case launchRoom finished between checks.
	if rec, ok, aErr := s.GetAssignment(ctx, queueID); aErr == nil && ok && rec.GameID == gameID {
		if tkt, found := rec.Tickets[playerID]; found {
			return tkt, nil
		}
		matchedOther = true
	}
	if tkt, ok := s.getPlayerAssignment(ctx, gameID, playerID); ok {
		return tkt, nil
	}
	if resp, launching := s.checkLaunching(ctx, lKey, queueID, playerID, ptr.MinPlayers, now); launching {
		return resp, nil
	}
	if matchedOther {
		return MatchTicketResponse{}, ErrPlayerNotInMatch
	}
	return MatchTicketResponse{}, ErrPlayerNotInQueue
}

func (s *redisMatchQueueStore) SaveRoster(ctx context.Context, roomID string, meta *roomRoster) error {
	if meta == nil {
		return nil
	}
	raw, err := json.Marshal(redisRosterRecord{
		GameID:      meta.gameID,
		MatchID:     meta.matchID,
		Mode:        meta.mode,
		HostID:      meta.hostID,
		MaxPlayers:  meta.maxPlayers,
		InstanceID:  meta.instanceID,
		PublicWSURL: meta.publicWSURL,
		Roster:      meta.roster,
		Seed:        meta.seed,
		MaxTicks:    meta.maxTicks,
	})
	if err != nil {
		return err
	}
	rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return s.rdb.Set(rCtx, mqRosterPrefix+roomID, string(raw), rosterRedisTTL).Err()
}

func (s *redisMatchQueueStore) GetRoster(ctx context.Context, roomID string) (*roomRoster, bool, error) {
	rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	val, err := s.rdb.Get(rCtx, mqRosterPrefix+roomID).Result()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	meta, ok := decodeRedisRosterJSON(val)
	if !ok {
		return nil, false, nil
	}
	return meta, true, nil
}

func (s *redisMatchQueueStore) JoinRoster(ctx context.Context, roomID, gameID, playerID string) (*roomRoster, error) {
	rCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	res, err := rosterJoinScript.Run(
		rCtx, s.rdb,
		[]string{mqRosterPrefix + roomID},
		gameID,
		playerID,
		strconv.FormatInt(rosterRedisTTL.Milliseconds(), 10),
	).Slice()
	if err != nil {
		return nil, err
	}
	if len(res) < 2 {
		return nil, errors.New("unexpected_roster_join_result")
	}
	switch fmt.Sprint(res[0]) {
	case "ok":
		meta, ok := decodeRedisRosterJSON(fmt.Sprint(res[1]))
		if !ok {
			return nil, errors.New("invalid_roster_record")
		}
		return meta, nil
	case "not_found":
		return nil, ErrRoomNotFound
	case "player_not_in_roster":
		return nil, ErrPlayerNotInRoster
	case "room_full":
		return nil, ErrRoomFull
	default:
		return nil, errors.New("unknown_roster_join_status")
	}
}

func decodeRedisRosterJSON(val string) (*roomRoster, bool) {
	var rec redisRosterRecord
	if err := json.Unmarshal([]byte(val), &rec); err != nil {
		return nil, false
	}
	allowed := make(map[string]bool, len(rec.Roster))
	for _, p := range rec.Roster {
		allowed[p] = true
	}
	return &roomRoster{
		gameID:      rec.GameID,
		matchID:     rec.MatchID,
		mode:        rec.Mode,
		hostID:      rec.HostID,
		maxPlayers:  rec.MaxPlayers,
		instanceID:  rec.InstanceID,
		publicWSURL: rec.PublicWSURL,
		players:     allowed,
		roster:      rec.Roster,
		seed:        rec.Seed,
		maxTicks:    rec.MaxTicks,
	}, true
}

func (s *redisMatchQueueStore) DeleteRoster(roomID string) {
	rCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = s.rdb.Del(rCtx, mqRosterPrefix+roomID).Err()
}

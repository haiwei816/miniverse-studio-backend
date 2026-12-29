package realtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"miniverse/backend/internal/telemetry"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type zsetMember struct {
	member string
	score  int64
}

// miniRESP2ListServer implements the subset of RESP2 list/KV/ZSET/Hash/Lua commands used by realtime tests.
type miniRESP2ListServer struct {
	ln     net.Listener
	mu     sync.Mutex
	lists  map[string][]string
	kv     map[string]string
	zsets  map[string][]zsetMember
	hashes map[string]map[string]string
	wg     sync.WaitGroup
}

func startMiniRESP2Server(t *testing.T) *miniRESP2ListServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &miniRESP2ListServer{
		ln:     ln,
		lists:  map[string][]string{},
		kv:     map[string]string{},
		zsets:  map[string][]zsetMember{},
		hashes: map[string]map[string]string{},
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *miniRESP2ListServer) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go s.serveConn(c)
	}
}

func (s *miniRESP2ListServer) serveConn(c net.Conn) {
	defer s.wg.Done()
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readRESP2Array(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		var out string
		switch cmd {
		case "HELLO":
			out = "-ERR unknown command 'HELLO'\r\n"
		case "PING":
			out = "+PONG\r\n"
		case "CLIENT", "QUIT":
			out = "+OK\r\n"
		case "SET":
			if len(args) >= 3 {
				s.mu.Lock()
				s.kv[args[1]] = args[2]
				s.mu.Unlock()
			}
			out = "+OK\r\n"
		case "GET":
			s.mu.Lock()
			v, ok := s.kv[args[1]]
			s.mu.Unlock()
			if !ok {
				out = "$-1\r\n"
			} else {
				out = fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
			}
		case "MGET":
			s.mu.Lock()
			var b strings.Builder
			b.WriteString(fmt.Sprintf("*%d\r\n", len(args)-1))
			for _, k := range args[1:] {
				if v, ok := s.kv[k]; ok {
					b.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(v), v))
				} else {
					b.WriteString("$-1\r\n")
				}
			}
			s.mu.Unlock()
			out = b.String()
		case "SCAN":
			prefix := ""
			for i := 2; i+1 < len(args); i++ {
				if strings.EqualFold(args[i], "MATCH") {
					prefix = strings.TrimSuffix(args[i+1], "*")
				}
			}
			s.mu.Lock()
			var matched []string
			for k := range s.kv {
				if prefix == "" || strings.HasPrefix(k, prefix) {
					matched = append(matched, k)
				}
			}
			s.mu.Unlock()
			var b strings.Builder
			b.WriteString("*2\r\n$1\r\n0\r\n")
			b.WriteString(fmt.Sprintf("*%d\r\n", len(matched)))
			for _, k := range matched {
				b.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(k), k))
			}
			out = b.String()
		case "LPUSH":
			s.mu.Lock()
			for _, v := range args[2:] {
				s.lists[args[1]] = append([]string{v}, s.lists[args[1]]...)
			}
			n := len(s.lists[args[1]])
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", n)
		case "LLEN":
			s.mu.Lock()
			n := len(s.lists[args[1]])
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", n)
		case "LMOVE":
			// LMOVE src dst RIGHT LEFT
			src, dst := args[1], args[2]
			s.mu.Lock()
			arr := s.lists[src]
			if len(arr) == 0 {
				s.mu.Unlock()
				out = "$-1\r\n"
			} else {
				item := arr[len(arr)-1]
				s.lists[src] = arr[:len(arr)-1]
				s.lists[dst] = append([]string{item}, s.lists[dst]...)
				s.mu.Unlock()
				out = fmt.Sprintf("$%d\r\n%s\r\n", len(item), item)
			}
		case "LREM":
			key, val := args[1], args[3]
			s.mu.Lock()
			var kept []string
			var removed int
			for _, v := range s.lists[key] {
				if v == val && removed == 0 {
					removed++
					continue
				}
				kept = append(kept, v)
			}
			s.lists[key] = kept
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", removed)
		case "DEL":
			s.mu.Lock()
			var deleted int
			for _, k := range args[1:] {
				if _, ok := s.kv[k]; ok {
					delete(s.kv, k)
					deleted++
				}
				if _, ok := s.lists[k]; ok {
					delete(s.lists, k)
					deleted++
				}
				if _, ok := s.zsets[k]; ok {
					delete(s.zsets, k)
					deleted++
				}
				if _, ok := s.hashes[k]; ok {
					delete(s.hashes, k)
					deleted++
				}
			}
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", deleted)
		case "PEXPIRE", "EXPIRE":
			out = ":1\r\n"
		case "ZSCORE":
			key, member := args[1], args[2]
			s.mu.Lock()
			var found bool
			var score int64
			for _, zm := range s.zsets[key] {
				if zm.member == member {
					found = true
					score = zm.score
					break
				}
			}
			s.mu.Unlock()
			if !found {
				out = "$-1\r\n"
			} else {
				sc := strconv.FormatInt(score, 10)
				out = fmt.Sprintf("$%d\r\n%s\r\n", len(sc), sc)
			}
		case "ZCARD":
			key := args[1]
			s.mu.Lock()
			n := len(s.zsets[key])
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", n)
		case "HGET":
			key, field := args[1], args[2]
			s.mu.Lock()
			v, ok := s.hashes[key][field]
			s.mu.Unlock()
			if !ok {
				out = "$-1\r\n"
			} else {
				out = fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
			}
		case "HSET":
			key := args[1]
			s.mu.Lock()
			if s.hashes[key] == nil {
				s.hashes[key] = map[string]string{}
			}
			added := 0
			for i := 2; i+1 < len(args); i += 2 {
				if _, exists := s.hashes[key][args[i]]; !exists {
					added++
				}
				s.hashes[key][args[i]] = args[i+1]
			}
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", added)
		case "HDEL":
			key := args[1]
			s.mu.Lock()
			removed := 0
			if h := s.hashes[key]; h != nil {
				for _, field := range args[2:] {
					if _, exists := h[field]; exists {
						delete(h, field)
						removed++
					}
				}
			}
			s.mu.Unlock()
			out = fmt.Sprintf(":%d\r\n", removed)
		case "HGETALL":
			key := args[1]
			s.mu.Lock()
			var items []string
			for k, v := range s.hashes[key] {
				items = append(items, k, v)
			}
			s.mu.Unlock()
			out = resp2StringArray(items...)
		case "EVALSHA":
			out = "-NOSCRIPT No matching script. Please use EVAL.\r\n"
		case "EVAL":
			out = s.execEval(args[1:])
		default:
			out = "+OK\r\n"
		}
		if _, err := io.WriteString(c, out); err != nil {
			return
		}
		if cmd == "QUIT" {
			return
		}
	}
}

func (s *miniRESP2ListServer) execEval(args []string) string {
	if len(args) < 2 {
		return "-ERR invalid EVAL\r\n"
	}
	script := args[0]
	numKeys, err := strconv.Atoi(args[1])
	if err != nil || len(args) < 2+numKeys {
		return "-ERR invalid numkeys\r\n"
	}
	keys := args[2 : 2+numKeys]
	argv := args[2+numKeys:]

	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case strings.Contains(script, "-- match_enqueue_v1"):
		zKey, mKey, lKey := keys[0], keys[1], keys[2]
		playerID := argv[0]
		nowMs, _ := strconv.ParseInt(argv[1], 10, 64)
		ttlMs, _ := strconv.ParseInt(argv[2], 10, 64)
		minPlayers, _ := strconv.Atoi(argv[3])
		newQID := argv[4]
		reqJSON := argv[5]
		cutoff := nowMs - ttlMs

		var active []zsetMember
		for _, zm := range s.zsets[zKey] {
			if zm.score > cutoff {
				active = append(active, zm)
			}
		}
		s.zsets[zKey] = active
		if len(active) == 0 {
			delete(s.hashes, mKey)
		}
		if _, ok := s.hashes[mKey]; !ok {
			s.hashes[mKey] = map[string]string{
				"queue_id":    newQID,
				"min_players": strconv.Itoa(minPlayers),
				"req":         reqJSON,
				"created_at":  strconv.FormatInt(nowMs, 10),
			}
		}
		exists := false
		for _, zm := range s.zsets[zKey] {
			if zm.member == playerID {
				exists = true
				break
			}
		}
		if !exists {
			s.zsets[zKey] = append(s.zsets[zKey], zsetMember{member: playerID, score: nowMs})
		}
		sort.Slice(s.zsets[zKey], func(i, j int) bool {
			if s.zsets[zKey][i].score != s.zsets[zKey][j].score {
				return s.zsets[zKey][i].score < s.zsets[zKey][j].score
			}
			return s.zsets[zKey][i].member < s.zsets[zKey][j].member
		})
		count := len(s.zsets[zKey])
		meta := s.hashes[mKey]
		reqMin, _ := strconv.Atoi(meta["min_players"])
		if reqMin <= 0 {
			reqMin = minPlayers
		}
		qid := meta["queue_id"]
		if count < reqMin {
			return resp2StringArray("queued", qid, strconv.Itoa(count), strconv.Itoa(reqMin))
		}
		popped := make([]string, 0, reqMin)
		for i := 0; i < reqMin; i++ {
			popped = append(popped, s.zsets[zKey][i].member)
		}
		s.zsets[zKey] = append([]zsetMember(nil), s.zsets[zKey][reqMin:]...)
		storedReq := meta["req"]
		if s.hashes[lKey] == nil {
			s.hashes[lKey] = map[string]string{}
		}
		s.hashes[lKey][qid] = strconv.FormatInt(nowMs, 10) + "|" + strings.Join(popped, ",")
		nextQID := ""
		if len(s.zsets[zKey]) == 0 {
			delete(s.hashes, mKey)
		} else {
			nextQID = newQID
			meta["queue_id"] = nextQID
		}
		res := append([]string{"matched", qid, storedReq, nextQID}, popped...)
		return resp2StringArray(res...)

	case strings.Contains(script, "-- match_rollback_v1"):
		zKey, mKey, lKey := keys[0], keys[1], keys[2]
		qid, minP, reqJSON := argv[0], argv[1], argv[2]
		nowMs, _ := strconv.ParseInt(argv[3], 10, 64)
		if s.hashes[lKey] != nil {
			delete(s.hashes[lKey], qid)
		}
		if _, ok := s.hashes[mKey]; !ok {
			s.hashes[mKey] = map[string]string{
				"queue_id":    qid,
				"min_players": minP,
				"req":         reqJSON,
				"created_at":  strconv.FormatInt(nowMs, 10),
			}
		}
		for _, pid := range argv[5:] {
			exists := false
			for _, zm := range s.zsets[zKey] {
				if zm.member == pid {
					exists = true
					break
				}
			}
			if !exists {
				s.zsets[zKey] = append(s.zsets[zKey], zsetMember{member: pid, score: nowMs})
			}
		}
		return ":1\r\n"

	case strings.Contains(script, "-- roster_join_v1"):
		rKey := keys[0]
		gameID, playerID := argv[0], argv[1]
		raw, ok := s.kv[rKey]
		if !ok {
			return resp2StringArray("not_found", "")
		}
		var rec redisRosterRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil || rec.GameID != gameID {
			return resp2StringArray("not_found", "")
		}
		for _, p := range rec.Roster {
			if p == playerID {
				return resp2StringArray("ok", raw)
			}
		}
		mode := rec.Mode
		if mode == "" {
			mode = ModeArenaV1
		}
		if mode != ModeRelayV1 {
			return resp2StringArray("player_not_in_roster", "")
		}
		maxP := rec.MaxPlayers
		if maxP <= 0 {
			maxP = 4
		}
		if len(rec.Roster) >= maxP {
			return resp2StringArray("room_full", "")
		}
		rec.Roster = append(rec.Roster, playerID)
		updated, _ := json.Marshal(rec)
		s.kv[rKey] = string(updated)
		return resp2StringArray("ok", string(updated))

	default:
		return "-ERR unsupported script\r\n"
	}
}

func resp2StringArray(items ...string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("*%d\r\n", len(items)))
	for _, s := range items {
		b.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(s), s))
	}
	return b.String()
}

func (s *miniRESP2ListServer) listLen(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.lists[key])
}

func readRESP2Array(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			out = append(out, hdr)
			continue
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, errors.New("bad bulk string")
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:sz]))
	}
	return out, nil
}

type flakyCountingSettler struct {
	failFirst int32
	calls     atomic.Int32
	settled   atomic.Int32
}

func (f *flakyCountingSettler) Settle(_ context.Context, _ SettlementRequest) error {
	n := f.calls.Add(1)
	if n <= f.failFirst {
		return errors.New("transient_db_error")
	}
	f.settled.Add(1)
	return nil
}

func TestSettlementDispatcherRedisRetrySuccessOnFourthAttempt(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdb := redis.NewClient(&redis.Options{
		Addr:            srv.ln.Addr().String(),
		Protocol:        2,
		DisableIdentity: true,
	})
	defer rdb.Close()

	settler := &flakyCountingSettler{failFirst: 3}
	tel := telemetry.New()
	disp := NewSettlementDispatcher(DispatcherConfig{
		Settler:       settler,
		Redis:         rdb,
		Telemetry:     tel,
		RetryInterval: 20 * time.Millisecond,
	})
	defer disp.Close()

	disp.Submit(SettlementRequest{
		MatchID:   "mt-retry-4",
		GameID:    "sky-island",
		RoomID:    "rm-retry",
		WinnerID:  "p1",
		TickCount: 20,
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if settler.settled.Load() == 1 && srv.listLen(settlePendingKey) == 0 && srv.listLen(settleProcessingKey) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if settler.calls.Load() != 4 || settler.settled.Load() != 1 {
		t.Fatalf("expected 4 calls and 1 success, got calls=%d settled=%d", settler.calls.Load(), settler.settled.Load())
	}
	if srv.listLen(settlePendingKey) != 0 || srv.listLen(settleProcessingKey) != 0 || srv.listLen(settleDeadKey) != 0 {
		t.Fatalf("expected all retry queues empty, pending=%d proc=%d dead=%d",
			srv.listLen(settlePendingKey), srv.listLen(settleProcessingKey), srv.listLen(settleDeadKey))
	}
}

type permanentFailSettler struct{ calls atomic.Int32 }

func (p *permanentFailSettler) Settle(context.Context, SettlementRequest) error {
	p.calls.Add(1)
	return &PermanentSettleError{Err: errors.New("http_settle_status_400")}
}

func TestSettlementDispatcherPermanentErrorGoesStraightToDeadQueue(t *testing.T) {
	srv := startMiniRESP2Server(t)
	rdb := redis.NewClient(&redis.Options{
		Addr:            srv.ln.Addr().String(),
		Protocol:        2,
		DisableIdentity: true,
	})
	defer rdb.Close()

	settler := &permanentFailSettler{}
	tel := telemetry.New()
	disp := NewSettlementDispatcher(DispatcherConfig{
		Settler:       settler,
		Redis:         rdb,
		Telemetry:     tel,
		RetryInterval: 20 * time.Millisecond,
	})
	defer disp.Close()

	disp.Submit(SettlementRequest{MatchID: "mt-perm-400", GameID: "sky-island", RoomID: "rm-perm"})
	if err := disp.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if settler.calls.Load() != 1 {
		t.Fatalf("expected permanent error not retried (calls=1), got %d", settler.calls.Load())
	}
	if srv.listLen(settlePendingKey) != 0 || srv.listLen(settleDeadKey) != 1 {
		t.Fatalf("expected dead=1 pending=0, got dead=%d pending=%d", srv.listLen(settleDeadKey), srv.listLen(settlePendingKey))
	}
	deadEvents := tel.RecentEvents("sky-island", "", "", "realtime_settle_dead", 10)
	if len(deadEvents) == 0 {
		t.Fatal("expected realtime_settle_dead telemetry event")
	}
}

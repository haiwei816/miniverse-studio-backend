package realtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"miniverse/backend/internal/telemetry"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// miniRESP2ListServer implements the subset of RESP2 list/KV commands used by realtime tests.
type miniRESP2ListServer struct {
	ln    net.Listener
	mu    sync.Mutex
	lists map[string][]string
	kv    map[string]string
	wg    sync.WaitGroup
}

func startMiniRESP2Server(t *testing.T) *miniRESP2ListServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &miniRESP2ListServer{ln: ln, lists: map[string][]string{}, kv: map[string]string{}}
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

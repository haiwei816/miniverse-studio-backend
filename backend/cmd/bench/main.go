// Command bench runs realistic multi-player HTTP & WebSocket benchmarks against MiniVerse API
// across four real workloads (ZSET leaderboard, MySQL saves/inventory, AI Ops dry-run, 20Hz WS arena).
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type playerCred struct {
	Token    string
	PlayerID string
	XFF      string
	SaveRev  int64
}

type benchScenarioResult struct {
	Name        string         `json:"name"`
	Concurrency int            `json:"concurrency"`
	Requests    int64          `json:"requests"`
	Errors      int64          `json:"errors"`
	Status2xx   int64          `json:"status_2xx"`
	Status429   int64          `json:"status_429"`
	Status5xx   int64          `json:"status_5xx"`
	DurationMS  int64          `json:"duration_ms"`
	RPS         float64        `json:"rps"`
	P50MS       float64        `json:"p50_ms"`
	P95MS       float64        `json:"p95_ms"`
	P99MS       float64        `json:"p99_ms"`
	Detail      map[string]any `json:"detail,omitempty"`
}

func percentileMS(sorted []int64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * q)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return float64(sorted[idx]) / 1e6
}

func doJSON(client *http.Client, method, url, token, xff string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, data, nil
}

func provisionPlayers(client *http.Client, baseURL string, count int) ([]playerCred, error) {
	players := make([]playerCred, 0, count)
	for i := 0; i < count; i++ {
		xff := fmt.Sprintf("198.51.%d.%d", 10+(i/200), 1+(i%200))
		code, data, err := doJSON(client, "POST", baseURL+"/v1/auth/guest", "", xff, map[string]any{})
		if err != nil || code != 200 {
			return nil, fmt.Errorf("guest login %d failed: code=%d err=%v body=%s", i, code, err, string(data))
		}
		var out struct {
			AccessToken string `json:"access_token"`
			PlayerID    string `json:"player_id"`
		}
		if err := json.Unmarshal(data, &out); err != nil || out.AccessToken == "" {
			return nil, fmt.Errorf("invalid guest payload %d", i)
		}
		// Materialize game-scoped profile row so remediation dry-run queries real profiles/inventory.
		if pc, _, pErr := doJSON(client, "GET", baseURL+"/v1/games/sky-island/profile", out.AccessToken, xff, nil); pErr != nil || pc != 200 {
			return nil, fmt.Errorf("profile bootstrap %d failed: code=%d err=%v", i, pc, pErr)
		}
		players = append(players, playerCred{Token: out.AccessToken, PlayerID: out.PlayerID, XFF: xff})
	}
	return players, nil
}

func loginGM(client *http.Client, baseURL, user, pass string) (string, error) {
	code, data, err := doJSON(client, "POST", baseURL+"/gm/login", "", "198.51.250.1", map[string]string{
		"username": user, "password": pass,
	})
	if err != nil || code != 200 {
		return "", fmt.Errorf("gm login failed: code=%d err=%v body=%s", code, err, string(data))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(data, &out)
	return out.AccessToken, nil
}

func runHTTPLoad(name string, concurrency int, dur time.Duration, fn func(workerID, seq int) (int, error)) benchScenarioResult {
	var total, errs, s2, s429, s5 atomic.Int64
	var mu sync.Mutex
	latencies := make([]int64, 0, 4096)

	stopAt := time.Now().Add(dur)
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			seq := 0
			local := make([]int64, 0, 256)
			for time.Now().Before(stopAt) {
				seq++
				t0 := time.Now()
				code, err := fn(wid, seq)
				dt := time.Since(t0).Nanoseconds()
				total.Add(1)
				if err != nil {
					errs.Add(1)
					continue
				}
				local = append(local, dt)
				switch {
				case code >= 200 && code < 300:
					s2.Add(1)
				case code == 429:
					s429.Add(1)
				case code >= 500:
					s5.Add(1)
					errs.Add(1)
				}
			}
			mu.Lock()
			latencies = append(latencies, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	reqs := total.Load()
	return benchScenarioResult{
		Name: name, Concurrency: concurrency, Requests: reqs, Errors: errs.Load(),
		Status2xx: s2.Load(), Status429: s429.Load(), Status5xx: s5.Load(),
		DurationMS: elapsed.Milliseconds(), RPS: float64(reqs) / elapsed.Seconds(),
		P50MS: percentileMS(latencies, 0.50), P95MS: percentileMS(latencies, 0.95), P99MS: percentileMS(latencies, 0.99),
	}
}

func runRealtimeBench(client *http.Client, baseURL, gmToken string, players []playerCred, numRooms, maxTicks int) benchScenarioResult {
	wsBase := strings.Replace(strings.Replace(baseURL, "https://", "wss://", 1), "http://", "ws://", 1)
	type roomClientTarget struct {
		ticket string
		roomID string
	}
	var targets []roomClientTarget
	for r := 0; r < numRooms; r++ {
		baseIdx := (r * 4) % len(players)
		roster := []string{
			players[baseIdx%len(players)].PlayerID,
			players[(baseIdx+1)%len(players)].PlayerID,
			players[(baseIdx+2)%len(players)].PlayerID,
			players[(baseIdx+3)%len(players)].PlayerID,
		}
		creator := players[baseIdx%len(players)]
		c, data, err := doJSON(client, "POST", baseURL+"/v1/games/sky-island/realtime/rooms", creator.Token, creator.XFF, map[string]any{
			"players": roster, "max_ticks": maxTicks,
		})
		if err != nil || c != 200 {
			return benchScenarioResult{Name: "realtime_ws_arena_20hz", Concurrency: numRooms * 4, Errors: 1, Status5xx: 1}
		}
		var rm struct {
			RoomID string `json:"room_id"`
			Ticket string `json:"ticket"`
		}
		_ = json.Unmarshal(data, &rm)
		targets = append(targets, roomClientTarget{ticket: rm.Ticket, roomID: rm.RoomID})
		for p := 1; p < 4; p++ {
			pl := players[(baseIdx+p)%len(players)]
			jc, jdata, jerr := doJSON(client, "POST", baseURL+"/v1/games/sky-island/realtime/rooms/"+rm.RoomID+"/join", pl.Token, pl.XFF, nil)
			if jerr != nil || jc != 200 {
				return benchScenarioResult{Name: "realtime_ws_arena_20hz", Concurrency: numRooms * 4, Errors: 1, Status5xx: 1}
			}
			var jr struct {
				Ticket string `json:"ticket"`
			}
			_ = json.Unmarshal(jdata, &jr)
			targets = append(targets, roomClientTarget{ticket: jr.Ticket, roomID: rm.RoomID})
		}
	}

	var framesTotal, errs, s2 atomic.Int64
	var mu sync.Mutex
	rtts := make([]int64, 0, len(targets)*10)
	tStart := time.Now()
	var wg sync.WaitGroup
	for _, tgt := range targets {
		wg.Add(1)
		go func(tc roomClientTarget) {
			defer wg.Done()
			ws, _, err := websocket.DefaultDialer.Dial(wsBase+"/v1/realtime/ws", nil)
			if err != nil {
				errs.Add(1)
				return
			}
			defer ws.Close()
			if err := ws.WriteJSON(map[string]any{"type": "hello", "ticket": tc.ticket}); err != nil {
				errs.Add(1)
				return
			}
			localRTTs := make([]int64, 0, 16)
			doneCh := make(chan struct{})
			go func() {
				defer close(doneCh)
				_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
				for {
					_, msg, rErr := ws.ReadMessage()
					if rErr != nil {
						return
					}
					framesTotal.Add(1)
					var f struct {
						Type     string `json:"type"`
						ClientTS int64  `json:"client_ts"`
					}
					if json.Unmarshal(msg, &f) == nil {
						if f.Type == "pong" && f.ClientTS > 0 {
							localRTTs = append(localRTTs, time.Now().UnixMilli()-f.ClientTS)
						}
						if f.Type == "match_over" {
							s2.Add(1)
							return
						}
					}
				}
			}()
			tick := 0
			tk := time.NewTicker(50 * time.Millisecond)
			defer tk.Stop()
		loop:
			for {
				select {
				case <-doneCh:
					break loop
				case <-tk.C:
					tick++
					_ = ws.WriteJSON(map[string]any{"type": "input", "seq": tick, "dx": 5, "dy": 5})
					if tick%5 == 0 {
						_ = ws.WriteJSON(map[string]any{"type": "ping", "client_ts": time.Now().UnixMilli()})
					}
				}
			}
			mu.Lock()
			for _, ms := range localRTTs {
				rtts = append(rtts, ms*1e6)
			}
			mu.Unlock()
		}(tgt)
	}
	wg.Wait()
	elapsed := time.Since(tStart)
	time.Sleep(200 * time.Millisecond)
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	_, ovRaw, _ := doJSON(client, "GET", baseURL+"/gm/games/sky-island/realtime/overview", gmToken, "198.51.250.1", nil)
	var ov map[string]any
	_ = json.Unmarshal(ovRaw, &ov)

	return benchScenarioResult{
		Name:        fmt.Sprintf("realtime_ws_%drooms_%dclients_20hz", numRooms, len(targets)),
		Concurrency: len(targets),
		Requests:    framesTotal.Load(),
		Errors:      errs.Load(),
		Status2xx:   s2.Load(),
		DurationMS:  elapsed.Milliseconds(),
		RPS:         float64(framesTotal.Load()) / elapsed.Seconds(),
		P50MS:       percentileMS(rtts, 0.50),
		P95MS:       percentileMS(rtts, 0.95),
		P99MS:       percentileMS(rtts, 0.99),
		Detail:      map[string]any{"clients_settled": s2.Load(), "server_overview": ov},
	}
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func main() {
	baseURL := flag.String("url", "http://127.0.0.1:18080", "API base URL")
	dur := flag.Duration("duration", 6*time.Second, "per-HTTP-scenario duration")
	playerCount := flag.Int("players", 160, "distinct pre-provisioned player accounts")
	roomCount := flag.Int("rooms", 20, "concurrent 4-player WS rooms")
	outPath := flag.String("out", "", "optional JSON output path")
	pprofDir := flag.String("pprof-dir", "", "optional directory to save telemetry snapshot")
	flag.Parse()

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns: 512, MaxIdleConnsPerHost: 512, IdleConnTimeout: 60 * time.Second,
		},
	}

	players, err := provisionPlayers(client, *baseURL, *playerCount)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gmToken, err := loginGM(client, *baseURL, "admin", "sandbox-admin")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	boardID := fmt.Sprintf("bench-%d", time.Now().Unix())
	_, _, _ = doJSON(client, "PUT", *baseURL+"/v1/games/sky-island/boards", players[0].Token, players[0].XFF, map[string]any{
		"id": boardID, "season": "s1", "mode": "max", "starts_at": 1, "ends_at": 4102444800, "item": "wood", "reward_amount": 5,
	})
	_, _, _ = doJSON(client, "POST", *baseURL+"/v1/games/sky-island/boards/"+boardID+"/s1/scores", players[0].Token, players[0].XFF, map[string]any{
		"request_id": "seed-1", "score": 888,
	})

	s1 := runHTTPLoad("leaderboard_zset_mixed_c32", 32, *dur, func(wid, seq int) (int, error) {
		pl := players[(wid*5+seq)%len(players)]
		if seq%5 == 0 {
			c, _, err := doJSON(client, "POST", *baseURL+"/v1/games/sky-island/boards/"+boardID+"/s1/scores", pl.Token, pl.XFF, map[string]any{
				"request_id": fmt.Sprintf("b-%d-%d", wid, seq), "score": 100 + seq,
			})
			return c, err
		}
		c, _, err := doJSON(client, "GET", *baseURL+"/v1/games/sky-island/boards/"+boardID+"/s1", pl.Token, pl.XFF, nil)
		return c, err
	})

	var saveMu sync.Mutex
	s2 := runHTTPLoad("inventory_saves_tx_c24", 24, *dur, func(wid, seq int) (int, error) {
		pIdx := wid % len(players)
		pl := &players[pIdx]
		if seq%3 == 0 {
			saveMu.Lock()
			rev := pl.SaveRev
			pl.SaveRev++
			saveMu.Unlock()
			payload := fmt.Sprintf(`{"step":%d}`, seq)
			c, data, err := doJSON(client, "PUT", *baseURL+"/v1/games/sky-island/saves/bench-slot", pl.Token, pl.XFF, map[string]any{
				"revision": rev, "schema_version": 1, "data": payload, "checksum": shaHex(payload), "encoding": "identity",
			})
			if c == 200 {
				var out struct {
					Revision int64 `json:"revision"`
				}
				if json.Unmarshal(data, &out) == nil && out.Revision > 0 {
					saveMu.Lock()
					pl.SaveRev = out.Revision
					saveMu.Unlock()
				}
			}
			return c, err
		}
		xff := fmt.Sprintf("198.52.%d.%d", wid, 1+(seq%200))
		c, _, err := doJSON(client, "GET", *baseURL+"/v1/games/sky-island/inventory", pl.Token, xff, nil)
		return c, err
	})

	sampleIDs := make([]string, 0, 10)
	for i := 0; i < 10 && i < len(players); i++ {
		sampleIDs = append(sampleIDs, players[i].PlayerID)
	}
	s3 := runHTTPLoad("aiops_remediation_dryrun_c8", 8, *dur, func(wid, seq int) (int, error) {
		xff := fmt.Sprintf("198.53.%d.%d", wid, 1+(seq%200))
		c, _, err := doJSON(client, "POST", *baseURL+"/gm/games/sky-island/remediation/dry-run", gmToken, xff, map[string]any{
			"players": sampleIDs,
			"actions": []map[string]any{{"type": "inventory_clawback", "item": "wood", "amount": 2}},
		})
		return c, err
	})

	s4 := runRealtimeBench(client, *baseURL, gmToken, players, *roomCount, 80)

	scenarios := []benchScenarioResult{s1, s2, s3, s4}
	out := map[string]any{
		"generated_at": time.Now().Format(time.RFC3339),
		"target_url":   *baseURL,
		"host_env": map[string]any{
			"go_version": runtime.Version(),
			"os":         runtime.GOOS,
			"arch":       runtime.GOARCH,
			"num_cpu":    runtime.NumCPU(),
			"players":    *playerCount,
			"rooms":      *roomCount,
		},
		"scenarios": scenarios,
	}
	raw, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(raw))

	if *pprofDir != "" {
		_ = os.MkdirAll(*pprofDir, 0o755)
		_, telRaw, _ := doJSON(client, "GET", *baseURL+"/gm/system/telemetry", gmToken, "198.51.250.1", nil)
		_ = os.WriteFile(filepath.Join(*pprofDir, "telemetry-snapshot.json"), telRaw, 0o644)
	}
	if *outPath != "" {
		_ = os.MkdirAll(filepath.Dir(*outPath), 0o755)
		if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write failed: %v\n", err)
			os.Exit(1)
		}
	}
	for _, sc := range scenarios {
		if sc.Status429 > 0 || sc.Status5xx > 0 || sc.Status2xx == 0 {
			fmt.Fprintf(os.Stderr, "scenario %s unhealthy: 2xx=%d reqs=%d 429=%d 5xx=%d\n", sc.Name, sc.Status2xx, sc.Requests, sc.Status429, sc.Status5xx)
			os.Exit(1)
		}
		if !strings.HasPrefix(sc.Name, "realtime_") && sc.Status2xx != sc.Requests {
			fmt.Fprintf(os.Stderr, "http scenario %s had non-2xx responses: 2xx=%d reqs=%d\n", sc.Name, sc.Status2xx, sc.Requests)
			os.Exit(1)
		}
	}
}

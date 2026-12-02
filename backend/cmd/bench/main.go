// Command bench runs steady-state HTTP & 20Hz WebSocket scaling benchmarks against MiniVerse API.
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
	"strconv"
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
	Name             string         `json:"name"`
	Concurrency      int            `json:"concurrency"`
	Requests         int64          `json:"requests,omitempty"`
	Errors           int64          `json:"errors"`
	Status2xx        int64          `json:"status_2xx"`
	Status409        int64          `json:"status_409,omitempty"`
	Status429        int64          `json:"status_429"`
	Status5xx        int64          `json:"status_5xx"`
	DurationMS       int64          `json:"duration_ms"`
	RPS              float64        `json:"rps,omitempty"`
	TickFrames       int64          `json:"tick_frames,omitempty"`
	PongFrames       int64          `json:"pong_frames,omitempty"`
	TickFramesPerSec float64        `json:"tick_frames_per_sec,omitempty"`
	P50MS            float64        `json:"p50_ms"`
	P95MS            float64        `json:"p95_ms"`
	P99MS            float64        `json:"p99_ms"`
	Detail           map[string]any `json:"detail,omitempty"`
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

func runHTTPLoad(name string, concurrency int, warmup, dur time.Duration, fn func(workerID, seq int) (int, error)) benchScenarioResult {
	var total, errs, s2, s409, s429, s5 atomic.Int64
	var mu sync.Mutex
	latencies := make([]int64, 0, 8192)

	now := time.Now()
	measureStart := now.Add(warmup)
	stopAt := measureStart.Add(dur)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			seq := 0
			local := make([]int64, 0, 512)
			for time.Now().Before(stopAt) {
				seq++
				t0 := time.Now()
				code, err := fn(wid, seq)
				dt := time.Since(t0).Nanoseconds()
				if t0.Before(measureStart) {
					continue
				}
				total.Add(1)
				if err != nil {
					errs.Add(1)
					continue
				}
				local = append(local, dt)
				switch {
				case code >= 200 && code < 300:
					s2.Add(1)
				case code == 409:
					s409.Add(1)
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
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	reqs := total.Load()
	return benchScenarioResult{
		Name: name, Concurrency: concurrency, Requests: reqs, Errors: errs.Load(),
		Status2xx: s2.Load(), Status409: s409.Load(), Status429: s429.Load(), Status5xx: s5.Load(),
		DurationMS: dur.Milliseconds(), RPS: float64(reqs) / dur.Seconds(),
		P50MS: percentileMS(latencies, 0.50), P95MS: percentileMS(latencies, 0.95), P99MS: percentileMS(latencies, 0.99),
	}
}

func runHotkeyConflictBench(client *http.Client, baseURL string, hotPlayers []playerCred, concurrency int, warmup, dur time.Duration) benchScenarioResult {
	var revs [8]atomic.Int64
	for i := range hotPlayers {
		c, data, err := doJSON(client, "GET", baseURL+"/v1/games/sky-island/saves/hotkey-slot", hotPlayers[i].Token, hotPlayers[i].XFF, nil)
		if err == nil && c == 200 {
			var out struct {
				Revision int64 `json:"revision"`
			}
			if json.Unmarshal(data, &out) == nil {
				revs[i].Store(out.Revision)
			}
		}
	}

	var total, errs, s2, s409, s429, s5, opsTotal, opsOK atomic.Int64
	var mu sync.Mutex
	latencies := make([]int64, 0, 8192)
	measureStart := time.Now().Add(warmup)
	stopAt := measureStart.Add(dur)

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			seq := 0
			local := make([]int64, 0, 512)
			for time.Now().Before(stopAt) {
				seq++
				pIdx := (wid + seq) % len(hotPlayers)
				pl := hotPlayers[pIdx]
				xff := fmt.Sprintf("198.53.%d.%d", 10+wid, 1+(seq%200))
				inWindow := !time.Now().Before(measureStart)
				succeeded := false
				for attempt := 0; attempt < 10; attempt++ {
					rev := revs[pIdx].Load()
					payload := fmt.Sprintf(`{"w":%d,"s":%d,"a":%d}`, wid, seq, attempt)
					t0 := time.Now()
					c, data, err := doJSON(client, "PUT", baseURL+"/v1/games/sky-island/saves/hotkey-slot", pl.Token, xff, map[string]any{
						"revision": rev, "schema_version": 1, "data": payload, "checksum": shaHex(payload), "encoding": "identity",
					})
					dt := time.Since(t0).Nanoseconds()
					if inWindow {
						total.Add(1)
					}
					if err != nil {
						if inWindow {
							errs.Add(1)
						}
						break
					}
					if inWindow {
						local = append(local, dt)
					}
					if c == 200 {
						var out struct {
							Revision int64 `json:"revision"`
						}
						if json.Unmarshal(data, &out) == nil && out.Revision > 0 {
							revs[pIdx].Store(out.Revision)
						}
						if inWindow {
							s2.Add(1)
						}
						succeeded = true
						break
					}
					if c == 409 {
						if inWindow {
							s409.Add(1)
						}
						gc, gdata, gerr := doJSON(client, "GET", baseURL+"/v1/games/sky-island/saves/hotkey-slot", pl.Token, xff, nil)
						if gerr == nil && gc == 200 {
							var out struct {
								Revision int64 `json:"revision"`
							}
							if json.Unmarshal(gdata, &out) == nil {
								revs[pIdx].Store(out.Revision)
							}
						}
						continue
					}
					if inWindow {
						if c == 429 {
							s429.Add(1)
						} else if c >= 500 {
							s5.Add(1)
							errs.Add(1)
						}
					}
					break
				}
				if inWindow {
					opsTotal.Add(1)
					if succeeded {
						opsOK.Add(1)
					}
				}
			}
			mu.Lock()
			latencies = append(latencies, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	reqs := total.Load()
	conflictRate := 0.0
	if reqs > 0 {
		conflictRate = float64(s409.Load()) * 100 / float64(reqs)
	}
	retrySuccessRate := 0.0
	if opsTotal.Load() > 0 {
		retrySuccessRate = float64(opsOK.Load()) * 100 / float64(opsTotal.Load())
	}
	return benchScenarioResult{
		Name: "saves_hotkey_conflict_c16", Concurrency: concurrency, Requests: reqs, Errors: errs.Load(),
		Status2xx: s2.Load(), Status409: s409.Load(), Status429: s429.Load(), Status5xx: s5.Load(),
		DurationMS: dur.Milliseconds(), RPS: float64(reqs) / dur.Seconds(),
		P50MS: percentileMS(latencies, 0.50), P95MS: percentileMS(latencies, 0.95), P99MS: percentileMS(latencies, 0.99),
		Detail: map[string]any{
			"hot_players":        len(hotPlayers),
			"logical_ops_total":  opsTotal.Load(),
			"logical_ops_ok":     opsOK.Load(),
			"conflict_rate_pct":  conflictRate,
			"retry_success_pct":  retrySuccessRate,
		},
	}
}

func nextRandDir(rng *uint32) (int32, int32) {
	s := *rng
	if s == 0 {
		s = 2463534242
	}
	s ^= s << 13
	s ^= s >> 17
	s ^= s << 5
	*rng = s
	dx := int32(s%21) - 10
	dy := int32((s>>8)%21) - 10
	return dx, dy
}

func runRealtimeBench(client *http.Client, baseURL, gmToken string, players []playerCred, numRooms, maxTicks int) benchScenarioResult {
	wsBase := strings.Replace(strings.Replace(baseURL, "https://", "wss://", 1), "http://", "ws://", 1)
	var tickFrames, pongFrames, errs, s2 atomic.Int64
	var mu sync.Mutex
	rtts := make([]int64, 0, numRooms*4*10)
	tStart := time.Now()

	var peakGoroutines, peakSysBytes int64
	pollStop := make(chan struct{})
	var pollWG sync.WaitGroup
	pollWG.Add(1)
	go func() {
		defer pollWG.Done()
		tk := time.NewTicker(800 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-pollStop:
				return
			case <-tk.C:
				c, raw, err := doJSON(client, "GET", baseURL+"/gm/games/sky-island/realtime/overview", gmToken, "198.51.250.2", nil)
				if err == nil && c == 200 {
					var ov struct {
						Metrics map[string]float64 `json:"metrics"`
					}
					if json.Unmarshal(raw, &ov) == nil {
						if g := int64(ov.Metrics["goroutines"]); g > peakGoroutines {
							peakGoroutines = g
						}
						if sb := int64(ov.Metrics["process_sys_bytes"]); sb > peakSysBytes {
							peakSysBytes = sb
						}
					}
				}
			}
		}
	}()

	setupSem := make(chan struct{}, 24)
	var roomsWG sync.WaitGroup
	for r := 0; r < numRooms; r++ {
		roomsWG.Add(1)
		go func(roomIdx int) {
			defer roomsWG.Done()
			setupSem <- struct{}{}
			baseIdx := (roomIdx * 4) % len(players)
			roster := []string{
				players[baseIdx%len(players)].PlayerID,
				players[(baseIdx+1)%len(players)].PlayerID,
				players[(baseIdx+2)%len(players)].PlayerID,
				players[(baseIdx+3)%len(players)].PlayerID,
			}
			creator := players[baseIdx%len(players)]
			setupXFF := fmt.Sprintf("198.55.%d.%d", roomIdx/200, 1+(roomIdx%200))
			c, data, err := doJSON(client, "POST", baseURL+"/v1/games/sky-island/realtime/rooms", creator.Token, setupXFF, map[string]any{
				"players": roster, "max_ticks": maxTicks,
			})
			if err != nil || c != 200 {
				<-setupSem
				errs.Add(4)
				return
			}
			var rm struct {
				RoomID string `json:"room_id"`
				Ticket string `json:"ticket"`
			}
			_ = json.Unmarshal(data, &rm)
			tickets := make([]string, 4)
			tickets[0] = rm.Ticket
			for p := 1; p < 4; p++ {
				pl := players[(baseIdx+p)%len(players)]
				jx := fmt.Sprintf("198.56.%d.%d", (roomIdx*4+p)/200, 1+((roomIdx*4+p)%200))
				jc, jdata, jerr := doJSON(client, "POST", baseURL+"/v1/games/sky-island/realtime/rooms/"+rm.RoomID+"/join", pl.Token, jx, nil)
				if jerr != nil || jc != 200 {
					<-setupSem
					errs.Add(4)
					return
				}
				var jr struct {
					Ticket string `json:"ticket"`
				}
				_ = json.Unmarshal(jdata, &jr)
				tickets[p] = jr.Ticket
			}
			<-setupSem

			var peerWG sync.WaitGroup
			for pIdx, tkt := range tickets {
				peerWG.Add(1)
				go func(peerNum int, tokenTicket string) {
					defer peerWG.Done()
					wsIdx := roomIdx*4 + peerNum
					wsXFF := fmt.Sprintf("198.54.%d.%d", wsIdx/200, 1+(wsIdx%200))
					hdr := http.Header{"X-Forwarded-For": []string{wsXFF}}
					ws, _, dErr := websocket.DefaultDialer.Dial(wsBase+"/v1/realtime/ws", hdr)
					if dErr != nil {
						errs.Add(1)
						return
					}
					defer ws.Close()
					if wErr := ws.WriteJSON(map[string]any{"type": "hello", "ticket": tokenTicket}); wErr != nil {
						errs.Add(1)
						return
					}
					localRTTs := make([]int64, 0, 24)
					doneCh := make(chan struct{})
					go func() {
						defer close(doneCh)
						_ = ws.SetReadDeadline(time.Now().Add(20 * time.Second))
						for {
							_, msg, rErr := ws.ReadMessage()
							if rErr != nil {
								return
							}
							var f struct {
								Type     string `json:"type"`
								ClientTS int64  `json:"client_ts"`
							}
							if json.Unmarshal(msg, &f) == nil {
								switch f.Type {
								case "tick_delta":
									tickFrames.Add(1)
								case "pong":
									pongFrames.Add(1)
									if f.ClientTS > 0 {
										localRTTs = append(localRTTs, time.Now().UnixMilli()-f.ClientTS)
									}
								case "match_over":
									s2.Add(1)
									return
								}
							}
						}
					}()
					rng := uint32(100003 + wsIdx*7919)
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
							dx, dy := nextRandDir(&rng)
							dash := tick%25 == 0
							if dash {
								dx *= 2
								dy *= 2
							}
							_ = ws.WriteJSON(map[string]any{"type": "input", "seq": tick, "dx": dx, "dy": dy, "dash": dash})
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
				}(pIdx, tkt)
			}
			peerWG.Wait()
		}(r)
	}
	roomsWG.Wait()
	close(pollStop)
	pollWG.Wait()

	elapsed := time.Since(tStart)
	time.Sleep(300 * time.Millisecond)
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	_, ovRaw, _ := doJSON(client, "GET", baseURL+"/gm/games/sky-island/realtime/overview", gmToken, "198.51.250.1", nil)
	var ov map[string]any
	_ = json.Unmarshal(ovRaw, &ov)

	metrics, _ := ov["metrics"].(map[string]any)
	expectedClients := numRooms * 4
	completionRate := 0.0
	if expectedClients > 0 {
		completionRate = float64(s2.Load()) * 100 / float64(expectedClients)
	}
	return benchScenarioResult{
		Name:             fmt.Sprintf("realtime_ws_%drooms_%dclients_20hz", numRooms, expectedClients),
		Concurrency:      expectedClients,
		Errors:           errs.Load(),
		Status2xx:        s2.Load(),
		DurationMS:       elapsed.Milliseconds(),
		TickFrames:       tickFrames.Load(),
		PongFrames:       pongFrames.Load(),
		TickFramesPerSec: float64(tickFrames.Load()) / elapsed.Seconds(),
		P50MS:            percentileMS(rtts, 0.50),
		P95MS:            percentileMS(rtts, 0.95),
		P99MS:            percentileMS(rtts, 0.99),
		Detail: map[string]any{
			"rooms":                numRooms,
			"expected_clients":     expectedClients,
			"clients_settled":      s2.Load(),
			"completion_rate_pct":  completionRate,
			"slow_drops":           metrics["room_slow_drops_total"],
			"input_drops":          metrics["room_input_drops_total"],
			"room_tick_p50_us":     metrics["room_tick_p50_us"],
			"room_tick_p99_us":     metrics["room_tick_p99_us"],
			"room_tick_max_us":     metrics["room_tick_max_us"],
			"peak_goroutines":      peakGoroutines,
			"peak_process_sys_bytes": peakSysBytes,
			"goroutines_post":      metrics["goroutines"],
			"process_sys_bytes_post": metrics["process_sys_bytes"],
		},
	}
}

func parseIntList(csv string) []int {
	var out []int
	for _, part := range strings.Split(csv, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(part))
		if err == nil && v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return []int{20}
	}
	return out
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func main() {
	baseURL := flag.String("url", "http://127.0.0.1:18080", "API base URL")
	dur := flag.Duration("duration", 60*time.Second, "per-HTTP-scenario steady-state measurement duration")
	warmup := flag.Duration("warmup", 10*time.Second, "per-HTTP-scenario warmup duration excluded from metrics")
	playerCount := flag.Int("players", 200, "distinct pre-provisioned player accounts")
	rtRoomsFlag := flag.String("rt-rooms", "20,100,250", "comma-separated concurrent 4-player WS room tiers")
	outPath := flag.String("out", "", "optional JSON output path")
	pprofDir := flag.String("pprof-dir", "", "optional directory to save telemetry snapshot")
	flag.Parse()

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024, IdleConnTimeout: 60 * time.Second,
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

	s1 := runHTTPLoad("leaderboard_zset_mixed_c32", 32, *warmup, *dur, func(wid, seq int) (int, error) {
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
	s2 := runHTTPLoad("inventory_saves_tx_c24", 24, *warmup, *dur, func(wid, seq int) (int, error) {
		pIdx := 8 + (wid % (len(players) - 8))
		pl := &players[pIdx]
		xff := fmt.Sprintf("198.52.%d.%d", wid, 1+(seq%200))
		if seq%3 == 0 {
			saveMu.Lock()
			rev := pl.SaveRev
			saveMu.Unlock()
			payload := fmt.Sprintf(`{"step":%d}`, seq)
			c, data, err := doJSON(client, "PUT", *baseURL+"/v1/games/sky-island/saves/bench-slot", pl.Token, xff, map[string]any{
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
		c, _, err := doJSON(client, "GET", *baseURL+"/v1/games/sky-island/inventory", pl.Token, xff, nil)
		return c, err
	})

	sHotkey := runHotkeyConflictBench(client, *baseURL, players[:8], 16, *warmup, *dur)

	sampleIDs := make([]string, 0, 10)
	for i := 0; i < 10 && i < len(players); i++ {
		sampleIDs = append(sampleIDs, players[i].PlayerID)
	}
	s3 := runHTTPLoad("aiops_remediation_dryrun_c8", 8, *warmup, *dur, func(wid, seq int) (int, error) {
		xff := fmt.Sprintf("198.57.%d.%d", wid, 1+(seq%200))
		c, _, err := doJSON(client, "POST", *baseURL+"/gm/games/sky-island/remediation/dry-run", gmToken, xff, map[string]any{
			"players": sampleIDs,
			"actions": []map[string]any{{"type": "inventory_clawback", "item": "wood", "amount": 2}},
		})
		return c, err
	})

	scenarios := []benchScenarioResult{s1, s2, sHotkey, s3}
	roomTiers := parseIntList(*rtRoomsFlag)
	for _, rooms := range roomTiers {
		scenarios = append(scenarios, runRealtimeBench(client, *baseURL, gmToken, players, rooms, 120))
	}

	out := map[string]any{
		"generated_at":            time.Now().Format(time.RFC3339),
		"target_url":              *baseURL,
		"client_server_same_host": true,
		"note":                    "loopback RTT, not representative of WAN",
		"warmup_seconds":          warmup.Seconds(),
		"duration_seconds":        dur.Seconds(),
		"host_env": map[string]any{
			"go_version": runtime.Version(),
			"os":         runtime.GOOS,
			"arch":       runtime.GOARCH,
			"num_cpu":    runtime.NumCPU(),
			"players":    *playerCount,
			"room_tiers": roomTiers,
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
		if sc.Name == "saves_hotkey_conflict_c16" {
			if sc.Status429 > 0 || sc.Status2xx == 0 || sc.Status2xx+sc.Status409+sc.Status5xx != sc.Requests {
				fmt.Fprintf(os.Stderr, "hotkey scenario unexpected statuses: 2xx=%d 409=%d 5xx=%d reqs=%d\n", sc.Status2xx, sc.Status409, sc.Status5xx, sc.Requests)
				os.Exit(1)
			}
			continue
		}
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

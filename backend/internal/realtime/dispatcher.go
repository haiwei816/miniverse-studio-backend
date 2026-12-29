package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"miniverse/backend/internal/telemetry"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	settlePendingKey      = "mv:rt:settle:pending"
	settleProcessingKey   = "mv:rt:settle:processing"
	settleDeadKey         = "mv:rt:settle:dead"
	maxSettleRetry        = 20
	maxInMemRetry         = 5
	defaultRetryInterval  = 5 * time.Second
	defaultInMemBackoff   = 150 * time.Millisecond
	settleQueueCap        = 1024
)

type DispatcherConfig struct {
	Settler          Settler
	Redis            *redis.Client
	Telemetry        *telemetry.Recorder
	RetryInterval    time.Duration
	InMemBaseBackoff time.Duration
}

// SettlementDispatcher asynchronously executes match settlements outside Room actors
// and persists failed items to a Redis retry queue (or bounded in-memory backoff when Redis is unset).
type SettlementDispatcher struct {
	settler          Settler
	rdb              *redis.Client
	tel              *telemetry.Recorder
	retryInterval    time.Duration
	inMemBaseBackoff time.Duration
	ch               chan SettlementRequest
	flushCh          chan chan struct{}
	stopCh           chan struct{}
	needsRecover     atomic.Bool
	closeOnce        sync.Once
	wg               sync.WaitGroup
}

func NewSettlementDispatcher(cfg DispatcherConfig) *SettlementDispatcher {
	retryInt := cfg.RetryInterval
	if retryInt <= 0 {
		retryInt = defaultRetryInterval
	}
	inMem := cfg.InMemBaseBackoff
	if inMem <= 0 {
		inMem = defaultInMemBackoff
	}
	d := &SettlementDispatcher{
		settler:          cfg.Settler,
		rdb:              cfg.Redis,
		tel:              cfg.Telemetry,
		retryInterval:    retryInt,
		inMemBaseBackoff: inMem,
		ch:               make(chan SettlementRequest, settleQueueCap),
		flushCh:          make(chan chan struct{}),
		stopCh:           make(chan struct{}),
	}
	d.wg.Add(1)
	go d.runLoop()
	if d.rdb != nil {
		d.wg.Add(1)
		go d.retryLoop()
	}
	return d
}

// Submit enqueues a settlement request without blocking the Room actor goroutine.
func (d *SettlementDispatcher) Submit(req SettlementRequest) {
	if d == nil || d.settler == nil {
		return
	}
	select {
	case <-d.stopCh:
		d.pushPendingOrLog(req)
		return
	default:
	}
	select {
	case d.ch <- req:
	default:
		d.pushPendingOrLog(req)
	}
}

// Flush blocks until all currently queued items in ch have finished processing.
func (d *SettlementDispatcher) Flush(ctx context.Context) error {
	if d == nil {
		return nil
	}
	done := make(chan struct{})
	select {
	case d.flushCh <- done:
	case <-d.stopCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-done:
		return nil
	case <-d.stopCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops background dispatcher goroutines cleanly and waits for completion.
func (d *SettlementDispatcher) Close() {
	if d == nil {
		return
	}
	d.closeOnce.Do(func() {
		close(d.stopCh)
	})
	d.wg.Wait()
}

func (d *SettlementDispatcher) runLoop() {
	defer d.wg.Done()
	for {
		select {
		case req := <-d.ch:
			d.handleItem(req)
		case done := <-d.flushCh:
			d.drainChannel()
			close(done)
		case <-d.stopCh:
			d.drainChannel()
			return
		}
	}
}

func (d *SettlementDispatcher) drainChannel() {
	for {
		select {
		case req := <-d.ch:
			d.handleItem(req)
		default:
			return
		}
	}
}

func (d *SettlementDispatcher) handleItem(req SettlementRequest) {
	if d.settler == nil {
		return
	}
	if err := d.trySettleOnce(req); err == nil {
		return
	} else {
		d.recordFailure(req, err)
		if IsPermanentSettleError(err) {
			req.Attempts++
			d.pushDead(req, err)
			return
		}
	}
	if d.rdb != nil {
		req.Attempts++
		d.pushPendingOrLog(req)
		return
	}
	// Redis unavailable: fall back to bounded in-memory exponential backoff.
	backoff := d.inMemBaseBackoff
	for attempt := 1; attempt < maxInMemRetry; attempt++ {
		select {
		case <-d.stopCh:
			return
		case <-time.After(backoff):
		}
		if err := d.trySettleOnce(req); err == nil {
			return
		} else if attempt == maxInMemRetry-1 {
			d.recordFailure(req, err)
		}
		backoff *= 2
	}
}

func (d *SettlementDispatcher) trySettleOnce(req SettlementRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return d.settler.Settle(ctx, req)
}

func (d *SettlementDispatcher) pushPendingOrLog(req SettlementRequest) {
	if d.rdb == nil {
		slog.Error("realtime settlement queue overflow without redis", "match_id", req.MatchID, "room_id", req.RoomID)
		return
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.rdb.LPush(ctx, settlePendingKey, string(raw)).Err(); err != nil {
		slog.Error("failed to push settlement to redis retry queue", "match_id", req.MatchID, "err", err)
	}
}

func (d *SettlementDispatcher) retryLoop() {
	defer d.wg.Done()
	d.recoverProcessing()
	ticker := time.NewTicker(d.retryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			if d.needsRecover.Swap(false) {
				d.recoverProcessing()
			}
			batchLimit := 32
			lCtx, lCancel := context.WithTimeout(context.Background(), time.Second)
			if n, err := d.rdb.LLen(lCtx, settlePendingKey).Result(); err == nil {
				if n <= 0 {
					lCancel()
					continue
				}
				if int(n) < batchLimit {
					batchLimit = int(n)
				}
			}
			lCancel()
			for i := 0; i < batchLimit; i++ {
				if !d.retryOne() {
					break
				}
				select {
				case <-d.stopCh:
					return
				default:
				}
			}
		}
	}
}

func (d *SettlementDispatcher) recoverProcessing() {
	for {
		select {
		case <-d.stopCh:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := d.rdb.LMove(ctx, settleProcessingKey, settlePendingKey, "RIGHT", "LEFT").Result()
		cancel()
		if err != nil {
			return
		}
	}
}

func (d *SettlementDispatcher) retryOne() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	raw, err := d.rdb.LMove(ctx, settlePendingKey, settleProcessingKey, "RIGHT", "LEFT").Result()
	cancel()
	if err != nil {
		return false
	}
	var req SettlementRequest
	if uErr := json.Unmarshal([]byte(raw), &req); uErr != nil {
		d.lremProcessing(raw)
		return true
	}
	sErr := d.trySettleOnce(req)
	if sErr == nil {
		d.lremProcessing(raw)
		return true
	}
	req.Attempts++
	d.recordFailure(req, sErr)
	if IsPermanentSettleError(sErr) || req.Attempts >= maxSettleRetry {
		if d.pushDeadChecked(req, sErr) {
			d.lremProcessing(raw)
		} else {
			d.needsRecover.Store(true)
		}
		return true
	}
	nextRaw, mErr := json.Marshal(req)
	if mErr != nil {
		return true
	}
	rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
	pushErr := d.rdb.LPush(rCtx, settlePendingKey, string(nextRaw)).Err()
	rCancel()
	if pushErr == nil {
		d.lremProcessing(raw)
	} else {
		d.needsRecover.Store(true)
		slog.Error("failed to requeue settlement to pending; keeping in processing", "match_id", req.MatchID, "err", pushErr)
	}
	return true
}

func (d *SettlementDispatcher) pushDead(req SettlementRequest, sErr error) {
	_ = d.pushDeadChecked(req, sErr)
}

func (d *SettlementDispatcher) pushDeadChecked(req SettlementRequest, sErr error) bool {
	pushed := true
	if d.rdb != nil {
		nextRaw, mErr := json.Marshal(req)
		if mErr != nil {
			pushed = false
		} else {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := d.rdb.LPush(rCtx, settleDeadKey, string(nextRaw)).Err(); err != nil {
				pushed = false
				slog.Error("failed to push dead settlement to redis DLQ", "match_id", req.MatchID, "err", err)
			}
			rCancel()
		}
	}
	if d.tel != nil {
		d.tel.RecordEvent(telemetry.Event{
			GameID:     req.GameID,
			Category:   "realtime_settle",
			Method:     "INTERNAL",
			Path:       "/internal/realtime/settle",
			StatusCode: 500,
			ErrorCode:  "realtime_settle_dead",
			Detail: map[string]any{
				"match_id": req.MatchID,
				"room_id":  req.RoomID,
				"attempts": req.Attempts,
				"error":    sErr.Error(),
			},
		})
	}
	return pushed
}

func (d *SettlementDispatcher) lremProcessing(raw string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = d.rdb.LRem(ctx, settleProcessingKey, 1, raw).Err()
}

func (d *SettlementDispatcher) recordFailure(req SettlementRequest, err error) {
	slog.Error("realtime match settlement failed",
		"match_id", req.MatchID,
		"room_id", req.RoomID,
		"game_id", req.GameID,
		"attempts", req.Attempts,
		"err", err,
	)
	if d.tel != nil {
		d.tel.RecordEvent(telemetry.Event{
			GameID:     req.GameID,
			Category:   "realtime_settle",
			Method:     "INTERNAL",
			Path:       "/internal/realtime/settle",
			StatusCode: 500,
			ErrorCode:  "realtime_settle_failed",
			Detail: map[string]any{
				"match_id": req.MatchID,
				"room_id":  req.RoomID,
				"attempts": req.Attempts,
				"error":    err.Error(),
			},
		})
	}
}

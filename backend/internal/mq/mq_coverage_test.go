package mq

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
)

type spyStats struct {
	dispatched atomic.Int64
	dlq        atomic.Int64
}

func (s *spyStats) RecordOutboxDispatched(n int64) { s.dispatched.Add(n) }
func (s *spyStats) RecordOutboxDLQ()             { s.dlq.Add(1) }

type covOutboxRow struct {
	id          int64
	eventID     string
	topic       string
	key         string
	payload     []byte
	attempts    int64
	nextAttempt int64
	status      string
	lastError   string
}

type covDBState struct {
	mu           sync.Mutex
	queryErr     error
	consumed     map[string]bool
	outbox       []*covOutboxRow
	insertedRows []string
}

type covConnector struct{ st *covDBState }
type covDriver struct{ st *covDBState }
type covConn struct{ st *covDBState }
type covTx struct{ st *covDBState }
type covRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (c *covConnector) Connect(context.Context) (driver.Conn, error) { return &covConn{st: c.st}, nil }
func (c *covConnector) Driver() driver.Driver                        { return &covDriver{st: c.st} }
func (d *covDriver) Open(string) (driver.Conn, error)                { return &covConn{st: d.st}, nil }

func (c *covConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c *covConn) Close() error                        { return nil }
func (c *covConn) Begin() (driver.Tx, error)           { return &covTx{st: c.st}, nil }
func (c *covConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &covTx{st: c.st}, nil
}
func (t *covTx) Commit() error   { return nil }
func (t *covTx) Rollback() error { return nil }

func (r *covRows) Columns() []string { return r.cols }
func (r *covRows) Close() error      { return nil }
func (r *covRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func (c *covConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.queryErr != nil {
		return nil, c.st.queryErr
	}
	if strings.Contains(q, "FROM mq_consumed_events") {
		key := args[0].Value.(string) + ":" + args[1].Value.(string)
		if c.st.consumed[key] {
			return &covRows{cols: []string{"1"}, rows: [][]driver.Value{{int64(1)}}}, nil
		}
		return &covRows{cols: []string{"1"}}, nil
	}
	if strings.Contains(q, "FROM outbox_events") {
		now := args[0].Value.(int64)
		var out [][]driver.Value
		for _, r := range c.st.outbox {
			if r.status == "pending" && r.nextAttempt <= now {
				out = append(out, []driver.Value{r.id, r.eventID, r.topic, r.key, r.payload, r.attempts})
			}
		}
		return &covRows{cols: []string{"id", "event_id", "topic", "partition_key", "payload", "attempts"}, rows: out}, nil
	}
	return nil, errors.New("unexpected query: " + q)
}

func (c *covConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.queryErr != nil {
		return nil, c.st.queryErr
	}
	switch {
	case strings.Contains(q, "INSERT IGNORE INTO outbox_events"):
		eid := args[0].Value.(string)
		c.st.insertedRows = append(c.st.insertedRows, eid)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT IGNORE INTO mq_consumed_events"):
		key := args[0].Value.(string) + ":" + args[1].Value.(string)
		if c.st.consumed[key] {
			return driver.RowsAffected(0), nil
		}
		c.st.consumed[key] = true
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "DELETE FROM mq_consumed_events"):
		key := args[0].Value.(string) + ":" + args[1].Value.(string)
		delete(c.st.consumed, key)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE outbox_events SET next_attempt_at=? WHERE id=? AND status='pending'"):
		nextAt := args[0].Value.(int64)
		id := args[1].Value.(int64)
		now := args[2].Value.(int64)
		for _, r := range c.st.outbox {
			if r.id == id && r.status == "pending" && r.nextAttempt <= now {
				r.nextAttempt = nextAt
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(q, "UPDATE outbox_events SET status='dispatched'"):
		id := args[1].Value.(int64)
		for _, r := range c.st.outbox {
			if r.id == id {
				r.status = "dispatched"
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE outbox_events SET attempts=?"):
		att := args[0].Value.(int64)
		nextAt := args[1].Value.(int64)
		errMsg := args[2].Value.(string)
		id := args[3].Value.(int64)
		for _, r := range c.st.outbox {
			if r.id == id {
				r.attempts = att
				r.nextAttempt = nextAt
				r.lastError = errMsg
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE outbox_events SET status='dlq'"):
		id := args[2].Value.(int64)
		for _, r := range c.st.outbox {
			if r.id == id {
				r.status = "dlq"
			}
		}
		return driver.RowsAffected(1), nil
	}
	return driver.RowsAffected(1), nil
}

func TestInMemoryTransport_RoutingAndDLQ(t *testing.T) {
	tr := NewInMemoryTransport()
	defer tr.Close()

	var got []string
	tr.Register(TopicRewardBatch, func(_ context.Context, m Message) error {
		got = append(got, m.EventID)
		return nil
	})
	if err := tr.Publish(context.Background(), Message{EventID: "e1", Topic: TopicRewardBatch}); err != nil {
		t.Fatalf("publish handled: %v", err)
	}
	if err := tr.Publish(context.Background(), Message{EventID: "e2", Topic: "unhandled.topic"}); !errors.Is(err, ErrNoTopicHandler) {
		t.Fatalf("publish unhandled should return ErrNoTopicHandler, got: %v", err)
	}
	if err := tr.Publish(context.Background(), Message{EventID: "e3", Topic: TopicRewardBatch + ".dlq"}); err != nil {
		t.Fatalf("publish dlq: %v", err)
	}
	if len(got) != 1 || got[0] != "e1" || len(tr.DLQ) != 1 || tr.DLQ[0].EventID != "e3" {
		t.Fatalf("unexpected routing state: got=%v dlq=%v", got, tr.DLQ)
	}
}

func TestEnqueueTx_ValidationAndSuccess(t *testing.T) {
	if err := EnqueueTx(context.Background(), nil, "e1", TopicRewardBatch, "k", map[string]any{"x": 1}); err == nil {
		t.Fatalf("expected error on nil tx")
	}

	st := &covDBState{consumed: map[string]bool{}}
	db := sql.OpenDB(&covConnector{st: st})
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	if err := EnqueueTx(context.Background(), tx, "e-bad", TopicRewardBatch, "k", make(chan int)); err == nil {
		t.Fatalf("expected marshal error for channel payload")
	}
	if err := EnqueueTx(context.Background(), tx, "e-ok", TopicRewardBatch, "sky-island", map[string]any{"ok": true}); err != nil {
		t.Fatalf("enqueue tx failed: %v", err)
	}
	if len(st.insertedRows) != 1 || st.insertedRows[0] != "e-ok" {
		t.Fatalf("expected inserted outbox row e-ok, got %v", st.insertedRows)
	}
}

func TestOutboxRelay_FlushLifecycleAndBackoff(t *testing.T) {
	var nilRelay *OutboxRelay
	if n := nilRelay.FlushOnce(context.Background()); n != 0 {
		t.Fatalf("nil relay flush should return 0, got %d", n)
	}

	stErr := &covDBState{queryErr: errors.New("db down"), consumed: map[string]bool{}}
	dbErr := sql.OpenDB(&covConnector{st: stErr})
	defer dbErr.Close()
	if n := NewOutboxRelay(dbErr, NewInMemoryTransport(), nil).FlushOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 on query error, got %d", n)
	}

	longErr := strings.Repeat("x", 600)
	st := &covDBState{
		consumed: map[string]bool{},
		outbox: []*covOutboxRow{
			{id: 1, eventID: "evt-ok", topic: TopicRewardBatch, key: "g1", payload: []byte(`{"a":1}`), status: "pending"},
			{id: 2, eventID: "evt-fail", topic: TopicOpsEvents, key: "g2", payload: []byte(`{"b":2}`), attempts: 1, status: "pending"},
		},
	}
	db := sql.OpenDB(&covConnector{st: st})
	defer db.Close()

	tr := NewInMemoryTransport()
	dispatched := make(chan string, 2)
	tr.Register(TopicRewardBatch, func(_ context.Context, m Message) error {
		dispatched <- m.EventID
		return nil
	})
	tr.Register(TopicOpsEvents, func(_ context.Context, _ Message) error {
		return errors.New(longErr)
	})

	stats := &spyStats{}
	relay := NewOutboxRelay(db, tr, stats)
	relay.Start()
	defer relay.Stop()
	relay.Wake()

	select {
	case id := <-dispatched:
		if id != "evt-ok" {
			t.Fatalf("unexpected dispatched event %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OutboxRelay dispatch")
	}

	// Give FlushOnce a brief moment to complete DB status updates for both rows.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		okDone := st.outbox[0].status == "dispatched"
		failDone := st.outbox[1].attempts == 2 && len(st.outbox[1].lastError) == 500
		st.mu.Unlock()
		if okDone && failDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.outbox[0].status != "dispatched" || stats.dispatched.Load() != 1 {
		t.Fatalf("expected evt-ok dispatched with stats=1, got status=%s stats=%d", st.outbox[0].status, stats.dispatched.Load())
	}
	if st.outbox[1].attempts != 2 || len(st.outbox[1].lastError) != 500 || st.outbox[1].nextAttempt <= time.Now().Unix()-5 {
		t.Fatalf("expected transient retry backoff + 500-char truncated error, got attempts=%d len=%d", st.outbox[1].attempts, len(st.outbox[1].lastError))
	}
}

func TestKafkaTransport_WriterCacheAndClose(t *testing.T) {
	kt := NewKafkaTransport([]string{"127.0.0.1:9092"})
	w1 := kt.writerFor(TopicRewardBatch)
	w2 := kt.writerFor(TopicRewardBatch)
	w3 := kt.writerFor(TopicOpsEvents)
	if w1 != w2 || w1 == w3 {
		t.Fatalf("expected writer cached per topic")
	}
	if err := kt.Close(); err != nil {
		t.Fatalf("close kafka transport: %v", err)
	}
}

func TestProcessIdempotent_NilDBErrorAndHandlerFailure(t *testing.T) {
	ran, err := ProcessIdempotent(context.Background(), nil, "g", "e", TopicRewardBatch, func() error { return nil })
	if !ran || err != nil {
		t.Fatalf("nil db should execute handler: ran=%v err=%v", ran, err)
	}

	stErr := &covDBState{queryErr: errors.New("select err"), consumed: map[string]bool{}}
	dbErr := sql.OpenDB(&covConnector{st: stErr})
	defer dbErr.Close()
	if _, err := ProcessIdempotent(context.Background(), dbErr, "g", "e", TopicRewardBatch, func() error { return nil }); err == nil {
		t.Fatalf("expected DB query error")
	}

	st := &covDBState{consumed: map[string]bool{}}
	db := sql.OpenDB(&covConnector{st: st})
	defer db.Close()
	if ran, err := ProcessIdempotent(context.Background(), db, "g", "e-fail", TopicRewardBatch, func() error {
		return errors.New("boom")
	}); ran || err == nil {
		t.Fatalf("expected handler failure without marking consumed")
	}
	if st.consumed["g:e-fail"] {
		t.Fatalf("failed handler must not record consumed event")
	}
}

func TestKafkaConsumerGroup_RetryAndDLQ(t *testing.T) {
	var nilCG *KafkaConsumerGroup
	nilCG.Stop()

	st := &covDBState{consumed: map[string]bool{}}
	db := sql.OpenDB(&covConnector{st: st})
	defer db.Close()
	dlqTr := NewInMemoryTransport()
	stats := &spyStats{}

	var attempts atomic.Int32
	cg := &KafkaConsumerGroup{
		dlq:   dlqTr,
		db:    db,
		group: "grp1",
		topic: TopicRemediationBatch,
		stats: stats,
		handler: func(_ context.Context, msg Message) error {
			if msg.EventID == "hdr-retry" && attempts.Add(1) < 2 {
				return errors.New("transient")
			}
			if msg.EventID == "key-dlq" {
				return errors.New("permanent")
			}
			return nil
		},
	}

	// Event ID extracted from header succeeds on retry attempt 2.
	cg.processKafkaMessage(context.Background(), kafka.Message{
		Key:     []byte("partition-key"),
		Value:   []byte(`{"job":"1"}`),
		Headers: []kafka.Header{{Key: "event_id", Value: []byte("hdr-retry")}},
	})
	if attempts.Load() != 2 || !st.consumed["grp1:hdr-retry"] || stats.dlq.Load() != 0 {
		t.Fatalf("unexpected retry outcome: attempts=%d consumed=%v dlq=%d", attempts.Load(), st.consumed, stats.dlq.Load())
	}

	// Fallback to m.Key + permanent failure routes to DLQ after 3 attempts.
	cg.processKafkaMessage(context.Background(), kafka.Message{
		Key:   []byte("key-dlq"),
		Value: []byte(`{"job":"2"}`),
	})
	if stats.dlq.Load() != 1 || len(dlqTr.DLQ) != 1 || dlqTr.DLQ[0].Topic != TopicRemediationBatch+".dlq" || dlqTr.DLQ[0].EventID != "key-dlq" {
		t.Fatalf("expected DLQ routing for key-dlq, got stats=%d dlq=%+v", stats.dlq.Load(), dlqTr.DLQ)
	}

	// deliverUntilHandled retries failed message without skipping offset when DLQ initially fails.
	var dlqCalls atomic.Int32
	flakyDLQ := &flakyTransport{
		fn: func(_ context.Context, _ Message) error {
			if dlqCalls.Add(1) == 1 {
				return errors.New("dlq_unavailable")
			}
			return nil
		},
	}
	cgFlaky := &KafkaConsumerGroup{
		dlq:   flakyDLQ,
		db:    db,
		group: "grp1",
		topic: TopicRemediationBatch,
		stats: stats,
		handler: func(_ context.Context, _ Message) error {
			return errors.New("always_fail")
		},
	}
	if !cgFlaky.deliverUntilHandled(context.Background(), kafka.Message{Key: []byte("key-dlq-flaky"), Value: []byte(`{}`)}, 5*time.Millisecond) {
		t.Fatalf("expected deliverUntilHandled to succeed once DLQ recovers")
	}
	if dlqCalls.Load() != 2 {
		t.Fatalf("expected 2 DLQ attempts before committing, got %d", dlqCalls.Load())
	}
}

type flakyTransport struct {
	fn func(context.Context, Message) error
}

func (f *flakyTransport) Publish(ctx context.Context, msg Message) error { return f.fn(ctx, msg) }
func (f *flakyTransport) Close() error                                   { return nil }

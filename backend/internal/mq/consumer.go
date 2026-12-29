package mq

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
)

// ProcessIdempotent executes handler at most once per (consumerGroup, eventID) using an atomic claim on mq_consumed_events.
func ProcessIdempotent(ctx context.Context, db *sql.DB, consumerGroup, eventID, topic string, fn func() error) (bool, error) {
	if db == nil {
		return true, fn()
	}
	res, err := db.ExecContext(ctx,
		"INSERT IGNORE INTO mq_consumed_events(consumer_group,event_id,topic,consumed_at) VALUES(?,?,?,?)",
		consumerGroup, eventID, topic, time.Now().Unix(),
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if fnErr := fn(); fnErr != nil {
		rCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = db.ExecContext(rCtx,
			"DELETE FROM mq_consumed_events WHERE consumer_group=? AND event_id=?",
			consumerGroup, eventID,
		)
		cancel()
		return false, fnErr
	}
	return true, nil
}

// KafkaConsumerGroup runs a kafka.Reader consumer group with retry + DLQ fallback.
type KafkaConsumerGroup struct {
	reader    *kafka.Reader
	dlq       Transport
	db        *sql.DB
	group     string
	topic     string
	handler   func(context.Context, Message) error
	stats     RelayStats
	stopOnce  sync.Once
	cancel    context.CancelFunc
	doneCh    chan struct{}
}

func StartKafkaConsumerGroup(ctx context.Context, brokers []string, group, topic string, db *sql.DB, dlq Transport, stats RelayStats, handler func(context.Context, Message) error) *KafkaConsumerGroup {
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:        brokers,
		GroupID:        group,
		Topic:          topic,
		MinBytes:       1,
		MaxBytes:       1 << 20,
		CommitInterval: 0,
		StartOffset:    kafka.FirstOffset,
	})
	cCtx, cancel := context.WithCancel(ctx)
	cg := &KafkaConsumerGroup{
		reader:  reader,
		dlq:     dlq,
		db:      db,
		group:   group,
		topic:   topic,
		handler: handler,
		stats:   stats,
		cancel:  cancel,
		doneCh:  make(chan struct{}),
	}
	go cg.run(cCtx)
	return cg
}

func (c *KafkaConsumerGroup) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		c.cancel()
		_ = c.reader.Close()
		<-c.doneCh
	})
}

func (c *KafkaConsumerGroup) run(ctx context.Context) {
	defer close(c.doneCh)
	for {
		m, err := c.reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("kafka_fetch_error", "topic", c.topic, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if c.deliverUntilHandled(ctx, m, 250*time.Millisecond) {
			if err := c.reader.CommitMessages(ctx, m); err != nil && ctx.Err() == nil {
				slog.Warn("kafka_commit_failed", "topic", c.topic, "error", err)
			}
		}
	}
}

func (c *KafkaConsumerGroup) deliverUntilHandled(ctx context.Context, m kafka.Message, baseBackoff time.Duration) bool {
	if baseBackoff <= 0 {
		baseBackoff = 250 * time.Millisecond
	}
	backoff := baseBackoff
	for {
		if c.processKafkaMessage(ctx, m) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
		}
	}
}

func (c *KafkaConsumerGroup) processKafkaMessage(ctx context.Context, m kafka.Message) bool {
	eventID := string(m.Key)
	for _, h := range m.Headers {
		if h.Key == "event_id" && len(h.Value) > 0 {
			eventID = string(h.Value)
			break
		}
	}
	msg := Message{
		EventID: eventID,
		Topic:   c.topic,
		Key:     string(m.Key),
		Payload: m.Value,
	}
	var procErr error
	for attempt := 0; attempt < 3; attempt++ {
		_, procErr = ProcessIdempotent(ctx, c.db, c.group, eventID, c.topic, func() error {
			return c.handler(ctx, msg)
		})
		if procErr == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Duration(100*(1<<attempt)) * time.Millisecond):
		}
	}
	if procErr != nil && c.dlq != nil {
		dlqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		dlqErr := c.dlq.Publish(dlqCtx, Message{
			EventID: eventID,
			Topic:   c.topic + ".dlq",
			Key:     string(m.Key),
			Payload: m.Value,
		})
		cancel()
		if dlqErr != nil {
			slog.Error("kafka_consumer_dlq_publish_failed", "topic", c.topic, "event_id", eventID, "error", dlqErr)
			return false
		}
		if c.stats != nil {
			c.stats.RecordOutboxDLQ()
		}
		slog.Error("kafka_consumer_routed_to_dlq", "topic", c.topic, "event_id", eventID, "error", procErr)
		return true
	}
	return false
}

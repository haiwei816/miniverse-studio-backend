package gamebackend

import (
	"context"
	"miniverse/backend/internal/lock"
	"miniverse/backend/internal/mq"
	"miniverse/backend/internal/redisx"
	"strings"
)

func (s *Service) Initialize() error {
	s.ConcurrentDiagnostics = true
	s.EnforceBans = true
	if s.PersistOpsEvents {
		s.startOpsWriter()
	}
	if strings.TrimSpace(s.RedisAddr) != "" {
		nodeID := random()[:12]
		s.Redis = redisx.OpenWithOptions(s.RedisAddr, s.RedisPassword, s.RedisDB, nodeID)
		if s.Redis != nil && s.Redis.Raw() != nil {
			s.LockStore = lock.NewRedisStore(s.Redis.Raw())
			if s.rate.redisRateLimiter != nil {
				s.rate.redisRateLimiter.SetRedis(s.Redis.Raw())
			}
			s.workers.stopInvalidationSub = s.Redis.StartInvalidationSubscriber(context.Background(), func(ev redisx.InvalidationEvent) {
				switch ev.Kind {
				case "game":
					if s.caches.game != nil {
						if ev.GameID == "" {
							s.caches.game.Clear()
						} else {
							s.caches.game.Delete(ev.GameID)
						}
					}
				case "activity":
					if s.caches.activities != nil {
						if ev.GameID == "" {
							s.caches.activities.Clear()
						} else {
							s.caches.activities.Delete(ev.GameID)
						}
					}
				case "ban":
					if s.caches.ban != nil && ev.PlayerID != "" {
						s.caches.ban.Delete(ev.PlayerID)
					}
				}
			})
		}
	}
	s.initDistributedWorkers()
	if err := s.seedGM(); err != nil {
		return err
	}
	if err := s.seedPlayerPlatform(); err != nil {
		return err
	}
	for _, fn := range s.workers.postInitHooks {
		fn()
	}
	return nil
}

func (s *Service) initDistributedWorkers() {
	if s.DB == nil {
		return
	}
	if len(s.KafkaBrokers) > 0 {
		kt := mq.NewKafkaTransport(s.KafkaBrokers)
		s.MQTransport = kt
		s.OutboxRelay = mq.NewOutboxRelay(s.DB, kt, s.Telemetry)
		s.OutboxRelay.Start()
		cg := mq.StartKafkaConsumerGroup(context.Background(), s.KafkaBrokers, "miniverse-reward-workers", mq.TopicRewardBatch, s.DB, kt, s.Telemetry, s.handleRewardBatchMessage)
		s.workers.kafkaConsumers = append(s.workers.kafkaConsumers, cg)
		for _, ct := range s.workers.customTopics {
			c := mq.StartKafkaConsumerGroup(context.Background(), s.KafkaBrokers, ct.group, ct.topic, s.DB, kt, s.Telemetry, ct.handler)
			s.workers.kafkaConsumers = append(s.workers.kafkaConsumers, c)
		}
	} else {
		mt := mq.NewInMemoryTransport()
		mt.Register(mq.TopicRewardBatch, s.handleRewardBatchMessage)
		for _, ct := range s.workers.customTopics {
			mt.Register(ct.topic, ct.handler)
		}
		s.MQTransport = mt
		s.OutboxRelay = mq.NewOutboxRelay(s.DB, mt, s.Telemetry)
		s.OutboxRelay.Start()
	}
	s.workers.stopSeasonSettler = s.startSeasonAutoSettler()
}

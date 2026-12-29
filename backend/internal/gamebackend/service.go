package gamebackend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"io"
	"log/slog"
	"miniverse/backend/internal/cache"
	"miniverse/backend/internal/httpserver"
	"miniverse/backend/internal/lock"
	"miniverse/backend/internal/mq"
	"miniverse/backend/internal/redisx"
	"miniverse/backend/internal/resilience"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// CustomRequestHandler lets external subsystems (aiops, realtime) plug approval workflows
// into gm_requests without introducing import cycles into gamebackend.
type CustomRequestHandler struct {
	Validate    func(ctx context.Context, gameID string, raw json.RawMessage) error
	ApproveTx   func(ctx context.Context, tx *sql.Tx, gm GM, reqID, reason string, raw json.RawMessage) error
	AfterCommit func(ctx context.Context, gameID string, raw json.RawMessage)
}

type customTopicConsumer struct {
	topic   string
	group   string
	handler func(context.Context, mq.Message) error
}

type rateState struct {
	mu                 sync.Mutex
	limits             map[string]bucket
	nextLimitSweep     time.Time
	authMu             sync.Mutex
	authLimits         map[string]bucket
	nextAuthSweep      time.Time
	authHashes         chan struct{}
	companionMu        sync.Mutex
	companionLimits    map[string]bucket
	nextCompanionSweep time.Time
	companionActive    chan struct{}
	eventMu            sync.Mutex
	eventLimits        map[string]bucket
	nextEventSweep     time.Time
	redisRateLimiter   *resilience.TwoTierLimiter
}

type cacheState struct {
	game       *cache.ShardedLRU[bool]
	gameSF     cache.Group[bool]
	activities *cache.ShardedLRU[[]Activity]
	activitySF cache.Group[[]Activity]
	ban        *cache.ShardedLRU[bool]
	boardSF    cache.Group[boardData]
}

type workerState struct {
	ruleMu              sync.Mutex
	ruleAddr            string
	ruleConn            *grpc.ClientConn
	ruleBreaker         *resilience.CircuitBreaker
	kafkaConsumers      []*mq.KafkaConsumerGroup
	stopInvalidationSub func()
	stopSeasonSettler   func()
	customRequests      map[string]CustomRequestHandler
	customTopics        []customTopicConsumer
	postInitHooks       []func()
}

type opsWriterState struct {
	ch       chan opsEventTask
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	rateMu   sync.Mutex
	rateLog  map[string]int64
}

type Service struct {
	DB                    *sql.DB
	Sandbox               bool
	TrustedProxies        []netip.Prefix
	RuleCoreAddr          string
	SandboxPlatformSecret string
	CompanionChatURL      string
	CompanionAPIKey       string
	CompanionModel        string
	MetricsBearerToken    string
	RedisAddr             string
	RedisPassword         string
	RedisDB               int
	KafkaBrokers          []string
	SteamWebAPIKey        string
	SteamAppIDs           map[string]string
	SteamVerifyOwnership  bool
	SteamAPIBaseURL       string
	SteamHTTPClient       *http.Client
	PersistOpsEvents      bool
	ConcurrentDiagnostics bool
	EnforceBans           bool
	Telemetry             *telemetry.Recorder
	Redis                 *redisx.Client
	LockStore             lock.Store
	MQTransport           mq.Transport
	OutboxRelay           *mq.OutboxRelay
	OpsAgentConfigFn      func() (protocol, url, apiKey, model string)

	rate      rateState
	caches    cacheState
	workers   workerState
	opsWriter opsWriterState
}

func (s *Service) Close() error {
	if s.workers.stopSeasonSettler != nil {
		s.workers.stopSeasonSettler()
	}
	if s.workers.stopInvalidationSub != nil {
		s.workers.stopInvalidationSub()
	}
	for _, cg := range s.workers.kafkaConsumers {
		cg.Stop()
	}
	if s.OutboxRelay != nil {
		s.OutboxRelay.Stop()
	}
	if s.MQTransport != nil {
		_ = s.MQTransport.Close()
	}
	if s.Redis != nil {
		_ = s.Redis.Close()
	}
	s.stopOpsWriter()
	s.workers.ruleMu.Lock()
	defer s.workers.ruleMu.Unlock()
	if s.workers.ruleConn == nil {
		return nil
	}
	err := s.workers.ruleConn.Close()
	s.workers.ruleConn = nil
	s.workers.ruleAddr = ""
	return err
}

type bucket struct {
	start time.Time
	n     int
}
type Problem struct {
	Status int
	Code   string
}

func (p Problem) Error() string { return p.Code }
func bad(s int, c string) error { return Problem{s, c} }
func Bad(s int, c string) error { return Problem{s, c} }
func RandomHex() string         { return random() }
func HashHex(v string) string   { return hash(v) }
func DecodeJSON(r *http.Request, v any) error { return decode(r, v) }
func ReadActivity(raw []byte) (Activity, error) { return readActivity(raw) }

func New(db *sql.DB, sandbox bool) *Service {
	svc := &Service{
		DB:                    db,
		Sandbox:               sandbox,
		RuleCoreAddr:          "rulecore:50051",
		SandboxPlatformSecret: "local-sandbox-not-a-platform-key",
		Telemetry:             telemetry.New(),
		rate: rateState{
			limits:           map[string]bucket{},
			authLimits:       map[string]bucket{},
			authHashes:       make(chan struct{}, 4),
			companionLimits:  map[string]bucket{},
			companionActive:  make(chan struct{}, 16),
			redisRateLimiter: resilience.NewTwoTierLimiter(nil, "mv:rl:api", 600, 10000),
		},
		caches: cacheState{
			game:       cache.NewShardedLRU[bool](1024),
			activities: cache.NewShardedLRU[[]Activity](512),
			ban:        cache.NewShardedLRU[bool](4096),
		},
		workers: workerState{
			ruleBreaker:    resilience.NewCircuitBreaker(5, 3*time.Second),
			customRequests: map[string]CustomRequestHandler{},
		},
		opsWriter: opsWriterState{
			rateLog: map[string]int64{},
		},
	}
	return svc
}

func (s *Service) RegisterRequestKind(kind string, h CustomRequestHandler) {
	if s.workers.customRequests == nil {
		s.workers.customRequests = map[string]CustomRequestHandler{}
	}
	s.workers.customRequests[kind] = h
}

func (s *Service) RegisterMQTopic(topic, group string, fn func(context.Context, mq.Message) error) {
	s.workers.customTopics = append(s.workers.customTopics, customTopicConsumer{
		topic: topic, group: group, handler: fn,
	})
}

func (s *Service) RegisterPostInit(fn func()) {
	if fn != nil {
		s.workers.postInitHooks = append(s.workers.postInitHooks, fn)
	}
}

func (s *Service) DBHandle() *sql.DB                         { return s.DB }
func (s *Service) TelemetryRecorder() *telemetry.Recorder    { return s.Telemetry }
func (s *Service) RedisClient() *redis.Client {
	if s == nil || s.Redis == nil {
		return nil
	}
	return s.Redis.Raw()
}
func (s *Service) IsSandbox() bool                           { return s.Sandbox }
func (s *Service) PersistOps() bool                          { return s.PersistOpsEvents }
func (s *Service) WakeOutbox() {
	if s.OutboxRelay != nil {
		s.OutboxRelay.Wake()
	}
}
func (s *Service) Handle(m *http.ServeMux, path string, f func(*http.Request) (any, error)) {
	s.handle(m, path, f)
}
func (s *Service) HandleRaw(m *http.ServeMux, path string, f func(http.ResponseWriter, *http.Request) (int, error)) {
	s.handleRawWithTimeout(m, path, 10*time.Second, f)
}
func (s *Service) HandleWithTimeout(m *http.ServeMux, path string, timeout time.Duration, f func(*http.Request) (any, error)) {
	s.handleWithTimeout(m, path, timeout, f)
}
func (s *Service) GM(r *http.Request, permission string) (GM, error) {
	return s.gm(r, permission)
}
func (s *Service) GMSession(r *http.Request) (GM, error) { return s.gmSession(r) }
func (s *Service) AuthorizeGM(r *http.Request, permission string) (GM, error) {
	return s.gm(r, permission)
}
func (s *Service) AuthorizeGMGame(ctx context.Context, a GM, game, permission string) (GM, error) {
	return s.authorizeGMGame(ctx, a, game, permission)
}
func (s *Service) ScopePlayer(r *http.Request) (string, string, error) {
	return s.scope(r)
}
func (s *Service) AllowRequest(host string, now time.Time) bool { return s.allowRequest(host, now) }
func (s *Service) ClientIP(r *http.Request) string              { return clientIP(r, s.TrustedProxies) }
func (s *Service) Transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, fn)
}
func (s *Service) CreateGMRequest(ctx context.Context, a GM, id, kind, reason string, payload json.RawMessage) (string, error) {
	return s.createGMRequest(ctx, a, id, kind, reason, payload)
}
func (s *Service) Audit(r *http.Request, tx *sql.Tx, a GM, action, reason string, details any) error {
	return audit(r, tx, a, action, reason, details)
}
func (s *Service) AuditCtx(ctx context.Context, tx *sql.Tx, a GM, action, reason string, details any) error {
	return auditCtx(ctx, tx, a, action, reason, details)
}
func (s *Service) GrantTx(ctx context.Context, tx *sql.Tx, g, p, key, item string, amount int64) error {
	return grant(ctx, tx, g, p, key, item, amount)
}
func (s *Service) InspectServiceHealth(ctx context.Context) map[string]any {
	return s.inspectServiceHealth(ctx)
}
func (s *Service) PlayerDiagnostics(ctx context.Context, game, player string) (map[string]any, error) {
	return s.playerDiagnostics(ctx, game, player)
}
func (s *Service) QueryOpsEvents(ctx context.Context, gameID, playerID, requestID, errorCode, category string, since int64, limit int) ([]telemetry.Event, error) {
	return s.queryOpsEvents(ctx, gameID, playerID, requestID, errorCode, category, since, limit)
}
func (s *Service) TraceRequestByID(ctx context.Context, game, requestID string) (map[string]any, error) {
	return s.traceRequestByID(ctx, game, requestID)
}
func (s *Service) QueryRowsGeneric(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	return s.queryRowsGeneric(ctx, query, args...)
}
func (s *Service) FilterExistingProfiles(ctx context.Context, gameID string, candidates []string) ([]string, error) {
	return s.filterExistingProfiles(ctx, gameID, candidates)
}

// InvalidateGameCache evicts cached active state for a game (or all games when empty).
func (s *Service) InvalidateGameCache(gameID string) {
	if s.caches.game != nil {
		if gameID == "" {
			s.caches.game.Clear()
		} else {
			s.caches.game.Delete(gameID)
		}
	}
	if s.Redis != nil {
		s.Redis.PublishInvalidation(context.Background(), redisx.InvalidationEvent{
			Kind:   "game",
			GameID: gameID,
		})
	}
}

// InvalidateActivitiesCache evicts cached active activity configs for a game.
func (s *Service) InvalidateActivitiesCache(gameID string) {
	if s.caches.activities != nil {
		if gameID == "" {
			s.caches.activities.Clear()
		} else {
			s.caches.activities.Delete(gameID)
		}
	}
	if s.Redis != nil {
		s.Redis.PublishInvalidation(context.Background(), redisx.InvalidationEvent{
			Kind:   "activity",
			GameID: gameID,
		})
	}
}

// InvalidateBanCache evicts local/Redis ban state for player and notifies peer instances.
func (s *Service) InvalidateBanCache(playerID string) {
	if playerID == "" {
		return
	}
	if s.caches.ban != nil {
		s.caches.ban.Delete(playerID)
	}
	if s.Redis != nil && s.Redis.Raw() != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_ = s.Redis.Raw().Del(ctx, "mv:ban:"+playerID).Err()
		cancel()
		s.Redis.PublishInvalidation(context.Background(), redisx.InvalidationEvent{
			Kind:     "ban",
			PlayerID: playerID,
		})
	}
}

func (s *Service) gameActive(ctx context.Context, gameID string) (bool, error) {
	if s.caches.game != nil {
		if active, neg, ok := s.caches.game.Get(gameID); ok {
			if s.Telemetry != nil {
				s.Telemetry.RecordCacheHit()
			}
			if neg {
				return false, nil
			}
			return active, nil
		}
	}
	if s.Telemetry != nil {
		s.Telemetry.RecordCacheMiss()
	}
	active, err, _ := s.caches.gameSF.Do(gameID, func() (bool, error) {
		var active bool
		err := s.DB.QueryRowContext(ctx, "SELECT active FROM games WHERE id=?", gameID).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			if s.caches.game != nil {
				s.caches.game.SetNegative(gameID, 3*time.Second)
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if s.caches.game != nil {
			if active {
				s.caches.game.Set(gameID, true, 5*time.Second)
			} else {
				s.caches.game.Set(gameID, false, 3*time.Second)
			}
		}
		return active, nil
	})
	return active, err
}
func random() string {
	b := make([]byte, 24)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func hash(v string) string { b := sha256.Sum256([]byte(v)); return hex.EncodeToString(b[:]) }
func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 2<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return bad(400, "invalid_json")
	}
	if d.Decode(new(any)) != io.EOF {
		return bad(400, "trailing_json")
	}
	return nil
}

type endpoint func(*http.Request) (any, error)

type reqMetaKey struct{}

type reqMeta struct {
	gameID   string
	playerID string
	cookies  []*http.Cookie
}

func setResponseCookie(r *http.Request, c *http.Cookie) {
	if r == nil || c == nil {
		return
	}
	if meta, ok := r.Context().Value(reqMetaKey{}).(*reqMeta); ok && meta != nil {
		meta.cookies = append(meta.cookies, c)
	}
}

func requireCookieCSRF(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	if r.Header.Get("X-MiniVerse-CSRF") != "1" {
		return bad(403, "csrf_rejected")
	}
	return nil
}

func writeResponseCookies(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		return
	}
	if meta, ok := r.Context().Value(reqMetaKey{}).(*reqMeta); ok && meta != nil {
		for _, c := range meta.cookies {
			http.SetCookie(w, c)
		}
	}
}

func (s *Service) handle(m *http.ServeMux, path string, f endpoint) {
	s.handleWithTimeout(m, path, 10*time.Second, f)
}

func (s *Service) handleWithTimeout(m *http.ServeMux, path string, timeout time.Duration, f endpoint) {
	s.handleRawWithTimeout(m, path, timeout, func(w http.ResponseWriter, r *http.Request) (int, error) {
		w.Header().Set("Content-Type", "application/json")
		v, e := f(r)
		writeResponseCookies(w, r)
		if e != nil {
			return 0, e
		}
		if err := json.NewEncoder(w).Encode(v); err != nil {
			return 0, err
		}
		return http.StatusOK, nil
	})
}

func (s *Service) handleRawWithTimeout(m *http.ServeMux, path string, timeout time.Duration, f func(http.ResponseWriter, *http.Request) (int, error)) {
	m.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		meta := &reqMeta{gameID: r.PathValue("game")}
		ctx = context.WithValue(ctx, reqMetaKey{}, meta)
		r = r.WithContext(ctx)
		host := clientIP(r, s.TrustedProxies)
		if !s.allowRequest(host, time.Now()) {
			elapsed := time.Since(start)
			if s.Telemetry != nil {
				s.Telemetry.RecordRateLimit()
				s.Telemetry.RecordRequest(path, r.Method, 429, elapsed)
			}
			s.recordOpsEvent(r, "rate_limit", 429, "rate_limited", elapsed, meta.playerID, nil)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate_limited"})
			return
		}
		status, e := f(w, r)
		elapsed := time.Since(start)
		if e != nil {
			errStatus, code := 500, "internal_error"
			var p Problem
			if errors.As(e, &p) {
				errStatus, code = p.Status, p.Code
			} else {
				// Do not log raw driver errors: they can contain SQL values or credentials.
				attrs := []any{"path", r.URL.Path, "error_type", fmt.Sprintf("%T", e)}
				if reqID := httpserver.RequestID(r.Context()); reqID != "" {
					attrs = append(attrs, "request_id", reqID)
				}
				var mysqlErr *mysql.MySQLError
				if errors.As(e, &mysqlErr) {
					attrs = append(attrs, "mysql_code", mysqlErr.Number)
				}
				slog.Error("request_failed", attrs...)
			}
			if s.Telemetry != nil {
				s.Telemetry.RecordRequest(path, r.Method, errStatus, elapsed)
				if code == "auth_rate_limited" {
					s.Telemetry.RecordAuthRateLimit()
				}
			}
			if errStatus == 409 || errStatus == 422 || errStatus == 429 || errStatus >= 500 {
				s.recordOpsEvent(r, classifyOpsCategory(errStatus, code), errStatus, code, elapsed, meta.playerID, nil)
			}
			s.recordFailure(r, code)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(errStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
			return
		}
		if status <= 0 {
			status = http.StatusOK
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordRequest(path, r.Method, status, elapsed)
		}
	})
}
func (s *Service) playerToken(r *http.Request) (string, error) {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer "), nil
	}
	c, err := r.Cookie("mv_player_session")
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return "", bad(401, "unauthorized")
	}
	if err := requireCookieCSRF(r); err != nil {
		return "", err
	}
	return strings.TrimSpace(c.Value), nil
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) checkPlayerBan(ctx context.Context, game, player string) error {
	return s.checkPlayerBanWith(ctx, s.DB, game, player)
}

func (s *Service) checkPlayerBanWith(ctx context.Context, q rowQuerier, game, player string) error {
	if !s.EnforceBans || player == "" {
		return nil
	}
	if q == s.DB && game == "" && s.caches.ban != nil {
		if banned, _, ok := s.caches.ban.Get(player); ok && !banned {
			return nil
		}
	}
	if q == s.DB && game == "" && s.Redis != nil && s.Redis.Raw() != nil {
		rCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		val, rErr := s.Redis.Raw().Get(rCtx, "mv:ban:"+player).Result()
		cancel()
		if rErr == nil && val == "0" {
			if s.caches.ban != nil {
				s.caches.ban.Set(player, false, 3*time.Second)
			}
			return nil
		}
	}
	now := time.Now().Unix()
	var n int
	var err error
	if game != "" {
		err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM player_bans WHERE player_id=? AND (game_id='' OR game_id=?) AND (expires_at IS NULL OR expires_at>?)", player, game, now).Scan(&n)
	} else {
		err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM player_bans WHERE player_id=? AND game_id='' AND (expires_at IS NULL OR expires_at>?)", player, now).Scan(&n)
	}
	if err != nil {
		return err
	}
	// Cache only non-banned state so temporary bans (expires_at) lift instantaneously upon expiry.
	if q == s.DB && game == "" && n == 0 {
		if s.caches.ban != nil {
			s.caches.ban.Set(player, false, 3*time.Second)
		}
		if s.Redis != nil && s.Redis.Raw() != nil {
			rCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			_ = s.Redis.Raw().Set(rCtx, "mv:ban:"+player, "0", 15*time.Second).Err()
			cancel()
		}
	}
	if n > 0 {
		return bad(403, "account_suspended")
	}
	return nil
}

func (s *Service) actor(r *http.Request) (string, error) {
	t, err := s.playerToken(r)
	if err != nil {
		return "", err
	}
	var id string
	e := s.DB.QueryRowContext(r.Context(), "SELECT player_id FROM sessions WHERE token_hash=? AND expires_at>?", s.sessionHash(t), time.Now().Unix()).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return "", bad(401, "unauthorized")
	}
	if e != nil {
		return "", e
	}
	if e = s.checkPlayerBan(r.Context(), "", id); e != nil {
		return "", e
	}
	if meta, ok := r.Context().Value(reqMetaKey{}).(*reqMeta); ok && meta != nil {
		meta.playerID = id
	}
	return id, nil
}
func (s *Service) scope(r *http.Request) (string, string, error) {
	g := r.PathValue("game")
	var id string
	var e error
	isGameToken := strings.HasPrefix(r.Header.Get("Authorization"), "Bearer g_")
	if isGameToken {
		id, e = s.gameActor(r, g)
	} else {
		id, e = s.actor(r)
	}
	if e != nil {
		return "", "", e
	}
	if g != "" {
		if e = s.checkPlayerBan(r.Context(), g, id); e != nil {
			return "", "", e
		}
	}
	active, e := s.gameActive(r.Context(), g)
	if e != nil {
		return "", "", e
	}
	if !active {
		return "", "", bad(404, "game_not_found")
	}
	if meta, ok := r.Context().Value(reqMetaKey{}).(*reqMeta); ok && meta != nil {
		meta.gameID = g
		meta.playerID = id
	}
	return g, id, nil
}
func (s *Service) Routes(m *http.ServeMux) {
	s.identityRoutes(m)
	s.savesRoutes(m)
	s.activitiesRoutes(m)
	s.rewardRoutes(m)
	s.mailRoutes(m)
	s.inventoryRoutes(m)
	s.boardRoutes(m)
	s.gmRoutes(m)
	s.overviewRoutes(m)
	s.operationsRoutes(m)
	s.platformRoutes(m)
	s.plannerRoutes(m)
	s.replayRoutes(m)
	s.diagnosticRoutes(m)
	s.companionRoutes(m)
	s.playerPlatformRoutes(m)
	s.opsObservabilityRoutes(m)
}

// ValidatePlayerToken verifies either a platform session token or a game-scoped g_ token
// for non-HTTP transports such as WebSocket real-time rooms.
func (s *Service) ValidatePlayerToken(ctx context.Context, gameID, token string) (string, error) {
	token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
	if token == "" || s.DB == nil {
		return "", bad(401, "unauthorized")
	}
	now := time.Now().Unix()
	var playerID string
	if strings.HasPrefix(token, "g_") {
		var scopeGame string
		err := s.DB.QueryRowContext(ctx,
			"SELECT gs.player_id,gs.game_id FROM game_sessions gs JOIN sessions s ON s.token_hash=gs.parent_hash JOIN companion_contexts cc ON cc.player_id=gs.player_id AND cc.game_id=gs.game_id AND cc.epoch=gs.context_epoch WHERE gs.token_hash=? AND gs.expires_at>? AND s.expires_at>?",
			s.sessionHash(token), now, now,
		).Scan(&playerID, &scopeGame)
		if errors.Is(err, sql.ErrNoRows) {
			return "", bad(401, "unauthorized")
		}
		if err != nil {
			return "", err
		}
		if gameID != "" && scopeGame != gameID {
			return "", bad(403, "game_scope_forbidden")
		}
		if err := s.checkPlayerBan(ctx, gameID, playerID); err != nil {
			return "", err
		}
	} else {
		err := s.DB.QueryRowContext(ctx,
			"SELECT player_id FROM sessions WHERE token_hash=? AND expires_at>?",
			s.sessionHash(token), now,
		).Scan(&playerID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", bad(401, "unauthorized")
		}
		if err != nil {
			return "", err
		}
		if err := s.checkPlayerBan(ctx, "", playerID); err != nil {
			return "", err
		}
		if gameID != "" {
			if err := s.checkPlayerBan(ctx, gameID, playerID); err != nil {
				return "", err
			}
		}
	}
	if gameID != "" {
		active, err := s.gameActive(ctx, gameID)
		if err != nil {
			return "", err
		}
		if !active {
			return "", bad(404, "game_not_found")
		}
	}
	return playerID, nil
}

func (s *Service) filterExistingProfiles(ctx context.Context, gameID string, candidates []string) ([]string, error) {
	if len(candidates) == 0 || s.DB == nil {
		return nil, nil
	}
	existing := make(map[string]bool, len(candidates))
	const chunk = 500
	for i := 0; i < len(candidates); i += chunk {
		end := min(len(candidates), i+chunk)
		part := candidates[i:end]
		placeholders := make([]string, len(part))
		args := make([]any, 0, 1+len(part))
		args = append(args, gameID)
		for idx, pid := range part {
			placeholders[idx] = "?"
			args = append(args, pid)
		}
		rows, err := s.DB.QueryContext(ctx,
			"SELECT player_id FROM profiles WHERE game_id=? AND player_id IN ("+strings.Join(placeholders, ",")+")",
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				rows.Close()
				return nil, err
			}
			existing[pid] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	out := make([]string, 0, len(existing))
	for _, pid := range candidates {
		if existing[pid] {
			out = append(out, pid)
		}
	}
	return out, nil
}
func (s *Service) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	for attempt := 0; attempt < 10; attempt++ {
		err := s.attempt(ctx, fn)
		var me *mysql.MySQLError
		if !errors.As(err, &me) || (me.Number != 1213 && me.Number != 1205) {
			return err
		}
		if s.Telemetry != nil {
			s.Telemetry.RecordDeadlockRetry()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
	return bad(503, "transaction_busy")
}
func (s *Service) attempt(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = fn(tx); e != nil {
		return e
	}
	return tx.Commit()
}

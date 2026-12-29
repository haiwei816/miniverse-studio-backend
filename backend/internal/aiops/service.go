package aiops

import (
	"context"
	"database/sql"
	"encoding/json"
	"miniverse/backend/internal/aigateway"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/mq"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"strings"
	"sync"
	"time"
)

// BackendPort defines the narrow boundary through which AI Ops reads diagnostics,
// creates dual-approval requests, and hooks async Outbox consumers.
type BackendPort interface {
	DBHandle() *sql.DB
	TelemetryRecorder() *telemetry.Recorder
	IsSandbox() bool
	PersistOps() bool
	WakeOutbox()
	Handle(m *http.ServeMux, path string, f func(*http.Request) (any, error))
	HandleWithTimeout(m *http.ServeMux, path string, timeout time.Duration, f func(*http.Request) (any, error))
	GMSession(r *http.Request) (gamebackend.GM, error)
	AuthorizeGM(r *http.Request, permission string) (gamebackend.GM, error)
	AuthorizeGMGame(ctx context.Context, gm gamebackend.GM, game, permission string) (gamebackend.GM, error)
	AllowRequest(host string, now time.Time) bool
	ClientIP(r *http.Request) string
	Transaction(ctx context.Context, fn func(*sql.Tx) error) error
	CreateGMRequest(ctx context.Context, a gamebackend.GM, id, kind, reason string, payload json.RawMessage) (string, error)
	Audit(r *http.Request, tx *sql.Tx, a gamebackend.GM, action, reason string, details any) error
	AuditCtx(ctx context.Context, tx *sql.Tx, a gamebackend.GM, action, reason string, details any) error
	GrantTx(ctx context.Context, tx *sql.Tx, g, p, key, item string, amount int64) error
	InspectServiceHealth(ctx context.Context) map[string]any
	PlayerDiagnostics(ctx context.Context, game, player string) (map[string]any, error)
	QueryOpsEvents(ctx context.Context, gameID, playerID, requestID, errorCode, category string, since int64, limit int) ([]telemetry.Event, error)
	TraceRequestByID(ctx context.Context, game, requestID string) (map[string]any, error)
	QueryRowsGeneric(ctx context.Context, query string, args ...any) ([]map[string]any, error)
	FilterExistingProfiles(ctx context.Context, gameID string, candidates []string) ([]string, error)
	RegisterRequestKind(kind string, h gamebackend.CustomRequestHandler)
	RegisterMQTopic(topic, group string, fn func(context.Context, mq.Message) error)
	RegisterPostInit(fn func())
	RecordAIGatewayAudit(ctx context.Context, rec aigateway.AuditRecord)
}

// RealtimePort connects AI Ops to the stateful Real-Time Runtime when mounted.
type RealtimePort interface {
	InspectRealtime(ctx context.Context, gameID string) map[string]any
	RequestInstanceDrain(ctx context.Context, instanceID, reason string) error
}

// TelemetryPort connects AI Ops to the Steam P2P telemetry & feedback subsystem when mounted.
type TelemetryPort interface {
	TelemetryOverview(ctx context.Context, gameID, clientVersion string, since, until int64) (map[string]any, error)
	ListPlayerFeedback(ctx context.Context, gameID, category, status, clientVersion string, limit, offset int) ([]map[string]any, error)
}

type OpsAgentInitConfig struct {
	Protocol  string
	URL       string
	APIKey    string
	Model     string
	SecretKey []byte
}

// Service owns MCP tools, the Ops Agent runner, and the Controlled Remediation Workbench.
type Service struct {
	Backend           BackendPort
	Realtime          RealtimePort
	Telemetry         TelemetryPort
	OpsAgentSecretKey []byte

	opsMu           sync.RWMutex
	opsProtocol     string
	opsURL          string
	opsAPIKey       string
	opsModel        string
	opsKeyPersisted bool
	opsKeySource    string
	opsActive       chan struct{}
}

func New(backend BackendPort, cfg OpsAgentInitConfig) *Service {
	keySource := ""
	if strings.TrimSpace(cfg.APIKey) != "" {
		keySource = "environment"
	}
	svc := &Service{
		Backend:           backend,
		OpsAgentSecretKey: cfg.SecretKey,
		opsProtocol:       cfg.Protocol,
		opsURL:            cfg.URL,
		opsAPIKey:         cfg.APIKey,
		opsModel:          cfg.Model,
		opsKeyPersisted:   false,
		opsKeySource:      keySource,
		opsActive:         make(chan struct{}, 8),
	}
	if backend != nil {
		svc.registerRemediationHooks()
		backend.RegisterPostInit(svc.loadPersistedOpsAgentConfig)
	}
	return svc
}

func (s *Service) Routes(m *http.ServeMux) {
	s.remediationRoutes(m)
	s.mcpRoutes(m)
	s.opsAgentRoutes(m)
}

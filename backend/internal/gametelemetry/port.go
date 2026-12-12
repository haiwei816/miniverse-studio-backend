package gametelemetry

import (
	"context"
	"database/sql"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/telemetry"
	"net/http"

	"github.com/redis/go-redis/v9"
)

// BackendPort narrows gametelemetry's dependency on Game Backend.
type BackendPort interface {
	DBHandle() *sql.DB
	RedisClient() *redis.Client
	TelemetryRecorder() *telemetry.Recorder
	Handle(m *http.ServeMux, path string, f func(*http.Request) (any, error))
	HandleRaw(m *http.ServeMux, path string, f func(http.ResponseWriter, *http.Request) (int, error))
	ScopePlayer(r *http.Request) (string, string, error)
	GM(r *http.Request, permission string) (gamebackend.GM, error)
	Transaction(ctx context.Context, fn func(*sql.Tx) error) error
	Audit(r *http.Request, tx *sql.Tx, a gamebackend.GM, action, reason string, details any) error
}

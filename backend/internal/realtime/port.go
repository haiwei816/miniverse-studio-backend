package realtime

import (
	"context"
	"miniverse/backend/internal/gamebackend"
	"miniverse/backend/internal/telemetry"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
)

// BackendPort narrows realtime's dependency on Game Backend to an explicit interface.
type BackendPort interface {
	Handle(m *http.ServeMux, path string, f func(*http.Request) (any, error))
	ScopePlayer(r *http.Request) (string, string, error)
	AuthorizeGM(r *http.Request, permission string) (gamebackend.GM, error)
	AuthorizeGMGame(ctx context.Context, a gamebackend.GM, game, permission string) (gamebackend.GM, error)
	AllowRequest(host string, now time.Time) bool
	ClientIP(r *http.Request) string
	SettleRealtimeMatch(ctx context.Context, in gamebackend.RealtimeMatchSettlement) (bool, error)
	TelemetryRecorder() *telemetry.Recorder
	RedisClient() *redis.Client
}

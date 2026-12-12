package gamebackend

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type steamPlatformFixture struct {
	mu         sync.Mutex
	nonces     map[string]int64
	identities map[string]string // channel|app|subject -> player_id
	sessions   map[string]string
}

type steamPlatConn struct{ f *steamPlatformFixture }
type steamPlatDriver struct{}
type steamPlatTx struct{}
type steamPlatRows struct {
	cols   []string
	values [][]driver.Value
	at     int
}

func (f *steamPlatformFixture) Connect(context.Context) (driver.Conn, error) {
	return &steamPlatConn{f: f}, nil
}
func (f *steamPlatformFixture) Driver() driver.Driver        { return steamPlatDriver{} }
func (steamPlatDriver) Open(string) (driver.Conn, error)     { return nil, errors.New("use connector") }
func (*steamPlatConn) Prepare(string) (driver.Stmt, error)   { return nil, errors.New("unsupported") }
func (*steamPlatConn) Close() error                          { return nil }
func (*steamPlatConn) Begin() (driver.Tx, error)             { return steamPlatTx{}, nil }
func (steamPlatTx) Commit() error                            { return nil }
func (steamPlatTx) Rollback() error                          { return nil }
func (r *steamPlatRows) Columns() []string                   { return r.cols }
func (*steamPlatRows) Close() error                          { return nil }
func (r *steamPlatRows) Next(dest []driver.Value) error {
	if r.at >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.at])
	r.at++
	return nil
}

func (c *steamPlatConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	switch {
	case strings.Contains(q, "SELECT active FROM games WHERE id=?"):
		if args[0].Value.(string) == "sky-island" {
			return &steamPlatRows{cols: []string{"active"}, values: [][]driver.Value{{true}}}, nil
		}
		return &steamPlatRows{cols: []string{"active"}}, nil
	case strings.Contains(q, "SELECT player_id FROM platform_identities"):
		key := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if pid, ok := c.f.identities[key]; ok {
			return &steamPlatRows{cols: []string{"player_id"}, values: [][]driver.Value{{pid}}}, nil
		}
		return &steamPlatRows{cols: []string{"player_id"}}, nil
	case strings.Contains(q, "SELECT player_id FROM sessions"):
		if pid, ok := c.f.sessions[args[0].Value.(string)]; ok {
			return &steamPlatRows{cols: []string{"player_id"}, values: [][]driver.Value{{pid}}}, nil
		}
		return &steamPlatRows{cols: []string{"player_id"}}, nil
	default:
		return nil, errors.New("unexpected query: " + q)
	}
}

func (c *steamPlatConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	switch {
	case strings.HasPrefix(q, "INSERT IGNORE INTO platform_nonces"):
		nonce := args[0].Value.(string)
		if _, dup := c.f.nonces[nonce]; dup {
			return driver.RowsAffected(0), nil
		}
		c.f.nonces[nonce] = args[1].Value.(int64)
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO accounts"):
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO platform_identities"):
		key := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		c.f.identities[key] = args[3].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO sessions"):
		c.f.sessions[args[0].Value.(string)] = args[1].Value.(string)
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected exec: " + q)
	}
}

func TestSteamPlatformLoginOutsideSandbox(t *testing.T) {
	owns := true
	steamMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ISteamUserAuth/AuthenticateUserTicket/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"params": map[string]any{
						"result":  "OK",
						"steamid": "76561198000000777",
					},
				},
			})
		case "/ISteamUser/CheckAppOwnership/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"appownership": map[string]any{"ownsapp": owns},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer steamMock.Close()

	fixture := &steamPlatformFixture{
		nonces:     map[string]int64{},
		identities: map[string]string{},
		sessions:   map[string]string{},
	}
	db := sql.OpenDB(fixture)
	defer db.Close()

	s := New(db, false)
	s.SteamWebAPIKey = "steam-prod-key"
	s.SteamAppIDs = map[string]string{"sky-island": "480"}
	s.SteamVerifyOwnership = true
	s.SteamAPIBaseURL = steamMock.URL
	s.SteamHTTPClient = steamMock.Client()

	mux := http.NewServeMux()
	s.Routes(mux)

	req := httptest.NewRequest("POST", "/v1/platform/steam/login", strings.NewReader(`{"game_id":"sky-island","ticket":"steam-ticket-abc"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 steam login, got %d %s", rec.Code, rec.Body.String())
	}
	var loginResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil {
		t.Fatal(err)
	}
	if loginResp["adapter"] != "steam" || loginResp["real_platform"] != "verified" || loginResp["access_token"] == "" {
		t.Fatalf("unexpected login response: %+v", loginResp)
	}

	// Replaying the exact same ticket must fail with 409 platform_proof_replayed.
	replayReq := httptest.NewRequest("POST", "/v1/platform/steam/login", strings.NewReader(`{"game_id":"sky-island","ticket":"steam-ticket-abc"}`))
	replayRec := httptest.NewRecorder()
	mux.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != 409 || !strings.Contains(replayRec.Body.String(), "platform_proof_replayed") {
		t.Fatalf("expected 409 replay, got %d %s", replayRec.Code, replayRec.Body.String())
	}

	// Missing ownership returns 403 steam_ownership_required.
	owns = false
	noOwnReq := httptest.NewRequest("POST", "/v1/platform/steam/login", strings.NewReader(`{"game_id":"sky-island","ticket":"steam-ticket-no-own"}`))
	noOwnRec := httptest.NewRecorder()
	mux.ServeHTTP(noOwnRec, noOwnReq)
	if noOwnRec.Code != 403 || !strings.Contains(noOwnRec.Body.String(), "steam_ownership_required") {
		t.Fatalf("expected 403 ownership required, got %d %s", noOwnRec.Code, noOwnRec.Body.String())
	}

	// Upstream Steam API unreachable maps to 502 platform_provider_unavailable, not 401.
	steamMock.Close()
	downReq := httptest.NewRequest("POST", "/v1/platform/steam/login", strings.NewReader(`{"game_id":"sky-island","ticket":"steam-ticket-down"}`))
	downRec := httptest.NewRecorder()
	mux.ServeHTTP(downRec, downReq)
	if downRec.Code != 502 || !strings.Contains(downRec.Body.String(), "platform_provider_unavailable") {
		t.Fatalf("expected 502 platform_provider_unavailable, got %d %s", downRec.Code, downRec.Body.String())
	}
}

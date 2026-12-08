package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/config"
	"github.com/nexspence-oss/nexspence/internal/logger"
)

// newRouterWithTokenSwitch builds the real router with the "Basic auth needs
// an API token" switch on or off. The database is unreachable: only the
// handlers that read from it need one, and the artifact middleware refuses
// before any of them runs.
func newRouterWithTokenSwitch(t *testing.T, requireAPIToken bool) http.Handler {
	t.Helper()
	cfg := &config.Config{}
	cfg.Storage.DefaultType = "local"
	cfg.Storage.Local.BasePath = t.TempDir()
	cfg.Scan.Enabled = false
	cfg.Auth.RateLimitEnabled = false
	cfg.HTTP.MaxBodyMB = 1
	cfg.Auth.RequireAPITokenForBasicAuth = requireAPIToken

	pool, err := pgxpool.New(context.Background(),
		"postgres://nope:nope@127.0.0.1:1/nope?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// The router starts background schedulers; the context ends them again.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return NewRouter(ctx, cfg, pool, logger.New("error", "json"), "test")
}

// Which routes an operator protects is decided in the router, not in the
// handler, so this test drives the real one: with the switch on, every
// artifact surface refuses a domain password and says what it wants instead.
func TestRouter_RequireAPIToken_ArtifactRoutesRefuseRealPassword(t *testing.T) {
	h := newRouterWithTokenSwitch(t, true)

	for _, path := range []string{
		"/repository/maven/org/x.jar",
		"/v2/",
		"/v2/token",
		"/v2/_catalog",
		"/v2/repository/maven/manifests/latest",
		"/v2/maven/blobs/sha256:abc",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetBasicAuth("alice", "domain-pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)
		assert.Contains(t, rec.Body.String(), "requires an API token", path)
	}
}

// The switch must not reach the Web UI login or the management API: that is
// where a user creates and revokes the API tokens in the first place (#851).
//
// The database is unreachable in this test, so neither request can succeed —
// but both must fail as an ordinary credential check, not as the token
// refusal: that difference is the whole point.
func TestRouter_RequireAPIToken_ManagementSurfaceKeepsTheRealPassword(t *testing.T) {
	h := newRouterWithTokenSwitch(t, true)

	login := httptest.NewRequest(http.MethodPost, "/api/v1/login",
		strings.NewReader(`{"username":"alice","password":"domain-pw"}`))
	login.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, login)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid credentials")
	assert.NotContains(t, rec.Body.String(), "requires an API token")

	status := httptest.NewRequest(http.MethodGet, "/service/rest/v1/status", nil)
	status.SetBasicAuth("alice", "domain-pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, status)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid credentials")
	assert.NotContains(t, rec.Body.String(), "requires an API token")
}

// With the switch off nothing changes: the artifact routes take the domain
// password and check it, exactly as before.
func TestRouter_TokenSwitchOff_ArtifactRoutesAcceptRealPassword(t *testing.T) {
	h := newRouterWithTokenSwitch(t, false)

	req := httptest.NewRequest(http.MethodGet, "/v2/token", nil)
	req.SetBasicAuth("alice", "domain-pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// The password is verified and fails on the unreachable database — the
	// point is that it is verified at all, and not refused with the token
	// hint.
	assert.Contains(t, rec.Body.String(), "invalid credentials")
	assert.NotContains(t, rec.Body.String(), "requires an API token")
}

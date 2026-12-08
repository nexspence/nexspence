package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/nexspence-oss/nexspence/internal/api/handlers"
	"github.com/nexspence-oss/nexspence/internal/auth"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/repository"
	"github.com/nexspence-oss/nexspence/internal/service"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// noPrivilegeRBACRepo grants nothing: access in these tests comes from the
// repository's allow_anonymous flag, not from a privilege.
type noPrivilegeRBACRepo struct{}

func (noPrivilegeRBACRepo) GetUserPrivilegesWithSelectors(context.Context, string) ([]repository.PrivilegeWithSelector, error) {
	return nil, nil
}

// artifactRouter wires the artifact surface the way the router does: the
// /repository/* route behind OptionalAuth and RBAC, the /v2/ ping behind
// DockerV2Auth and the /v2/token exchange behind DockerToken.
func artifactRouter(t *testing.T, userSvc *service.UserService, tokenSvc *service.TokenService, requireAPIToken bool, log *zap.SugaredLogger) *gin.Engine {
	t.Helper()
	issuer := auth.NewService(testSecret, 24, bcryptCostTest)
	repoRepo := testutil.NewRepoRepo(&domain.Repository{
		Name: "maven", Format: domain.FormatMaven2, Online: true, AllowAnonymous: true,
	})
	rbacSvc := service.NewRBACService(noPrivilegeRBACRepo{}, repoRepo, zap.NewNop().Sugar(), true)

	r := gin.New()
	repo := r.Group("/repository/:repoName",
		handlers.OptionalAuth(userSvc, tokenSvc, nil, log, requireAPIToken),
		handlers.RBACMiddleware(rbacSvc, repoRepo))
	repo.Any("/*path", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"user":   c.GetString("username"),
			"scopes": c.GetStringSlice("tokenScopes"),
		})
	})
	r.GET("/v2/", handlers.DockerV2Auth(userSvc, tokenSvc, nil, log, requireAPIToken))
	tokenH := handlers.DockerToken(issuer, userSvc, tokenSvc, true, 24*time.Hour, nil, log, requireAPIToken)
	r.GET("/v2/token", tokenH)
	r.POST("/v2/token", tokenH) // containerd / BuildKit try the OAuth2 POST first
	return r
}

func basicRequest(path, username, password string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetBasicAuth(username, password)
	return req
}

// ── the switch off: nothing changes ────────────────────────────

// The switch is off by default, so an existing deployment keeps accepting the
// real password on the artifact routes — no install may change behavior
// without an operator asking for it.
func TestOptionalAuth_TokenSwitchOff_RealPasswordStillAuthenticates(t *testing.T) {
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := artifactRouter(t, svc, nil, false, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "alice", "domain-pw"))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"user":"alice"`)
}

// The management API's read surface runs the same middleware as the artifact
// routes, but without the switch: the Web UI is where a user creates and
// revokes the API tokens in the first place.
func TestOptionalAuth_ManagementSurface_RealPasswordStillAuthenticates(t *testing.T) {
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := gin.New()
	r.Use(handlers.OptionalAuth(svc, nil, nil, nil, false))
	r.GET("/api/v1/repositories", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"user": c.GetString("username")})
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/api/v1/repositories", "alice", "domain-pw"))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"user":"alice"`)
}

// ── the switch on: only an API token is a credential ───────────

// A domain password on an artifact route is refused, and the refusal names
// the token prefix so the operator knows what to put in ~/.m2/settings.xml.
func TestOptionalAuth_TokenSwitchOn_RealPasswordRefused(t *testing.T) {
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "alice", "domain-pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.JSONEq(t,
		`{"error":"basic auth on this endpoint requires an API token (nxs_*)"}`,
		w.Body.String())
}

// A token that was sent and refused is a different answer from a password
// that is not a token at all. A client with an expired or revoked token has
// a token: telling it that it needs one sends it looking in the wrong place,
// and the two failures need different fixes.
func TestOptionalAuth_TokenSwitchOn_InvalidTokenIsNotAPasswordRefusal(t *testing.T) {
	userSvc, tokenSvc, _ := scopedTokenSetup(t, []string{"read"})
	r := artifactRouter(t, userSvc, tokenSvc, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "dev", "nxs_not_a_real_token"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.JSONEq(t, `{"error":"invalid or expired token"}`, w.Body.String(),
		"a refused token must not be reported as a missing one")
	assert.NotContains(t, w.Body.String(), "requires an API token",
		"the client already sent a token")
}

// An API token keeps working on the artifact surface, scopes included.
func TestOptionalAuth_TokenSwitchOn_APITokenAccepted_WithScopes(t *testing.T) {
	userSvc, tokenSvc, raw := scopedTokenSetup(t, []string{"read"})
	r := artifactRouter(t, userSvc, tokenSvc, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "dev", raw))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"user":"dev"`)
	assert.Contains(t, w.Body.String(), `"scopes":["read"]`)

	// The scopes still cap what the token may do: a read-only token cannot
	// write, exactly as before the switch.
	put := httptest.NewRequest(http.MethodPut, "/repository/maven/org/x.jar", nil)
	put.SetBasicAuth("dev", raw)
	pw := httptest.NewRecorder()
	r.ServeHTTP(pw, put)
	assert.Equal(t, http.StatusForbidden, pw.Code)
}

// The switch is about which credential may be used, not about whether one is
// required: an anonymous request to a repository that allows anonymous access
// is still served.
func TestOptionalAuth_TokenSwitchOn_AnonymousRequestStillServed(t *testing.T) {
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	req := httptest.NewRequest(http.MethodGet, "/repository/maven/org/x.jar", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), `"user":"alice"`)
}

// A JWT is a Bearer credential and is unaffected: the Web UI and the docker
// client keep working with one.
func TestOptionalAuth_TokenSwitchOn_BearerStillWorks(t *testing.T) {
	user := activeUser("alice", "domain-pw")
	svc := newUserSvc(user)
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	req := httptest.NewRequest(http.MethodGet, "/repository/maven/org/x.jar", nil)
	req.Header.Set("Authorization", "Bearer "+bearerToken(svc, "alice"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"user":"alice"`)
}

// A throttled account must not be a way around the switch: without this the
// request would degrade to the anonymous identity and be served.
func TestOptionalAuth_TokenSwitchOn_ThrottledAccountRefused(t *testing.T) {
	guard := testGuard()
	svc := newUserSvc(activeUser("dave", "pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())
	// The account is already in its penalty window (failed elsewhere, e.g. on
	// the login endpoint).
	for range 3 {
		guard.RecordFailure(testContext(), "dave")
	}
	require.Positive(t, guard.RetryAfter(testContext(), "dave"))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "dave", "pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code,
		"a throttled account must be refused, not degraded to anonymous")
	assert.Contains(t, w.Body.String(), "requires an API token")
}

// The refusal is an audit event: who tried and where.
func TestOptionalAuth_TokenSwitchOn_RefusalIsLogged(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.New(core).Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/repository/maven/org/x.jar", "alice", "domain-pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	entries := logs.FilterMessageSnippet("API token required").All()
	require.Len(t, entries, 1, "the refusal must leave a trace")
	assert.Equal(t, "alice", entries[0].ContextMap()["username"])
	assert.Equal(t, "/repository/maven/org/x.jar", entries[0].ContextMap()["path"])
}

// The same for the exchange `docker login` talks to: the operator has to see
// who tried to log in with a domain password.
func TestDockerToken_TokenSwitchOn_RefusalIsLogged(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	svc := newUserSvc(activeUser("guy", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.New(core).Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/token", "guy", "domain-pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	entries := logs.FilterMessageSnippet("API token required").All()
	require.Len(t, entries, 1, "the refusal must leave a trace")
	assert.Equal(t, "guy", entries[0].ContextMap()["username"])
	assert.Equal(t, "/v2/token", entries[0].ContextMap()["path"])
}

// ── the docker surface ─────────────────────────────────────────

// The /v2/ ping refuses a domain password the same way, and still points the
// client at the token endpoint.
func TestDockerV2Auth_TokenSwitchOn_RealPasswordRefused(t *testing.T) {
	svc := newUserSvc(activeUser("alice", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/", "alice", "domain-pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "requires an API token")
	assert.Contains(t, w.Header().Values("WWW-Authenticate")[0], "Bearer realm=")
}

// An API token still answers the ping.
func TestDockerV2Auth_TokenSwitchOn_APITokenAccepted(t *testing.T) {
	userSvc, tokenSvc, raw := scopedTokenSetup(t, nil)
	r := artifactRouter(t, userSvc, tokenSvc, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/", "dev", raw))

	assert.Equal(t, http.StatusOK, w.Code)
}

// `docker login` posts the typed password to /v2/token: a domain password
// must fail there, with the token hint rather than "invalid credentials".
func TestDockerToken_TokenSwitchOn_DomainPasswordRefused(t *testing.T) {
	svc := newUserSvc(activeUser("guy", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/token", "guy", "domain-pw"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "requires an API token")
	assert.Contains(t, w.Body.String(), "nxs_")
	assert.NotContains(t, w.Body.String(), "invalid credentials")
}

// A token that was sent and refused is reported as such, not as a password
// that was not a token: `docker login` with a stale token must not be told to
// look for a token it already has.
func TestDockerToken_TokenSwitchOn_InvalidTokenIsNotAPasswordRefusal(t *testing.T) {
	userSvc, tokenSvc, _ := scopedTokenSetup(t, nil)
	r := artifactRouter(t, userSvc, tokenSvc, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/token", "dev", "nxs_not_a_real_token"))

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.JSONEq(t, `{"error":"invalid or expired token"}`, w.Body.String())
	assert.NotContains(t, w.Body.String(), "requires an API token")
}

// containerd and BuildKit send the credentials as form fields instead.
func TestDockerToken_TokenSwitchOn_FormPasswordRefused(t *testing.T) {
	svc := newUserSvc(activeUser("guy", "domain-pw"))
	r := artifactRouter(t, svc, nil, true, zap.NewNop().Sugar())

	req := httptest.NewRequest(http.MethodPost, "/v2/token",
		strings.NewReader("grant_type=password&username=guy&password=domain-pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "requires an API token")
}

// `docker login` with an API token keeps working: the exchange mints the JWT
// the client then uses, and that JWT is a Bearer credential the registry
// routes accept.
func TestDockerToken_TokenSwitchOn_APITokenExchangesForJWT(t *testing.T) {
	userSvc, tokenSvc, raw := scopedTokenSetup(t, nil)
	r := artifactRouter(t, userSvc, tokenSvc, true, zap.NewNop().Sugar())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, basicRequest("/v2/token", "dev", raw))
	require.Equal(t, http.StatusOK, w.Code)

	var body struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.NotEmpty(t, body.Token)

	ping := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	ping.Header.Set("Authorization", "Bearer "+body.Token)
	pw := httptest.NewRecorder()
	r.ServeHTTP(pw, ping)
	assert.Equal(t, http.StatusOK, pw.Code)

	art := httptest.NewRequest(http.MethodGet, "/repository/maven/org/x.jar", nil)
	art.Header.Set("Authorization", "Bearer "+body.Token)
	aw := httptest.NewRecorder()
	r.ServeHTTP(aw, art)
	assert.Equal(t, http.StatusOK, aw.Code)
}

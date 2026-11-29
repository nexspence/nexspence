package repoproxy_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
)

// A mirror that refuses the request answers differently depending on who asks.
// Straight at the proxy, the upstream's own status is the answer: a client
// that asked a mirror directly must learn that the mirror refused. As a member
// of a group, the same refusal means the member could not answer, and a member
// that could not answer must not decide what the group serves (#847).

func refusingUpstream(t *testing.T, status int) *httptest.Server {
	t.Helper()
	useUnguardedUpstream(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("refused"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestServeGET_UpstreamRefusalIsRelayedToADirectClient(t *testing.T) {
	up := refusingUpstream(t, http.StatusUnauthorized)
	repo := proxyRepo("p", up.URL)
	d := makeDeps(repo)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/file.jar", nil)
	require.NoError(t, repoproxy.ServeGET(c, d, repo, "/file.jar", "", base.Coords{}, "application/java-archive", 0))
	c.Writer.WriteHeaderNow()

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	_, marked := c.Get(formats.UpstreamFailureKey)
	assert.False(t, marked, "a direct request is not a group fan-out — nothing is marked")
}

func TestServeGET_UpstreamRefusalIsAMissInsideAGroup(t *testing.T) {
	up := refusingUpstream(t, http.StatusUnauthorized)
	repo := proxyRepo("p", up.URL)
	d := makeDeps(repo)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/file.jar", nil)
	c.Set(formats.GroupMemberKey, true)
	require.NoError(t, repoproxy.ServeGET(c, d, repo, "/file.jar", "", base.Coords{}, "application/java-archive", 0))
	c.Writer.WriteHeaderNow()

	assert.Equal(t, http.StatusNotFound, w.Code, "the member could not answer — that is a miss")
	status, marked := c.Get(formats.UpstreamFailureKey)
	assert.True(t, marked, "the group must be able to say what broke")
	assert.Equal(t, http.StatusUnauthorized, status)
}

func TestServeGET_UpstreamNotFoundIsAMissEitherWay(t *testing.T) {
	up := refusingUpstream(t, http.StatusNotFound)
	repo := proxyRepo("p", up.URL)
	d := makeDeps(repo)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/file.jar", nil)
	c.Set(formats.GroupMemberKey, true)
	require.NoError(t, repoproxy.ServeGET(c, d, repo, "/file.jar", "", base.Coords{}, "application/java-archive", 0))
	c.Writer.WriteHeaderNow()

	assert.Equal(t, http.StatusNotFound, w.Code)
	_, marked := c.Get(formats.UpstreamFailureKey)
	assert.False(t, marked, "a mirror that has no such file is not a failure")
}

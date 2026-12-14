package helm

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A member with nothing stored whose upstream hangs does not hold the group's
// first answer past groupBuildWait: it is left out, and the members that
// answered are served.
func TestGroupIndex_HangingMemberDoesNotHoldFirstBuild(t *testing.T) {
	prev := groupBuildWait
	groupBuildWait = 200 * time.Millisecond
	t.Cleanup(func() { groupBuildWait = prev })

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  alpha:\n  - name: alpha\n    version: 1.0.0\n"))
	}))
	t.Cleanup(fast.Close)
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hanging.Close)
	t.Cleanup(func() { close(release) })

	proxy := func(name, remote string) *domain.Repository {
		return &domain.Repository{ID: name, Name: name, Format: "helm", Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": remote}}
	}
	members := []*domain.Repository{proxy("fast", fast.URL), proxy("hanging", hanging.URL)}
	group := &domain.Repository{ID: "g", Name: "helm", Format: "helm", Type: domain.TypeGroup, Online: true}
	h := New(formats.Deps{
		Repos:      testutil.NewRepoRepo(append(members, group)...),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),

		HelmIndexCacheTTL: time.Minute,
	})
	t.Cleanup(h.Close)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/repository/helm/index.yaml", nil)
	start := time.Now()
	h.ServeGroupIndex(c, group, members, "/index.yaml")
	assert.Less(t, time.Since(start), 2*time.Second)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"alpha"`)
	assert.Equal(t, "fast", w.Header().Get("X-Nexspence-Source"))
}

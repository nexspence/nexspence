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

// The rebuild loop must never be told to wake every ten milliseconds: a
// group whose interval is not known yet has nothing to rebuild, and counting
// it as a zero would make the loop spin for the life of the process, taking
// the store lock on every pass.
func TestGroupIndex_RebuildLoopNeverReportsAZeroInterval(t *testing.T) {
	h := New(formats.Deps{
		Repos:      testutil.NewRepoRepo(),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
	})
	t.Cleanup(h.Close)

	// A group the store knows of, but whose interval nobody has worked out
	// yet — the state a request leaves it in for a moment.
	g := h.groups.get("g")
	require.Equal(t, time.Duration(0), g.interval)

	shortest, left := h.rebuildDueGroups()
	assert.True(t, left, "the group is still in use, so the loop keeps running")
	assert.Greater(t, shortest, time.Duration(0),
		"a zero interval would make the loop wake every ten milliseconds")
}

// A member that is never revalidated does not shorten the group's rebuild
// interval: it says its stored index stays as it is.
func TestGroupInterval_MemberNeverRevalidatedDoesNotShortenIt(t *testing.T) {
	h := New(formats.Deps{
		Repos:      testutil.NewRepoRepo(),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),

		HelmIndexCacheTTL: time.Minute,
	})
	t.Cleanup(h.Close)

	never := &domain.Repository{ID: "p", Name: "p", Format: "helm", Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": "https://up.example", "metadata_max_age": float64(0)}}
	fresh := &domain.Repository{ID: "q", Name: "q", Format: "helm", Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{}}

	assert.Greater(t, h.groupInterval([]*domain.Repository{never}), time.Duration(0))
	assert.Equal(t, time.Minute, h.groupInterval([]*domain.Repository{never, fresh}))
}

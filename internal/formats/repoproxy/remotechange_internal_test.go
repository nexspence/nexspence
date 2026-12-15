package repoproxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

func remoteChangeDeps(repo *domain.Repository) (formats.Deps, *testutil.AssetRepo) {
	assets := testutil.NewAssetRepo()
	return formats.Deps{
		Repos:      testutil.NewRepoRepo(repo),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     assets,
		BlobStore:  testutil.NewBlobStore(),
	}, assets
}

func storeCopy(t *testing.T, d formats.Deps, assets *testutil.AssetRepo, repo *domain.Repository, path, source string) *domain.Asset {
	t.Helper()
	key := base.BlobKey(repo.Name, path)
	require.NoError(t, d.BlobStore.Put(t.Context(), key, bytes.NewReader([]byte("old")), 3))
	a := &domain.Asset{RepositoryID: repo.ID, Repository: repo.Name, Path: path, BlobKey: key, SizeBytes: 3, SourceRemote: source}
	require.NoError(t, assets.Create(t.Context(), a))
	snapshot := *a
	return &snapshot
}

// A drop deletes only the copy that was revalidated: one stored meanwhile by
// another revalidation of the path is kept.
func TestDropIfUnchanged(t *testing.T) {
	repo := &domain.Repository{ID: "r", Name: "r", Type: domain.TypeProxy, ProxyConfig: map[string]any{"remote_url": "https://new.example"}}
	d, assets := remoteChangeDeps(repo)

	revalidated := storeCopy(t, d, assets, repo, "/index", "https://old.example")
	time.Sleep(2 * time.Millisecond)
	storeCopy(t, d, assets, repo, "/index", "https://new.example")
	require.NoError(t, dropIfUnchanged(t.Context(), d, repo, "/index", revalidated))
	_, err := assets.GetByPath(t.Context(), "r", "/index")
	assert.NoError(t, err, "the copy stored meanwhile is kept")

	current, err := assets.GetByPath(t.Context(), "r", "/index")
	require.NoError(t, err)
	snapshot := *current
	require.NoError(t, dropIfUnchanged(t.Context(), d, repo, "/index", &snapshot))
	_, err = assets.GetByPath(t.Context(), "r", "/index")
	assert.Error(t, err, "the revalidated copy is dropped")
}

// A request that waited on a revalidation that found the current remote
// lacks a previous remote's document answers with that miss, not the copy.
func TestServeAfterRevalidation_RelaysTheOwnersMiss(t *testing.T) {
	repo := &domain.Repository{ID: "r", Name: "r", Type: domain.TypeProxy, ProxyConfig: map[string]any{"remote_url": "https://new.example"}}
	d, assets := remoteChangeDeps(repo)
	asset := storeCopy(t, d, assets, repo, "/index", "https://old.example")

	for _, tc := range []struct {
		status, want int
		member       bool
	}{
		{http.StatusNotFound, http.StatusNotFound, false},
		{http.StatusForbidden, http.StatusForbidden, false},
		{http.StatusForbidden, http.StatusNotFound, true},
	} {
		entry := &fillEntry{done: make(chan struct{}), outcome: outcome{status: tc.status}}
		close(entry.done)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/index", nil)
		if tc.member {
			c.Set(formats.GroupMemberKey, true)
		}
		rc := &closeTracker{Reader: bytes.NewReader([]byte("old"))}
		require.NoError(t, serveAfterRevalidation(t.Context(), c, d, repo, asset, "/index", entry, rc, ServeOptions{}))
		assert.Equal(t, tc.want, w.Code)
		assert.NotContains(t, w.Body.String(), "old")
		assert.True(t, rc.closed, "the stored copy is closed")
	}
}

type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

package repoproxy_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
)

func cachedMetadataBody(t *testing.T, d formats.Deps, md repoproxy.Metadata) string {
	t.Helper()
	require.NotNil(t, md.Asset)
	return string(base.ReadCachedBlob(t.Context(), d, md.Asset, 1<<20))
}

func cachedMetadata(t *testing.T, d formats.Deps, repo *domain.Repository) (repoproxy.Metadata, error) {
	t.Helper()
	return repoproxy.CachedMetadata(t.Context(), d, repo, "/index.yaml", "", "application/yaml", time.Minute, 1<<20)
}

// A fresh copy is answered without upstream; a stale one is revalidated, and a
// 304 keeps it while a 200 replaces it.
func TestCachedMetadata_FreshnessAndRevalidation(t *testing.T) {
	useUnguardedUpstream(t)
	fu, srv := newFakeUpstream("index-v1")
	defer srv.Close()
	repo := proxyRepo("metaproxy", srv.URL)
	d, assets, _ := newRevalDeps(repo)

	a, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Equal(t, "index-v1", cachedMetadataBody(t, d, a))
	assert.Equal(t, 1, fu.count())

	_, err = cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Equal(t, 1, fu.count(), "a fresh copy does not reach upstream")

	fu.set("index-v2", true)
	makeStale(t, assets, "metaproxy", "/index.yaml")
	a, err = cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Equal(t, 2, fu.count())
	assert.NotEmpty(t, fu.lastIfModifiedSince, "the revalidation is conditional")
	assert.Equal(t, "index-v1", cachedMetadataBody(t, d, a), "304 keeps the copy")
	assert.WithinDuration(t, time.Now(), a.Asset.LastModified, 5*time.Second, "304 refreshes the copy's timestamp")

	fu.set("index-v2", false)
	makeStale(t, assets, "metaproxy", "/index.yaml")
	a, err = cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Equal(t, "index-v2", cachedMetadataBody(t, d, a), "200 replaces the copy")
}

// A failing upstream leaves the stale copy to answer with; without a copy
// there is only the error.
func TestCachedMetadata_UpstreamFailure(t *testing.T) {
	useUnguardedUpstream(t)
	var failing atomic.Bool
	failing.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, "index-v1")
	}))
	t.Cleanup(srv.Close)
	repo := proxyRepo("failproxy", srv.URL)
	d, assets, _ := newRevalDeps(repo)

	a, err := cachedMetadata(t, d, repo)
	require.Error(t, err)
	assert.Nil(t, a.Asset)
	assert.Nil(t, a.Body)

	failing.Store(false)
	_, err = cachedMetadata(t, d, repo)
	require.NoError(t, err)

	failing.Store(true)
	makeStale(t, assets, "failproxy", "/index.yaml")
	a, err = cachedMetadata(t, d, repo)
	require.Error(t, err)
	assert.Equal(t, "index-v1", cachedMetadataBody(t, d, a), "the stale copy answers")
}

// MetadataMaxAgeOr lets a format supply its own default while a repository's
// metadata_max_age still wins; MetadataMaxAge keeps the server-wide default.
func TestMetadataMaxAgeOr(t *testing.T) {
	unset := proxyRepo("unset", "https://example.invalid")
	set := proxyRepo("set", "https://example.invalid")
	set.ProxyConfig["metadata_max_age"] = 3600
	invalid := proxyRepo("invalid", "https://example.invalid")
	invalid.ProxyConfig["metadata_max_age"] = -1

	assert.Equal(t, repoproxy.DefaultMetadataMaxAge, repoproxy.MetadataMaxAge(unset))
	assert.Equal(t, time.Hour, repoproxy.MetadataMaxAge(set))
	assert.Equal(t, 5*time.Minute, repoproxy.MetadataMaxAgeOr(unset, 5*time.Minute))
	assert.Equal(t, time.Hour, repoproxy.MetadataMaxAgeOr(set, 5*time.Minute))
	assert.Equal(t, 5*time.Minute, repoproxy.MetadataMaxAgeOr(invalid, 5*time.Minute))
	assert.Equal(t, 5*time.Minute, repoproxy.MetadataMaxAgeOr(nil, 5*time.Minute))
}

// A copy whose blob has gone missing is fetched again in full, not
// revalidated: a 304 would leave nothing to read.
func TestCachedMetadata_MissingBlobIsFetchedAgain(t *testing.T) {
	useUnguardedUpstream(t)
	fu, srv := newFakeUpstream("index-v1")
	defer srv.Close()
	repo := proxyRepo("lostproxy", srv.URL)
	d, assets, blobStore := newRevalDeps(repo)

	_, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	require.NoError(t, blobStore.Delete(t.Context(), base.BlobKey("lostproxy", "/index.yaml")))

	fu.set("index-v1", true)
	makeStale(t, assets, "lostproxy", "/index.yaml")
	a, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Empty(t, fu.lastIfModifiedSince, "nothing left to revalidate")
	assert.Equal(t, "index-v1", cachedMetadataBody(t, d, a))
}

// A document the repository quota leaves no room for is still returned, held
// in memory instead of stored.
func TestCachedMetadata_OverQuotaIsReturnedUnstored(t *testing.T) {
	useUnguardedUpstream(t)
	_, srv := newFakeUpstream(overQuotaBody)
	defer srv.Close()
	repo := proxyRepo("quotameta", srv.URL)
	quota := int64(10)
	repo.QuotaBytes = &quota
	d, assets, blobStore := quotaDeps(repo)

	md, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Nil(t, md.Asset)
	assert.Equal(t, overQuotaBody, string(md.Body))
	requireNotCached(t, assets, blobStore, "quotameta", "/index.yaml")
}

// A copy that is still fresh but whose blob has gone missing is fetched again
// too, without waiting for its window to pass.
func TestCachedMetadata_FreshCopyWithMissingBlob(t *testing.T) {
	useUnguardedUpstream(t)
	fu, srv := newFakeUpstream("index-v1")
	defer srv.Close()
	repo := proxyRepo("lostfresh", srv.URL)
	d, _, blobStore := newRevalDeps(repo)

	_, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	require.NoError(t, blobStore.Delete(t.Context(), base.BlobKey("lostfresh", "/index.yaml")))

	a, err := cachedMetadata(t, d, repo)
	require.NoError(t, err)
	assert.Equal(t, 2, fu.count(), "the missing blob is fetched again at once")
	assert.Equal(t, "index-v1", cachedMetadataBody(t, d, a))
}

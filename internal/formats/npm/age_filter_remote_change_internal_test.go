package npm

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// The age policy does not date versions from a packument fetched from a
// previous remote_url: another registry's history is no evidence (#887).
func TestPackumentTimes_NotFromPreviousRemote(t *testing.T) {
	orig := repoproxy.UpstreamClient
	repoproxy.UpstreamClient = &http.Client{}
	t.Cleanup(func() { repoproxy.UpstreamClient = orig })
	newRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"pkg","time":{"2.0.0":"2024-02-02T00:00:00Z"}}`))
	}))
	defer newRemote.Close()

	ctx := context.Background()
	repo := &domain.Repository{ID: "npm-proxy", Name: "npm-proxy", Format: domain.FormatNPM, Type: domain.TypeProxy,
		ProxyConfig: map[string]any{"remote_url": "https://old.invalid"}}
	assets, blobs := testutil.NewAssetRepo(), testutil.NewBlobStore()
	h := New(formats.Deps{Repos: testutil.NewRepoRepo(repo), Assets: assets, BlobStore: blobs, Blobs: testutil.NewBlobStoreRepo()})
	const old = `{"name":"pkg","time":{"1.0.0":"2020-01-01T00:00:00Z"}}`
	require.NoError(t, blobs.Put(ctx, "pkg-key", bytes.NewReader([]byte(old)), int64(len(old))))
	require.NoError(t, assets.Create(ctx, &domain.Asset{RepositoryID: repo.ID, Repository: repo.Name, Path: "/pkg",
		BlobKey: "pkg-key", SizeBytes: int64(len(old)), SourceRemote: domain.ProxyRemote(repo)}))
	require.Contains(t, h.packumentTimesFor(ctx, repo, "pkg"), "1.0.0")

	repo.ProxyConfig["remote_url"] = newRemote.URL
	times := h.packumentTimesFor(ctx, repo, "pkg")
	assert.Contains(t, times, "2.0.0")
	assert.NotContains(t, times, "1.0.0")
}

package nuget

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A registration document fetched from a previous remote_url is not reused
// (#887).
func TestCachedRegistration_NotFromPreviousRemote(t *testing.T) {
	ctx := context.Background()
	repo := &domain.Repository{ID: "nuget-proxy", Name: "nuget-proxy", Format: domain.FormatNuGet, Type: domain.TypeProxy,
		ProxyConfig: map[string]any{"remote_url": "https://old.invalid/v3/index.json"}}
	assets, blobs := testutil.NewAssetRepo(), testutil.NewBlobStore()
	h := New(formats.Deps{Repos: testutil.NewRepoRepo(repo), Assets: assets, BlobStore: blobs, Blobs: testutil.NewBlobStoreRepo()})

	const doc = `{"items":[]}`
	require.NoError(t, blobs.Put(ctx, "reg-key", bytes.NewReader([]byte(doc)), int64(len(doc))))
	require.NoError(t, assets.Create(ctx, &domain.Asset{RepositoryID: repo.ID, Repository: repo.Name,
		Path: "/registration/pkg/index.json", BlobKey: "reg-key", SizeBytes: int64(len(doc)),
		SourceRemote: domain.ProxyRemote(repo)}))
	upstream := "https://old.invalid/registration/pkg/index.json"
	require.Equal(t, doc, string(h.cachedRegistration(ctx, repo, "https://old.invalid", upstream)))

	repo.ProxyConfig["remote_url"] = "https://new.invalid/v3/index.json"
	assert.Nil(t, h.cachedRegistration(ctx, repo, "https://old.invalid", upstream))
}

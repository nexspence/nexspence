package oci

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A previous remote's tag is dropped only while it is still the one that was
// revalidated: a tag refilled meanwhile is kept.
func TestDropPreviousRemoteTag_KeepsATagRefilledMeanwhile(t *testing.T) {
	repo := &domain.Repository{ID: "p", Name: "p", Format: domain.FormatOCI, Type: domain.TypeProxy,
		ProxyConfig: map[string]any{"remote_url": "https://new.example"}}
	assets := testutil.NewAssetRepo()
	d := formats.Deps{Repos: testutil.NewRepoRepo(repo), Blobs: testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(), Assets: assets, BlobStore: testutil.NewBlobStore()}
	h := New(d)
	fp := manifestPath("library/mongo", "8.2.5")
	store := func(source string) domain.Asset {
		key := base.BlobKey(repo.Name, fp)
		require.NoError(t, d.BlobStore.Put(t.Context(), key, bytes.NewReader([]byte("m")), 1))
		a := &domain.Asset{RepositoryID: repo.ID, Repository: repo.Name, Path: fp, BlobKey: key, SizeBytes: 1, SourceRemote: source}
		require.NoError(t, assets.Create(t.Context(), a))
		return *a
	}

	revalidated := store("https://old.example")
	time.Sleep(2 * time.Millisecond)
	store("https://new.example")
	h.dropPreviousRemoteTag(t.Context(), repo, "library/mongo", "8.2.5", &revalidated)
	_, err := assets.GetByPath(t.Context(), repo.Name, fp)
	assert.NoError(t, err, "a tag refilled meanwhile is kept")

	current, err := assets.GetByPath(t.Context(), repo.Name, fp)
	require.NoError(t, err)
	snapshot := *current
	h.dropPreviousRemoteTag(t.Context(), repo, "library/mongo", "8.2.5", &snapshot)
	_, err = assets.GetByPath(t.Context(), repo.Name, fp)
	assert.Error(t, err, "the revalidated tag is dropped")
}

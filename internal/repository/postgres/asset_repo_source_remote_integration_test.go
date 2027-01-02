//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/nexspence-oss/nexspence/internal/testutil/pgtest"
)

// A stored copy keeps the remote it came from, and a new fill of the same path
// replaces it (#887).
func TestAssetRepo_SourceRemote(t *testing.T) {
	pool := pgtest.Pool(t)
	pgtest.Truncate(t, pool, "blob_stores", "repositories", "components")
	ctx := context.Background()
	p := makeAssetParent(t, ctx, "src_remote")
	repo := NewAssetRepo(pool)

	sourced := makeAsset(p, "/meta/sourced")
	sourced.SourceRemote = "https://a.invalid"
	legacy := makeAsset(p, "/meta/legacy")
	if err := repo.Create(ctx, sourced); err != nil {
		t.Fatalf("Create sourced: %v", err)
	}
	if err := repo.Create(ctx, legacy); err != nil {
		t.Fatalf("Create legacy: %v", err)
	}
	source := func(path string) string {
		t.Helper()
		a, err := repo.GetByPath(ctx, p.RepoName, path)
		if err != nil || a == nil {
			t.Fatalf("GetByPath %s: %v", path, err)
		}
		return a.SourceRemote
	}
	if got := source("/meta/sourced"); got != "https://a.invalid" {
		t.Errorf("source = %q, want the recorded remote", got)
	}
	if got := source("/meta/legacy"); got != "" {
		t.Errorf("legacy source = %q, want none", got)
	}

	refill := makeAsset(p, "/meta/sourced")
	refill.SourceRemote = "https://b.invalid"
	if err := repo.Create(ctx, refill); err != nil {
		t.Fatalf("Create refill: %v", err)
	}
	if got := source("/meta/sourced"); got != "https://b.invalid" {
		t.Errorf("refilled source = %q, want the new remote", got)
	}
}

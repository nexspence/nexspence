//go:build integration

package postgres

import (
	"context"
	"fmt"
	"testing"

	appdb "github.com/nexspence-oss/nexspence/internal/db"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/testutil/pgtest"
)

// Migration 041 records, once per proxy, the remote its untracked copies came
// from — without credentials — and its down step takes the column and the key
// away again. It runs against a database of its own, so the shared one keeps
// its schema.
func TestMigration041_LegacySourceRemote(t *testing.T) {
	shared := pgtest.Pool(t)
	ctx := context.Background()
	if _, err := shared.Exec(ctx, `DROP DATABASE IF EXISTS migration_041`); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Exec(ctx, `CREATE DATABASE migration_041`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = shared.Exec(context.Background(), `DROP DATABASE IF EXISTS migration_041 WITH (FORCE)`) })
	cc := shared.Config().ConnConfig
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/migration_041?sslmode=disable", cc.User, cc.Password, cc.Host, cc.Port)
	if err := appdb.Migrate(dsn, "up"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool, err := appdb.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	bs := &domain.BlobStore{Name: "m041", Type: "local", Config: map[string]any{"path": "/data/m041"}}
	if err := NewBlobStoreRepo(pool).Create(ctx, bs); err != nil {
		t.Fatal(err)
	}
	repos := NewRepositoryRepo(pool)
	for _, r := range []*domain.Repository{
		{Name: "m041-proxy", Format: domain.FormatMaven2, Type: domain.TypeProxy, BlobStoreID: &bs.ID, Online: true,
			ProxyConfig: map[string]any{"remote_url": "https://user:secret@up.example/maven2/"}},
		{Name: "m041-at", Format: domain.FormatMaven2, Type: domain.TypeProxy, BlobStoreID: &bs.ID, Online: true,
			ProxyConfig: map[string]any{"remote_url": "https://user:p@ss@up2.example/maven2"}},
		{Name: "m041-hosted", Format: domain.FormatMaven2, Type: domain.TypeHosted, BlobStoreID: &bs.ID, Online: true},
	} {
		if err := repos.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	legacy := func(name string) (string, bool) {
		t.Helper()
		var v *string
		if err := pool.QueryRow(ctx, `SELECT proxy_config->>'legacy_source_remote' FROM repositories WHERE name = $1`, name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == nil {
			return "", false
		}
		return *v, true
	}
	hasColumn := func() bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'assets' AND column_name = 'source_remote'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	// The repositories above were created after 041 ran: step back and forth.
	if err := appdb.Migrate(dsn, "down"); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if hasColumn() {
		t.Error("down left assets.source_remote")
	}
	if _, ok := legacy("m041-proxy"); ok {
		t.Error("down left legacy_source_remote")
	}

	if err := appdb.Migrate(dsn, "up"); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	if !hasColumn() {
		t.Error("up did not add assets.source_remote")
	}
	if got, _ := legacy("m041-proxy"); got != "https://up.example/maven2/" {
		t.Errorf("legacy_source_remote = %q, want the remote_url without its credentials", got)
	}
	if got, _ := legacy("m041-at"); got != "https://up2.example/maven2" {
		t.Errorf("legacy_source_remote = %q, want the whole password stripped, '@' included", got)
	}
	if _, ok := legacy("m041-hosted"); ok {
		t.Error("a hosted repository got legacy_source_remote")
	}
}

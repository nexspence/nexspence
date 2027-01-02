package service_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/service"
)

// An archive carries the remote each proxy copy was fetched from, and a copy
// that records none takes its archived repository's remote: imported into a
// proxy with another remote, neither is taken for that remote's copy (#887).
func TestBackup_ImportRepo_KeepsWhereProxyCopiesCameFrom(t *testing.T) {
	ctx := context.Background()
	proxy := func(remote string) *domain.Repository {
		return &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": remote}}
	}
	srcRepo := proxy("https://a.example/")
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	for path, source := range map[string]string{"/tracked/maven-metadata.xml": "https://old.example", "/untracked/maven-metadata.xml": ""} {
		require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
			Path: path, SourceRemote: source}))
	}
	var buf bytes.Buffer
	require.NoError(t, src.ExportRepo(ctx, "mvn", &buf))

	dstRepo := proxy("https://b.example")
	dst := buildBackupSvc(dstRepo)
	_, err := dst.ImportRepo(ctx, &buf, "", "merge")
	require.NoError(t, err)

	tracked, err := dst.Assets.GetByPath(ctx, "mvn", "/tracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.Equal(t, "https://old.example", tracked.SourceRemote, "the archive carries the recorded source")
	untracked, err := dst.Assets.GetByPath(ctx, "mvn", "/untracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.Equal(t, "https://a.example", untracked.SourceRemote, "an untracked copy takes its archived repository's remote")
	assert.True(t, repoproxy.FromPreviousRemote(dstRepo, tracked))
	assert.True(t, repoproxy.FromPreviousRemote(dstRepo, untracked))
}

// A full restore keeps where each proxy copy came from as well, and the
// repository's legacy_source_remote, which the server keeps out of the API
// but not out of a backup.
func TestBackup_Restore_KeepsWhereProxyCopiesCameFrom(t *testing.T) {
	ctx := context.Background()
	srcRepo := &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": "https://b.example", domain.LegacySourceRemoteKey: "https://a.example"}}
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	for path, source := range map[string]string{"/tracked/maven-metadata.xml": "https://b.example", "/untracked/maven-metadata.xml": ""} {
		require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
			Path: path, SourceRemote: source}))
	}
	var buf bytes.Buffer
	require.NoError(t, src.Export(ctx, &buf))

	dst := buildBackupSvc()
	_, err := dst.Restore(ctx, &buf)
	require.NoError(t, err)
	restored, err := dst.Repos.Get(ctx, "mvn")
	require.NoError(t, err)
	assert.Equal(t, "https://a.example", restored.ProxyConfig[domain.LegacySourceRemoteKey])

	tracked, err := dst.Assets.GetByPath(ctx, "mvn", "/tracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.False(t, repoproxy.FromPreviousRemote(restored, tracked), "fetched from the current remote")
	untracked, err := dst.Assets.GetByPath(ctx, "mvn", "/untracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.True(t, repoproxy.FromPreviousRemote(restored, untracked), "fetched from the remote the repository had before")
}

// Restored over a proxy that already exists, copies are measured against that
// proxy's remote, not the archive's: the archive's remote is a previous one
// there (#887).
func TestBackup_Restore_OverAnExistingProxy(t *testing.T) {
	ctx := context.Background()
	proxy := func(remote string) *domain.Repository {
		return &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": remote}}
	}
	srcRepo := proxy("https://a.example")
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
		Path: "/untracked/maven-metadata.xml"}))
	var buf bytes.Buffer
	require.NoError(t, src.Export(ctx, &buf))

	existing := proxy("https://b.example")
	dst := buildBackupSvc(existing)
	_, err := dst.Restore(ctx, &buf)
	require.NoError(t, err)
	got, err := dst.Assets.GetByPath(ctx, "mvn", "/untracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.Equal(t, "https://a.example", got.SourceRemote)
	assert.True(t, repoproxy.FromPreviousRemote(existing, got))
}

// An untracked copy imported into a proxy that attributes untracked copies to
// the same remote stays untracked: it may be one an earlier version kept from
// an earlier remote, and is revalidated whole once. Into a proxy that
// attributes them to no remote it is recorded, or a later change of
// remote_url would take it for the new remote's.
func TestBackup_ImportRepo_UntrackedCopyOfTheSameRemoteStaysUntracked(t *testing.T) {
	ctx := context.Background()
	proxy := func() *domain.Repository {
		return &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": "https://a.example/", domain.LegacySourceRemoteKey: "https://a.example/"}}
	}
	srcRepo := proxy()
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
		Path: "/untracked/maven-metadata.xml"}))
	var buf bytes.Buffer
	require.NoError(t, src.ExportRepo(ctx, "mvn", &buf))

	dstRepo := proxy()
	dst := buildBackupSvc(dstRepo)
	_, err := dst.ImportRepo(ctx, &buf, "", "merge")
	require.NoError(t, err)
	got, err := dst.Assets.GetByPath(ctx, "mvn", "/untracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.Empty(t, got.SourceRemote)
	assert.False(t, repoproxy.FromPreviousRemote(dstRepo, got))
	assert.True(t, repoproxy.UnconditionalRevalidation(dstRepo, got))
}

func TestBackup_ImportRepo_UntrackedCopyIntoAProxyWithoutLegacyRemoteIsRecorded(t *testing.T) {
	ctx := context.Background()
	proxy := func() *domain.Repository {
		return &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": "https://a.example/"}}
	}
	srcRepo := proxy()
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
		Path: "/untracked/maven-metadata.xml"}))
	var buf bytes.Buffer
	require.NoError(t, src.ExportRepo(ctx, "mvn", &buf))

	dst := buildBackupSvc(proxy())
	_, err := dst.ImportRepo(ctx, &buf, "", "merge")
	require.NoError(t, err)
	got, err := dst.Assets.GetByPath(ctx, "mvn", "/untracked/maven-metadata.xml")
	require.NoError(t, err)
	assert.Equal(t, "https://a.example", got.SourceRemote)
}

// Restored into a hosted repository of the same name, copies carry no source:
// only a proxy's copies come from a remote.
func TestBackup_Restore_IntoAnExistingHostedRepository(t *testing.T) {
	ctx := context.Background()
	srcRepo := &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": "https://a.example"}}
	src := buildBackupSvc(srcRepo)
	comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
	require.NoError(t, src.Components.Create(ctx, comp))
	require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
		Path: "/m/maven-metadata.xml", SourceRemote: "https://a.example"}))
	var buf bytes.Buffer
	require.NoError(t, src.Export(ctx, &buf))

	hosted := &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeHosted, Online: true}
	dst := buildBackupSvc(hosted)
	_, err := dst.Restore(ctx, &buf)
	require.NoError(t, err)
	got, err := dst.Assets.GetByPath(ctx, "mvn", "/m/maven-metadata.xml")
	require.NoError(t, err)
	assert.Empty(t, got.SourceRemote)
}

// A proxy created from an archive written before sources were recorded gets
// the legacy_source_remote the migration gives a proxy that existed then, and
// its copies stay untracked: revalidated whole once, which repairs any an
// earlier version kept from an even earlier remote.
func TestBackup_PreUpgradeArchiveKeepsCopiesUntracked(t *testing.T) {
	ctx := context.Background()
	archive := func(t *testing.T, export func(*service.BackupService, *bytes.Buffer) error) *bytes.Buffer {
		t.Helper()
		srcRepo := &domain.Repository{ID: "repo-mvn", Name: "mvn", Format: domain.FormatMaven2, Type: domain.TypeProxy, Online: true,
			ProxyConfig: map[string]any{"remote_url": "https://user:secret@a.example/"}}
		src := buildBackupSvc(srcRepo)
		comp := &domain.Component{RepositoryID: srcRepo.ID, Repository: "mvn", Format: "maven2", Name: "maven-metadata.xml", Version: "metadata"}
		require.NoError(t, src.Components.Create(ctx, comp))
		require.NoError(t, src.Assets.Create(ctx, &domain.Asset{ComponentID: comp.ID, RepositoryID: srcRepo.ID, Repository: "mvn",
			Path: "/m/maven-metadata.xml"}))
		var buf bytes.Buffer
		require.NoError(t, export(src, &buf))
		return &buf
	}
	check := func(t *testing.T, dst *service.BackupService) {
		t.Helper()
		repo, err := dst.Repos.Get(ctx, "mvn")
		require.NoError(t, err)
		assert.Equal(t, "https://a.example", repo.ProxyConfig[domain.LegacySourceRemoteKey], "credentials stripped")
		got, err := dst.Assets.GetByPath(ctx, "mvn", "/m/maven-metadata.xml")
		require.NoError(t, err)
		assert.Empty(t, got.SourceRemote)
		assert.False(t, repoproxy.FromPreviousRemote(repo, got))
		assert.True(t, repoproxy.UnconditionalRevalidation(repo, got))
	}

	t.Run("restore", func(t *testing.T) {
		buf := archive(t, func(s *service.BackupService, b *bytes.Buffer) error { return s.Export(ctx, b) })
		dst := buildBackupSvc()
		_, err := dst.Restore(ctx, buf)
		require.NoError(t, err)
		check(t, dst)
	})
	t.Run("import", func(t *testing.T) {
		buf := archive(t, func(s *service.BackupService, b *bytes.Buffer) error { return s.ExportRepo(ctx, "mvn", b) })
		dst := buildBackupSvc()
		_, err := dst.ImportRepo(ctx, buf, "", "skip")
		require.NoError(t, err)
		check(t, dst)
	})
}

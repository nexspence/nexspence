package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/domain"
)

func TestNormalizeRemote(t *testing.T) {
	assert.Equal(t, "https://registry.example/npm", domain.NormalizeRemote("https://user:secret@registry.example/npm/"))
	assert.Equal(t, "https://registry.example", domain.NormalizeRemote("https://registry.example"))
	assert.Equal(t, "not a url", domain.NormalizeRemote("not a url/"))
	assert.Equal(t, domain.NormalizeRemote("HTTPS://u:p@registry.example/npm"), domain.NormalizeRemote("HTTPS://registry.example/npm"),
		"moving credentials out of the URL is no change of remote")
}

func TestCopySourceRemote(t *testing.T) {
	repo := &domain.Repository{Type: domain.TypeProxy, ProxyConfig: map[string]any{
		"remote_url": "https://now.example", domain.LegacySourceRemoteKey: "https://then.example/",
	}}
	assert.Equal(t, "https://a.example", domain.CopySourceRemote(repo, &domain.Asset{SourceRemote: "https://a.example"}))
	assert.Equal(t, "https://then.example", domain.CopySourceRemote(repo, &domain.Asset{}), "an untracked copy came from the legacy remote")
	delete(repo.ProxyConfig, domain.LegacySourceRemoteKey)
	assert.Empty(t, domain.CopySourceRemote(repo, &domain.Asset{}))
	assert.Empty(t, domain.ProxyRemote(&domain.Repository{Type: domain.TypeHosted}))
}

// The server-managed legacy_source_remote is not served, and redacting does
// not touch the stored config.
func TestRedactedRepository_HidesLegacySourceRemote(t *testing.T) {
	r := domain.Repository{Type: domain.TypeProxy, ProxyConfig: map[string]any{
		"remote_url": "https://now.example", domain.LegacySourceRemoteKey: "https://then.example",
	}}
	got := domain.RedactedRepository(r)
	assert.NotContains(t, got.ProxyConfig, domain.LegacySourceRemoteKey)
	assert.Equal(t, "https://now.example", got.ProxyConfig["remote_url"])
	assert.Contains(t, r.ProxyConfig, domain.LegacySourceRemoteKey)
}

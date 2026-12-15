package service

import "github.com/nexspence-oss/nexspence/internal/domain"

// archivedAsset is an asset as a backup archive carries it: with the remote a
// proxy fetched it from (#887), which the API does not serve.
type archivedAsset struct {
	domain.Asset
	SourceRemote string `json:"sourceRemote,omitempty"`
}

func toArchivedAssets(assets []domain.Asset) []archivedAsset {
	out := make([]archivedAsset, len(assets))
	for i, a := range assets {
		out[i] = archivedAsset{Asset: a, SourceRemote: a.SourceRemote}
	}
	return out
}

// archivedAssets reads the archive's assets with the remote each was fetched
// from.
func (a *backupArchive) archivedAssets() []domain.Asset {
	var archived []archivedAsset
	a.unmarshal("assets.json", &archived)
	out := make([]domain.Asset, len(archived))
	for i, aa := range archived {
		out[i] = aa.Asset
		out[i].SourceRemote = aa.SourceRemote
	}
	return out
}

// withArchivedSources records on each proxy copy that carries no source the
// remote it was fetched from, as its archived repository tells: the one the
// repository had when copies began recording their source, else its
// remote_url. Restored or imported into a proxy with another remote, such a
// copy is then not taken for that remote's (#887). A copy is left untracked
// only where its destination, dest, would attribute an untracked copy to the
// same remote (its legacy_source_remote): there it may be one an earlier
// version kept from an even earlier remote, and is revalidated whole once
// (see repoproxy.UnconditionalRevalidation).
func withArchivedSources(assets []domain.Asset, archivedRepos []domain.Repository, dest func(archivedName string) *domain.Repository) {
	byName := make(map[string]*domain.Repository, len(archivedRepos))
	for i := range archivedRepos {
		byName[archivedRepos[i].Name] = &archivedRepos[i]
	}
	for i := range assets {
		a := &assets[i]
		to := dest(a.Repository)
		if to == nil || to.Type != domain.TypeProxy {
			// Only a proxy's copies come from a remote.
			a.SourceRemote = ""
			continue
		}
		repo := byName[a.Repository]
		if a.SourceRemote != "" || repo == nil || repo.Type != domain.TypeProxy {
			continue
		}
		source := domain.CopySourceRemote(repo, a)
		if source == "" {
			source = domain.ProxyRemote(repo)
		}
		if source != domain.CopySourceRemote(to, &domain.Asset{}) {
			a.SourceRemote = source
		}
	}
}

// withLegacySourceRemote gives a proxy created from an archive written before
// sources were recorded the legacy_source_remote the migration gives a proxy
// that existed then: its remote_url. Its copies then stay untracked, and are
// revalidated whole once, which repairs any an earlier version kept from an
// even earlier remote.
func withLegacySourceRemote(r *domain.Repository) {
	if r.Type != domain.TypeProxy {
		return
	}
	if _, ok := r.ProxyConfig[domain.LegacySourceRemoteKey]; ok {
		return
	}
	remote := domain.ProxyRemote(r)
	if remote == "" {
		return
	}
	pc := make(map[string]any, len(r.ProxyConfig)+1)
	for k, v := range r.ProxyConfig {
		pc[k] = v
	}
	pc[domain.LegacySourceRemoteKey] = remote
	r.ProxyConfig = pc
}

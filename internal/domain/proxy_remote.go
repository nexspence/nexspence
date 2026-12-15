package domain

import (
	"net/url"
	"strings"
)

// LegacySourceRemoteKey is the proxyConfig entry, written by migration 041,
// holding the remote_url a proxy had when stored copies began recording their
// source (Asset.SourceRemote). Should remote_url change, a copy with no source
// recorded counts as fetched from it. The server keeps it; a value a client
// sends is ignored.
const LegacySourceRemoteKey = "legacy_source_remote"

// ProxyRemote returns the remote a proxy repository fetches from, as it is
// recorded on the copies it stores and compared with them (see NormalizeRemote).
// It is empty for a repository that is not a proxy.
func ProxyRemote(repo *Repository) string {
	if repo == nil || repo.Type != TypeProxy {
		return ""
	}
	s, _ := repo.ProxyConfig["remote_url"].(string)
	return NormalizeRemote(s)
}

// CopySourceRemote returns the remote a stored copy of repo was fetched from:
// the one recorded on it, else, for a copy from before sources were recorded,
// the remote repo had then. Empty means the copy counts as the current
// remote's.
func CopySourceRemote(repo *Repository, asset *Asset) string {
	if asset == nil {
		return ""
	}
	if asset.SourceRemote != "" {
		return asset.SourceRemote
	}
	if repo == nil {
		return ""
	}
	s, _ := repo.ProxyConfig[LegacySourceRemoteKey].(string)
	return NormalizeRemote(s)
}

// NormalizeRemote returns remote_url without what does not change the
// upstream: credentials in the userinfo — which must not be copied onto every
// stored copy, and whose rotation is no change of remote — and a trailing
// slash.
func NormalizeRemote(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		remote = u.String()
	}
	return strings.TrimRight(remote, "/")
}

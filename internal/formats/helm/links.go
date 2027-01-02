package helm

// Repository-relative client-facing links (#821).
//
// Every chart URL this format hands to a client is built by chartLink — never
// from http.base_url, and never from the request's Host or X-Forwarded-Host
// header. The link carries no host, so the client resolves it against the
// repository URL it already reached: behind a reverse proxy that is the only
// host the client can reach, and it is the same URL the client used for
// index.yaml.
//
// http.base_url is the server's own configuration, not the client's view of
// it: a client that reached the server through nginx at https://myrepo.ru was
// never at http://localhost:8081, so a link minted from the configured base
// URL points somewhere unreachable.
//
// A host derived from the request would fix that but is forbidden here: it is
// a cache-poisoning vector (one request with a forged Host header would
// poison a shared cache entry for every other client), and http.base_url
// together with http.trusted_proxies exists precisely to control that trust.
//
// The link is relative to the repository, not to the server root. Helm 3
// resolves an index entry in two ways: repo.ResolveReferenceURL (a URL
// reference) for a repository it does not know, and normalizeURL in
// pkg/downloader/manager.go — path.Join onto the repository URL — for one
// registered with `helm repo add`. A root-relative
// "/repository/<repo>/x.tgz" survives only the first and becomes
// "/repository/<repo>/repository/<repo>/x.tgz" under the second; a
// repository-relative "x.tgz" resolves to the same URL under both, and under
// Helm 4. It is also what `helm repo index` writes without --url. The same
// entry served through a group resolves against the group URL, so the client
// keeps talking to the group.

// chartLink returns the client-facing URL of a chart file, relative to the
// repository that serves the index. rel is a path under the repository, such
// as "mychart-1.2.3.tgz" or "charts/mychart-1.2.3.tgz"; an empty rel is the
// prefix to put in front of one.
func chartLink(rel string) string {
	return rel
}

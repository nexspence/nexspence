package npm

import (
	"encoding/json"
	"net/url"
)

// RewritePackument rewrites every versions.*.dist.tarball URL in an npm
// packument, or the top-level dist.tarball of a single version document
// (GET /<pkg>/<version> or /<pkg>/<tag>), to point at this proxy (#98, #895).
// Upstream registries embed absolute URLs to themselves; served verbatim they
// make npm download tarballs directly from upstream, bypassing the proxy
// cache. localBase is the proxy repo base (e.g.
// "http://host/repository/npm-proxy"); the tarball's upstream path
// ("/<pkg>/-/<file>.tgz", scoped packages included) is preserved.
//
// Malformed bodies are returned unchanged — serving upstream bytes verbatim
// is strictly better than serving nothing.
func RewritePackument(body []byte, localBase string) []byte {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}

	changed := false
	if versions, ok := doc["versions"].(map[string]any); ok {
		for _, v := range versions {
			if ver, ok := v.(map[string]any); ok && rewriteTarball(ver, localBase) {
				changed = true
			}
		}
	} else if _, isPackument := doc["versions"]; !isPackument {
		changed = rewriteTarball(doc, localBase)
	}
	if !changed {
		return body
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

// rewriteTarball points doc.dist.tarball at localBase and reports whether it
// changed anything.
func rewriteTarball(doc map[string]any, localBase string) bool {
	dist, ok := doc["dist"].(map[string]any)
	if !ok {
		return false
	}
	tb, ok := dist["tarball"].(string)
	if !ok || tb == "" {
		return false
	}
	u, err := url.Parse(tb)
	if err != nil || u.Path == "" {
		return false
	}
	dist["tarball"] = localBase + u.Path
	return true
}

package helm

// Upstream index caching. A proxy needs the upstream index.yaml twice: the
// download path needs the origin URL of the chart being pulled, and the
// client-facing /index.yaml serves the rewritten catalog. Fetching and parsing
// the whole document per request made every group index request download every
// proxy member's upstream index, and an index like Bitnami's is tens of
// megabytes.
//
// The upstream index is kept the way this server keeps every proxy's mutable
// metadata, and the way Artifactory and Nexus keep a remote's: as a stored
// copy in the proxy repository (asset /index.yaml), revalidated with a
// conditional request once it is older than the repository's
// metadata_max_age. helm.index_cache_ttl, when set, replaces the default of
// that window for Helm proxies; a repository's own metadata_max_age still
// wins. The copy is shared by every node and survives a restart, and while
// upstream is down it keeps being served.
//
// Parsing a stored copy is the expensive part, so each node keeps the parsed
// form — the table of rewritten local path → origin URL, and the catalog
// already serialized chart version by chart version — and parses again only
// when the stored copy changed. A parsed index nobody asked for in
// parsedIndexIdle is dropped; dropping one costs a parse of its stored copy,
// not an upstream fetch.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
)

var errIndexRefreshPanicked = errors.New("refreshing the upstream index failed unexpectedly")

// originTableLocalBase is a dummy prefix rewriteChartURL needs so the cache can
// recover the proxy-relative path it would emit into the served index.
const originTableLocalBase = "http://nexspence.invalid/repository/_/"

const (
	// chartIndexErrorTTL is how long a failed fetch is remembered when there is
	// no copy to answer with, so a burst of pulls against a broken upstream
	// does not queue one attempt per request. It is capped by the repository's
	// freshness window, which may be set below it. With a copy, a failed
	// refresh is retried once that window has passed again, as Artifactory's
	// "assumed offline period" does.
	chartIndexErrorTTL = 10 * time.Second

	// helmIndexFetchTimeout bounds one refresh of an upstream index: the
	// conditional request, storing a changed copy, and parsing it.
	helmIndexFetchTimeout = 60 * time.Second

	// maxUpstreamIndexBytes caps the upstream index.yaml a proxy parses.
	// Bitnami's is about 30 MB.
	maxUpstreamIndexBytes = 256 << 20

	// parsedIndexIdle is how long a parsed index is kept without being asked
	// for — a proxy that was deleted, or whose remote_url changed, otherwise
	// stays in memory until a restart.
	parsedIndexIdle = 24 * time.Hour
)

// chartOrigin is one index.yaml entry as the download path needs it: the
// rewritten local path is the map key; name/version file the cached component.
// url is empty for same-host in-subtree entries: ServeGET then forwards the
// request path through remote_url (so an http listing under an https remote
// stays on TLS). Off-host and sibling-subtree entries store the absolute origin.
//
// created/dated carry the entry's publish time for the minimum-package-age
// gate (#643); chartDated reports whether any version of the same chart is
// dated, which decides the hybrid failure mode for an undated entry.
type chartOrigin struct {
	name, version, url string
	created            time.Time
	dated, chartDated  bool
}

// chartIndex is one repository's slot. At most one refresh runs per slot at a
// time: concurrent requests (helm dependency update asks for several charts at
// once, a group build asks every member) share it, and while it runs the copy
// at hand answers them.
type chartIndex struct {
	mu sync.Mutex
	// snap was parsed from the copy whose SHA-256 is sha — stored, or held in
	// memory when the repository quota left no room to store it. snapAt is
	// when that copy was last confirmed against upstream — or, while upstream
	// is down, last tried. Never mutated once published.
	snap   *indexSnapshot
	sha    string
	snapAt time.Time
	// err is the last failure that left no copy to answer with, at errAt.
	err   error
	errAt time.Time
	// flight is non-nil while a refresh runs and is closed when it is done.
	flight chan struct{}

	lastUsed time.Time // guarded by chartIndexCache.mu
}

type chartIndexCache struct {
	mu       sync.Mutex
	entries  map[string]*chartIndex
	prunedAt time.Time
}

func newChartIndexCache() *chartIndexCache {
	return &chartIndexCache{entries: map[string]*chartIndex{}}
}

// slot returns the cache slot for key. Once a minute it drops the slots nobody
// asked for in parsedIndexIdle. A slot dropped mid-refresh simply loses its
// result: the next request gets a fresh slot and parses the stored copy again.
func (c *chartIndexCache) slot(key string) *chartIndex {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if now.Sub(c.prunedAt) > time.Minute {
		c.prunedAt = now
		for k, e := range c.entries {
			if k != key && now.Sub(e.lastUsed) > parsedIndexIdle {
				delete(c.entries, k)
			}
		}
	}
	e, ok := c.entries[key]
	if !ok {
		e = &chartIndex{}
		c.entries[key] = e
	}
	e.lastUsed = now
	return e
}

// indexMaxAge is how long repo's stored upstream index is used before it is
// revalidated: the repository's metadata_max_age, else helm.index_cache_ttl,
// else the default metadata_max_age.
func (h *Handler) indexMaxAge(repo *domain.Repository) time.Duration {
	fallback := repoproxy.DefaultMetadataMaxAge
	if h.deps.HelmIndexCacheTTL > 0 {
		fallback = h.deps.HelmIndexCacheTTL
	}
	return repoproxy.MetadataMaxAgeOr(repo, fallback)
}

// chartURLs returns repo's upstream chart URL table. The returned map is
// shared and read-only.
func (h *Handler) chartURLs(ctx context.Context, repo *domain.Repository, remoteBase string) (map[string]chartOrigin, error) {
	snap, err := h.cachedSnapshot(ctx, repo, remoteBase, h.indexMaxAge(repo))
	if snap == nil {
		return nil, err
	}
	return snap.urls, nil
}

// servedIndex returns the client-facing index of a proxy repository: the
// upstream catalog with its chart URLs rewritten onto this proxy.
func (h *Handler) servedIndex(ctx context.Context, repo *domain.Repository, remoteBase string) (*encodedIndex, error) {
	snap, err := h.cachedSnapshot(ctx, repo, remoteBase, h.indexMaxAge(repo))
	if snap == nil {
		return nil, err
	}
	return snap.index, nil
}

// cachedSnapshot returns repo's snapshot, refreshing it when it was last
// confirmed more than maxAge ago. While a refresh runs, the copy at hand
// answers every other request at once; only a request with no copy at all
// waits for it. While upstream is down the stored copy answers; the failure is
// logged once per maxAge, and the snapshot is returned without an error until
// the next attempt. Only with no copy at all is there no snapshot, and then
// the error says why.
func (h *Handler) cachedSnapshot(ctx context.Context, repo *domain.Repository, remoteBase string, maxAge time.Duration) (*indexSnapshot, error) {
	e := h.indexes.slot(repo.ID + "\x00" + remoteBase)
	minAge := repoproxy.MinimumPackageAge(repo)
	e.mu.Lock()
	now := time.Now()
	if e.snap != nil && now.Sub(e.snapAt) < maxAge && e.snap.minAge == minAge {
		snap := e.snap
		e.mu.Unlock()
		return snap, nil
	}
	if e.flight != nil {
		if e.snap != nil {
			snap := e.snap
			e.mu.Unlock()
			return snap, nil
		}
		done := e.flight
		e.mu.Unlock()
		// A caller that takes a stored copy of any age — a group's first
		// build — reads it rather than wait out a refresh against an upstream
		// that may hang.
		if maxAge == anyAge {
			if snap := h.storedCopy(ctx, repo, remoteBase); snap != nil {
				return snap, nil
			}
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.snap == nil {
			return nil, e.err
		}
		return e.snap, nil
	}
	if e.snap == nil && e.err != nil && now.Sub(e.errAt) < min(chartIndexErrorTTL, maxAge) {
		err := e.err
		e.mu.Unlock()
		return nil, err
	}
	done := make(chan struct{})
	e.flight = done
	haveSHA, have := e.sha, e.snap
	e.mu.Unlock()
	finished := false
	defer func() {
		// A refresh that panicked must still release the requests waiting on
		// it, and tell them why there is no index.
		if !finished {
			e.mu.Lock()
			if e.snap == nil {
				e.err, e.errAt = errIndexRefreshPanicked, time.Now()
			}
			e.flight = nil
			close(done)
			e.mu.Unlock()
		}
	}()

	// The refresh outlives the request that started it: other requests share
	// it, and a client that hung up must not cost them the index.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helmIndexFetchTimeout)
	snap, sha, confirmedAt, err := h.storedSnapshot(fetchCtx, repo, remoteBase, maxAge, haveSHA, have)
	cancel()

	e.mu.Lock()
	defer e.mu.Unlock()
	finished = true
	e.flight = nil
	close(done)
	if snap == nil {
		e.err, e.errAt = err, time.Now()
		return nil, err
	}
	if err != nil {
		log.Printf("nexspence: helm proxy %s: could not refresh the upstream index, serving the stored copy: %v", repo.Name, err)
		confirmedAt = time.Now()
	}
	e.snap, e.sha, e.snapAt, e.err = snap, sha, confirmedAt, nil
	return snap, nil
}

// storedCopy parses repo's stored upstream index as it is, however old,
// without asking upstream; nil when there is none or it cannot be used.
func (h *Handler) storedCopy(ctx context.Context, repo *domain.Repository, remoteBase string) *indexSnapshot {
	if a, err := h.deps.Assets.GetByPath(ctx, repo.Name, "/index.yaml"); err != nil || a == nil {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helmIndexFetchTimeout)
	defer cancel()
	snap, _, _, err := h.storedSnapshot(fetchCtx, repo, remoteBase, anyAge, "", nil)
	if err != nil {
		return nil
	}
	return snap
}

// storedSnapshot brings the stored copy of repo's upstream index up to date
// and returns its snapshot — have, when the copy is still the one have was
// parsed from (haveSHA), else a fresh parse — and when the copy was last
// confirmed against upstream. When upstream fails it answers with the copy at
// hand, stored or have, together with the error.
//
// A proxy with a minimum package age is parsed again every time: its catalog
// leaves out versions younger than that age, and a version that has grown old
// enough must appear even when upstream has not changed.
func (h *Handler) storedSnapshot(ctx context.Context, repo *domain.Repository, remoteBase string, maxAge time.Duration,
	haveSHA string, have *indexSnapshot,
) (*indexSnapshot, string, time.Time, error) {
	md, upErr := repoproxy.CachedMetadata(ctx, h.deps, repo, "/index.yaml", "", "application/yaml", maxAge, maxUpstreamIndexBytes)
	var body []byte
	var sha string
	confirmedAt := time.Now()
	switch {
	case md.Body != nil:
		// Fetched but not stored: the repository quota is full.
		body = md.Body
		sha = fmt.Sprintf("%x", sha256.Sum256(body))
	case md.Asset != nil:
		sha, confirmedAt = md.Asset.SHA256, md.Asset.LastModified
	default:
		return have, haveSHA, time.Time{}, upErr
	}
	minAge := repoproxy.MinimumPackageAge(repo)
	if have != nil && sha == haveSHA && minAge == 0 && have.minAge == 0 {
		return have, haveSHA, confirmedAt, upErr
	}
	fail := func(err error) (*indexSnapshot, string, time.Time, error) {
		return have, haveSHA, time.Time{}, errors.Join(upErr, err)
	}
	if body == nil {
		if md.Asset.SizeBytes > maxUpstreamIndexBytes {
			return fail(fmt.Errorf("upstream index.yaml exceeds %d bytes", maxUpstreamIndexBytes))
		}
		body = base.ReadCachedBlob(ctx, h.deps, md.Asset, maxUpstreamIndexBytes+1)
		if body == nil {
			return fail(fmt.Errorf("stored upstream index.yaml could not be read"))
		}
		if int64(len(body)) > maxUpstreamIndexBytes {
			return fail(fmt.Errorf("upstream index.yaml exceeds %d bytes", maxUpstreamIndexBytes))
		}
	}
	doc, err := decodeIndex(body)
	if err != nil {
		return fail(fmt.Errorf("invalid upstream index.yaml: %w", err))
	}
	snap, err := snapshotOf(repo, remoteBase, doc)
	if err != nil {
		return fail(err)
	}
	return snap, sha, confirmedAt, upErr
}

// indexSnapshot is what one copy of an upstream index yields: the origin table
// for the download path and the catalog for /index.yaml, the latter filtered
// by the minimum package age the repository had then.
type indexSnapshot struct {
	urls   map[string]chartOrigin
	index  *encodedIndex
	minAge time.Duration
}

// snapshotOf derives both halves of a snapshot from an upstream index
// document, which it rewrites in place.
func snapshotOf(repo *domain.Repository, remoteBase string, index map[string]any) (*indexSnapshot, error) {
	// The table is taken before the catalog is rewritten in place: it needs
	// the upstream URLs and every version, dated or not.
	urls := chartOriginTable(index, remoteBase)
	served, err := rewriteServedIndex(repo, remoteBase, index)
	if err != nil {
		return nil, err
	}
	return &indexSnapshot{urls: urls, index: served, minAge: repoproxy.MinimumPackageAge(repo)}, nil
}

// chartOriginTable flattens an index.yaml document to rewritten local path →
// origin. The key is whatever rewriteChartURL would put in the served index, so
// a same-host charts/widget.tgz and an off-host mint of widget-1.0.0.tgz both
// round-trip. Entries without a usable URL, or that rewriteChartURL would hand
// to the client raw, are left out. The first entry for a path wins.
func chartOriginTable(index map[string]any, remoteBase string) map[string]chartOrigin {
	entries, _ := index["entries"].(map[string]any)
	table := make(map[string]chartOrigin, len(entries))
	chartDated := map[string]bool{}
	for key, raw := range entries {
		charts, ok := raw.([]any)
		if !ok {
			continue
		}
		for _, cv := range charts {
			chart, ok := cv.(map[string]any)
			if !ok {
				continue
			}
			name := key
			if n := asString(chart["name"]); n != "" {
				name = n
			}
			version := asString(chart["version"])
			created, dated := chartCreated(chart["created"])
			if dated {
				chartDated[name] = true
			}
			urls, _ := chart["urls"].([]any)
			if len(urls) == 0 || version == "" {
				continue
			}
			first, _ := urls[0].(string)
			if first == "" {
				continue
			}
			origin := resolvedUpstreamChartURL(first, remoteBase)
			if origin == "" {
				continue
			}
			if abs, err := url.Parse(origin); err == nil {
				if remote, err := url.Parse(remoteBase); err == nil {
					if _, ok := insideRemoteSubtree(abs, remote); ok {
						origin = ""
					}
				}
			}
			rewritten := rewriteChartURL(first, remoteBase, originTableLocalBase, canonicalChartFile(chart, key))
			if !strings.HasPrefix(rewritten, originTableLocalBase) {
				continue
			}
			rel := strings.TrimPrefix(rewritten, originTableLocalBase)
			if rel == "" {
				continue
			}
			if _, seen := table[rel]; !seen {
				table[rel] = chartOrigin{name: name, version: version, url: origin, created: created, dated: dated}
			}
		}
	}
	for rel, o := range table {
		if chartDated[o.name] {
			o.chartDated = true
			table[rel] = o
		}
	}
	return table
}

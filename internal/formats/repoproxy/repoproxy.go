// Package repoproxy implements read-through caching for proxy-type repositories.
package repoproxy

import (
	"bytes"
	"context"
	"crypto/md5"  //nolint:gosec // md5/sha1 required for artifact-protocol checksums (Maven .md5/.sha1, npm shasum), not security
	"crypto/sha1" //nolint:gosec // md5/sha1 required for artifact-protocol checksums (Maven .md5/.sha1, npm shasum), not security
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/http/httpproxy"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/repository"
	"github.com/nexspence-oss/nexspence/internal/storage"
)

// UpstreamClient is the shared HTTP client used to fetch artifacts from upstream
// remotes on cache miss when no explicit per-repo/global proxy is configured.
// Its dialer is SSRF-guarded (remote_url is user-configured): connections that
// resolve to internal addresses are refused. It honors the standard
// HTTP_PROXY/HTTPS_PROXY/NO_PROXY environment variables via Transport.Proxy;
// for env-configured proxies the guard still applies, so internal proxies must
// be set via per-repo proxy_config or SetGlobalProxy (see proxyclient.go),
// which route through a client that permits the trusted proxy address.
//
// It carries no overall Client.Timeout. That field bounds the ENTIRE
// round trip — connect through the last byte of the body — which is wrong for
// a client whose job is to stream artifacts of whatever size an upstream
// happens to publish: a real multi-gigabyte model checkpoint proxied live
// against huggingface.co was cut off mid-transfer at a fixed 5-minute mark
// (confirmed: gpt2-xl's real 6.4 GB model.safetensors, ~5.6 GB in when killed)
// — not a timeout tied to how the transfer was actually going, just an
// artificial ceiling on top of a streaming design that otherwise has none
// (base.StoreArtifact and this package's own cache-fill both pipe bytes
// through directly, never buffering a whole artifact in memory). Bounding
// unresponsiveness instead of duration is Transport.ResponseHeaderTimeout
// (connect + wait for headers, still 5 minutes) plus idleGuardedTransport
// (idletimeout.go), which wraps every response body with the idle-timeout
// watchdog at the transport level — so any caller of this client, not only
// this package's own copy sites, is protected the same way.
var UpstreamClient = newUpstreamClient()

// envProxyFromRequest resolves the proxy for a request from the process
// environment (HTTP_PROXY/HTTPS_PROXY/NO_PROXY), read fresh each call.
func envProxyFromRequest(req *http.Request) (*url.URL, error) {
	return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
}

var hopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailers":            true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// RejectMutation responds 405 for mutating methods on a proxy repository.
func RejectMutation(c *gin.Context, repo *domain.Repository) bool {
	if repo == nil || repo.Type != domain.TypeProxy {
		return false
	}
	switch c.Request.Method {
	case http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete:
		c.JSON(http.StatusMethodNotAllowed, gin.H{
			"error": "proxy repository is read-only (use a hosted repository to publish)",
		})
		return true
	default:
		return false
	}
}

// RemoteURL extracts proxy_config.remote_url.
func RemoteURL(repo *domain.Repository) (string, error) {
	if repo.ProxyConfig == nil {
		return "", fmt.Errorf("proxy_config.remote_url is required for proxy repositories")
	}
	raw, ok := repo.ProxyConfig["remote_url"]
	if !ok {
		return "", fmt.Errorf("proxy_config.remote_url is required for proxy repositories")
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("proxy_config.remote_url must be a non-empty string")
	}
	return strings.TrimRight(s, "/"), nil
}

// JoinURL joins the remote base URL with the repository-relative artifact path.
func JoinURL(remoteBase, repoRelativePath string) (string, error) {
	// An absolute upstream URL passes through: a handler hands one over when
	// the real registry splits its API across hosts (crates.io serves
	// downloads on a different host than its sparse index, #347). Only
	// handler code ever builds upstreamPath — client paths arrive normalized
	// and relative — so this is not reachable from request input, and the
	// SSRF guard on the upstream client still applies to the fetch itself.
	if strings.HasPrefix(repoRelativePath, "http://") || strings.HasPrefix(repoRelativePath, "https://") {
		if _, err := url.Parse(repoRelativePath); err != nil {
			return "", fmt.Errorf("invalid upstream url: %w", err)
		}
		return repoRelativePath, nil
	}
	u, err := url.Parse(remoteBase)
	if err != nil {
		return "", fmt.Errorf("invalid remote_url: %w", err)
	}
	suffix := strings.Trim(repoRelativePath, "/")
	merged := path.Join(strings.TrimSuffix(u.Path, "/"), suffix)
	u.Path = "/" + strings.TrimPrefix(merged, "/")
	// A caller may hand over a pre-escaped segment — NPMMetadataPath encodes a
	// scoped package as "@scope%2Fname". Serializing that from Path alone would
	// escape the "%" again ("%252F"), a URL registry.npmjs.org answers with 405.
	// When the merged path IS a valid encoding, record it as the raw form and
	// keep the decoded form in Path, so String() emits it exactly once-escaped.
	// A stray "%" that is not a valid escape fails PathUnescape and keeps
	// today's escape-once behavior.
	//
	// That raw form is what the upstream decodes, so it must not decode to a
	// "." or ".." segment: path.Join above saw "%2e%2e" as a name, but nginx,
	// Apache and Go resolve it as "..", and the request carries this proxy's
	// remote credentials to wherever it lands.
	if unescaped, uerr := url.PathUnescape(u.Path); uerr == nil && unescaped != u.Path {
		for _, seg := range strings.Split(unescaped, "/") {
			if seg == "." || seg == ".." {
				return "", fmt.Errorf("upstream path %q has an encoded %q segment", repoRelativePath, seg)
			}
		}
		u.RawPath = u.Path
		u.Path = unescaped
	}
	return u.String(), nil
}

func copyRespHeaders(dst http.Header, src http.Header) {
	for k, vv := range src {
		if hopHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func applyChecksumHeaders(c *gin.Context, a *domain.Asset) {
	if a.SHA256 != "" {
		c.Header("X-Checksum-SHA256", a.SHA256)
		c.Header("ETag", `"`+a.SHA256+`"`)
	}
	if a.SHA1 != "" {
		c.Header("X-Checksum-SHA1", a.SHA1)
	}
	if a.MD5 != "" {
		c.Header("X-Checksum-MD5", a.MD5)
	}
}

// applyMD5ETagHeaders replaces a cached asset's sha256 ETag with the quoted
// MD5 of its body and adds Repr-Digest/Digest (sha-256), as rubygems.org
// serves its compact index. It returns the ETag set, or "" when the asset has
// no MD5 recorded — then no ETag at all, which Bundler accepts, rather than
// one it would check as an MD5 and reject.
func applyMD5ETagHeaders(c *gin.Context, a *domain.Asset) string {
	if sum, err := hex.DecodeString(a.SHA256); err == nil && len(sum) == sha256.Size {
		digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum) + ":"
		c.Header("Repr-Digest", digest)
		c.Header("Digest", digest)
	}
	if a.MD5 == "" {
		c.Writer.Header().Del("ETag")
		return ""
	}
	etag := `"` + a.MD5 + `"`
	c.Header("ETag", etag)
	return etag
}

// ifNoneMatch reports whether an If-None-Match header matches etag, comparing
// weakly (RFC 9110 section 13.1.2): a W/ prefix is ignored, "*" matches anything.
func ifNoneMatch(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	for _, v := range strings.Split(header, ",") {
		v = strings.TrimSpace(v)
		if v == "*" || strings.TrimPrefix(v, "W/") == etag {
			return true
		}
	}
	return false
}

// DefaultMetadataMaxAge is the freshness window applied to proxied repository
// metadata (indexes, Release/InRelease, packuments, repodata, simple-index
// pages, …) when a repository does not override it via
// proxy_config.metadata_max_age. Immutable artifacts (.deb, .tgz, .jar, blobs
// addressed by digest) are never revalidated — callers pass maxAge == 0 for those.
const DefaultMetadataMaxAge = 10 * time.Minute

// maxRewrittenMetadataBytes is the default cap on storeAndServeResponse's and
// serveCachedAsset's buffered io.ReadAll — the only unbounded reads in this
// codebase, both gated on rewrite != nil (npm packuments, PyPI simple pages,
// NuGet registration/flatcontainer indexes: the shared path any proxy that
// rewrites a response before serving it goes through). Every other metadata
// read here (OCI manifests/referrers, npm's own age-filter packument read,
// PyPI's simple index reader, RubyGems gemspecs) already caps its ReadAll
// with a LimitReader; this was the one exception, reachable from any proxy
// repository whose remote_url a caller can point at a hostile, compromised,
// or simply oversized-by-accident upstream.
const maxRewrittenMetadataBytes = 32 << 20

func rewrittenMetadataLimit(d formats.Deps) int64 {
	// Config loading rejects invalid values. Keep direct/zero-value callers
	// bounded too, and leave room for LimitReader's one-byte overflow probe.
	if d.MaxRewrittenMetadataBytes > 0 && d.MaxRewrittenMetadataBytes < 1<<63-1 {
		return d.MaxRewrittenMetadataBytes
	}
	return maxRewrittenMetadataBytes
}

// MetadataMaxAge returns the freshness TTL to use for proxied metadata on this
// repository. It reads proxy_config["metadata_max_age"], interpreted as a number
// of seconds (JSON numbers arrive as float64; strings are parsed). Any unset,
// non-positive, or invalid value falls back to DefaultMetadataMaxAge.
//
// Handlers call this for metadata/index paths and pass the result as the maxAge
// argument to ServeGET; for immutable artifact paths they pass 0 instead.
func MetadataMaxAge(repo *domain.Repository) time.Duration {
	return MetadataMaxAgeOr(repo, DefaultMetadataMaxAge)
}

// MetadataMaxAgeOr is MetadataMaxAge with the default supplied by the caller:
// a format whose operators set its own default (helm.index_cache_ttl) passes
// it here, and a repository's own metadata_max_age still wins over it.
func MetadataMaxAgeOr(repo *domain.Repository, fallback time.Duration) time.Duration {
	if repo == nil || repo.ProxyConfig == nil {
		return fallback
	}
	raw, ok := repo.ProxyConfig["metadata_max_age"]
	if !ok {
		return fallback
	}
	var secs float64
	switch v := raw.(type) {
	case float64:
		secs = v
	case float32:
		secs = float64(v)
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return fallback
		}
		secs = f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fallback
		}
		secs = f
	default:
		return fallback
	}
	if secs <= 0 {
		return fallback
	}
	return time.Duration(secs * float64(time.Second))
}

// MinimumPackageAge returns the minimum age an upstream package version must
// have before this proxy repository serves it (#323) — a supply-chain gate: a
// freshly published malicious version stays invisible until it has had time to
// be detected and reported. Read from proxy_config["minimum_package_age"] in
// seconds (the metadata_max_age convention). Absent, zero, negative or invalid
// means DISABLED (0) — the policy is opt-in, so unlike MetadataMaxAge there is
// no positive default to fall back to.
func MinimumPackageAge(repo *domain.Repository) time.Duration {
	if repo == nil || repo.ProxyConfig == nil {
		return 0
	}
	raw, ok := repo.ProxyConfig["minimum_package_age"]
	if !ok {
		return 0
	}
	var secs float64
	switch v := raw.(type) {
	case float64:
		secs = v
	case float32:
		secs = float64(v)
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0
		}
		secs = f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0
		}
		secs = f
	default:
		return 0
	}
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}

// cacheFetchStore resolves the physical blob store that holds a cached asset.
// An asset store id is a hard location; lookup and initialization errors must
// not turn a cache read into a read from the installation default.
func cacheFetchStore(ctx context.Context, d formats.Deps, asset *domain.Asset) (storage.BlobStore, error) {
	if asset == nil || asset.BlobStoreID == "" {
		return d.BlobStore, nil
	}
	bsMeta, err := d.Blobs.GetByID(ctx, asset.BlobStoreID)
	if err != nil {
		return nil, fmt.Errorf("%w: cached asset blob store %q: %w", base.ErrBlobStoreUnavailable, asset.BlobStoreID, err)
	}
	if bsMeta == nil {
		return nil, fmt.Errorf("%w: cached asset blob store id %q not found", base.ErrBlobStoreUnavailable, asset.BlobStoreID)
	}
	return base.PhysicalStore(ctx, d, bsMeta)
}

// serveCachedAsset streams (or, for HEAD, describes) a cached asset to the client.
// A non-nil rewrite is applied to the body on the way out (the cache keeps the
// upstream original). It takes ownership of rc and closes it.
func serveCachedAsset(c *gin.Context, d formats.Deps, asset *domain.Asset, rc io.ReadCloser, opts ServeOptions) {
	defer func() { _ = rc.Close() }()
	rewrite := opts.rewriteFor(asset.ContentType)
	applyChecksumHeaders(c, asset)
	if opts.MD5ETag {
		etag := applyMD5ETagHeaders(c, asset)
		// Only an unrewritten body is the one the ETag names: a rewrite may
		// change it, and then the rewrite sets its own validators.
		if rewrite == nil && ifNoneMatch(c.GetHeader("If-None-Match"), etag) {
			c.Status(http.StatusNotModified)
			c.Writer.WriteHeaderNow()
			return
		}
	}
	// Count only real GETs so a HEAD probe + GET pull don't double-count.
	if c.Request.Method == http.MethodGet && d.Downloads != nil {
		d.Downloads.Add(asset.ID)
	}
	if c.Request.Method == http.MethodHead {
		c.Header("Content-Type", servedContentType(asset.ContentType, opts))
		if asset.SizeBytes > 0 && rewrite == nil {
			c.Header("Content-Length", fmt.Sprintf("%d", asset.SizeBytes))
		}
		c.Status(http.StatusOK)
		return
	}
	if rewrite != nil {
		// Reading one byte past the cap is what makes an overflow visible: a
		// reader limited to exactly the cap returns the trimmed prefix and a
		// nil error, which would rewrite (and serve) a silently truncated
		// document instead of rejecting it.
		limit := rewrittenMetadataLimit(d)
		body, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "cache read: " + err.Error()})
			return
		}
		if int64(len(body)) > limit {
			c.JSON(http.StatusBadGateway, gin.H{"error": "cached metadata exceeds the rewrite size limit"})
			return
		}
		c.Data(http.StatusOK, servedContentType(asset.ContentType, opts), rewrite(body))
		return
	}
	c.DataFromReader(http.StatusOK, asset.SizeBytes, servedContentType(asset.ContentType, opts), rc, nil)
}

// servedContentType is the media type a response is served with: the one the
// cached copy recorded, unless the caller overrides it.
func servedContentType(cached string, opts ServeOptions) string {
	if opts.ContentType != "" {
		return opts.ContentType
	}
	return cached
}

// FetchUpstreamOnce performs a single upstream GET and returns the raw response
// without caching anything. It exists for computed registry endpoints — the
// referrers API, the catalog — whose responses are generated per request and are
// not artifacts, so the blob-backed cache in ServeGET does not apply.
//
// upstreamPath is the repository-relative path; rawQuery is the already-encoded
// query string (without the leading "?") and must be passed separately, because
// JoinURL percent-escapes whatever it is handed as a path — a "?" glued on would
// arrive upstream as %3F, i.e. part of the digest, not a filter.
//
// The caller must close the response body. Its Body already guards against a
// connection that answers and then goes silent (idleGuardedTransport, applied
// to ClientFor(repo) at the transport level) — callers need not wrap it themselves.
func FetchUpstreamOnce(ctx context.Context, repo *domain.Repository, upstreamPath, rawQuery string, hdr http.Header) (*http.Response, error) {
	baseRemote, err := RemoteURL(repo)
	if err != nil {
		return nil, err
	}
	upstream, err := JoinURL(baseRemote, upstreamPath)
	if err != nil {
		return nil, err
	}
	if rawQuery != "" {
		upstream += "?" + rawQuery
	}
	return fetchUpstreamWithDockerHubAuth(ctx, repo, ClientFor(repo), http.MethodGet, upstream, baseRemote, hdr)
}

// ServeGET serves a cached asset or fetches upstream, streaming to the client
// and persisting to the blob store on success. repo must be TypeProxy.
// upstreamPath, when non-empty, is used only for the upstream URL (e.g. npm scoped metadata);
// the cache key and DB asset path remain repoRelativePath.
//
// maxAge controls metadata freshness. maxAge == 0 means the content is immutable
// (artifacts, blobs addressed by digest): a cache hit is served forever without
// contacting upstream. maxAge > 0 marks the path as mutable metadata (apt
// Release/InRelease/Packages, npm packuments, yum repodata, pypi simple pages, …):
// when the cached copy is older than maxAge it is revalidated against upstream with
// a conditional request before being served. See revalidateAndServe.
func ServeGET(c *gin.Context, d formats.Deps, repo *domain.Repository, repoRelativePath, upstreamPath string,
	coords base.Coords, defaultContentType string, maxAge time.Duration,
) error {
	return ServeGETRewritten(c, d, repo, repoRelativePath, upstreamPath, coords, defaultContentType, maxAge, nil)
}

// ServeGETRewritten is ServeGET for metadata documents whose body must be
// transformed before serving — e.g. rewriting embedded upstream download URLs
// to this proxy (#98). The blob cache stores the upstream ORIGINAL and rewrite
// runs on every response (cache hit, miss, and revalidation), so a BaseURL
// change never invalidates cached metadata. A nil rewrite streams exactly like
// ServeGET. rewrite must be pure and tolerate arbitrary input (on malformed
// bodies, return the input unchanged).
func ServeGETRewritten(c *gin.Context, d formats.Deps, repo *domain.Repository, repoRelativePath, upstreamPath string,
	coords base.Coords, defaultContentType string, maxAge time.Duration, rewrite func([]byte) []byte,
) error {
	return ServeGETWithOptions(c, d, repo, repoRelativePath, upstreamPath, coords, defaultContentType, maxAge, ServeOptions{Rewrite: rewrite})
}

// ServeOptions tunes how ServeGETWithOptions serves a path.
type ServeOptions struct {
	// Rewrite, when non-nil, transforms the body on the way out; see
	// ServeGETRewritten.
	Rewrite func([]byte) []byte
	// RewriteContentType, when set, restricts Rewrite to responses whose
	// media type is the one named here ("text/html"); a response of any
	// other type is served unrewritten. The upstream's content type is
	// known only once it has answered, so a format that rewrites one
	// kind of document and passes every other one through — a raw proxy
	// rewriting the links of an HTML directory index — says here which
	// document it rewrites.
	RewriteContentType string
	// MD5ETag makes a cache hit carry the validators a RubyGems compact index
	// (/versions, /info/<gem>) is served with upstream: ETag is the quoted MD5
	// of the body — Bundler before 2.5 checks the body it received against
	// the ETag as an MD5 and fails on anything else (#679) — and
	// Repr-Digest/Digest carry its sha-256, which later Bundlers verify. A
	// matching If-None-Match is answered 304. Without it a cache hit's ETag is
	// the body's sha256.
	MD5ETag bool
	// FallbackUpstreamPath, when non-empty, names a second upstream path for
	// the SAME artifact, tried when the primary path answers 404 (the upstream
	// does not host that name) or 401 (it refuses the scope). A Docker Hub
	// proxy uses it to reach an official image under "library/" after the
	// short name was refused (#757).
	//
	// The cache key stays repoRelativePath either way: the artifact is one
	// artifact, reachable under the name the client asked for. The fallback is
	// used only when it actually serves the request — a fallback that fails
	// leaves the primary path's answer untouched.
	FallbackUpstreamPath string
	// OnFallbackUsed is called when the fallback path served the request, so
	// the caller can remember the mapping and skip the failed primary path
	// next time.
	OnFallbackUsed func()
	// ContentType, when set, is the media type the response is served with,
	// whatever the upstream answered and whatever the cached copy recorded.
	//
	// It is what a path needs whose upstream bytes are served in another
	// flavor: a Yum upstream publishes its metadata documents compressed, and
	// the canonical name a group merges at ("repodata/primary.xml") is
	// answered with the decompressed document — the cached copy stays the
	// upstream's own bytes, and this says how they are served.
	//
	// The cached copy keeps the upstream's media type; the override applies to
	// the response only.
	ContentType string
}

// rewriteFor returns the rewrite to apply to a body of the given content
// type, or nil when none applies: no rewrite was asked for, or the rewrite
// is restricted to a kind of document this body is not.
func (o ServeOptions) rewriteFor(contentType string) func([]byte) []byte {
	if o.Rewrite == nil {
		return nil
	}
	if o.RewriteContentType != "" && !sameMediaType(contentType, o.RewriteContentType) {
		return nil
	}
	return o.Rewrite
}

// sameMediaType reports whether contentType is the named media type. The
// parameters are ignored: "text/html; charset=utf-8" is "text/html".
func sameMediaType(contentType, want string) bool {
	got, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(got), strings.TrimSpace(want))
}

// ServeGETWithOptions is ServeGET with the per-path behavior in opts.
func ServeGETWithOptions(c *gin.Context, d formats.Deps, repo *domain.Repository, repoRelativePath, upstreamPath string,
	coords base.Coords, defaultContentType string, maxAge time.Duration, opts ServeOptions,
) error {
	ctx := c.Request.Context()
	if repo.Type != domain.TypeProxy {
		return fmt.Errorf("repoproxy: repository %q is not a proxy", repo.Name)
	}

	upJoin := upstreamPath
	if upJoin == "" {
		upJoin = repoRelativePath
	}

	switch c.Request.Method {
	case http.MethodGet, http.MethodHead:
	default:
		return fmt.Errorf("repoproxy: unsupported method %s", c.Request.Method)
	}

	var release func(...outcome)
	var joined *fillEntry
	// Retry the cache lookup after another owner publishes its outcome.
	for attempt := 0; ; attempt++ {
		asset, err := d.Assets.GetByPath(ctx, repo.Name, repoRelativePath)
		if err != nil && !errors.Is(err, repository.ErrNotFound) {
			return fmt.Errorf("repoproxy: asset lookup: %w", err)
		}
		if asset != nil {
			cacheStore, storeErr := cacheFetchStore(ctx, d, asset)
			if storeErr != nil {
				return fmt.Errorf("repoproxy: resolve cached blob store: %w", storeErr)
			}
			rc, _, blobErr := cacheStore.Get(ctx, asset.BlobKey)
			if blobErr == nil {
				// Metadata freshness: a stale cached copy of mutable metadata is
				// revalidated against upstream before a GET serves it. A copy
				// fetched from a previous remote_url is fetched again in full
				// whatever its age, for HEAD too: it describes another remote's
				// document. Immutable content (maxAge == 0) always serves
				// straight from cache.
				if joined == nil && maxAge > 0 &&
					((c.Request.Method == http.MethodGet && time.Since(asset.LastModified) > maxAge) ||
						FromPreviousRemote(repo, asset)) {
					return revalidateAndServe(c, d, repo, asset, repoRelativePath, upJoin, coords, defaultContentType, rc, opts)
				}
				serveCachedAsset(c, d, asset, rc, opts)
				return nil
			}
			// Blob file missing from cache storage (storage path changed or file deleted).
			// Fall through to upstream fetch so the client gets content and the cache is repaired.
		}

		if attempt > 0 {
			if joined != nil && joined.outcome.status >= 400 && joined.outcome.status <= 599 {
				c.Status(joined.outcome.status)
				c.Writer.WriteHeaderNow()
				return nil
			}
			// 304, transport errors and quota skips have no registered body.
			// Only these outcomes permit a remaining wave of independent fetches.
			break
		}
		entry, ownerRelease := cacheFills.acquire(fillKey(c, repo.Name, repoRelativePath))
		release = ownerRelease
		if release != nil {
			defer release()
			// A previous owner may have completed between our lookup and acquire.
			continue
		}
		select {
		case <-entry.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		joined = entry
	}
	if release == nil {
		release = func(...outcome) {}
	}
	return fetchAndCache(c, d, repo, repoRelativePath, upJoin, coords, defaultContentType, opts.Rewrite, release, opts)
}

func fillKey(c *gin.Context, repo, path string) string {
	// Trim optional whitespace without changing case-sensitive validator values
	// or media-type parameters. Different representations never share a fill.
	normalize := func(name string) string {
		values := append([]string(nil), c.Request.Header.Values(name)...)
		for i, value := range values {
			values[i] = strings.TrimSpace(value)
		}
		return strings.Join(values, ",")
	}
	return base.BlobKey(repo, path) + "\x00" + normalize("Accept") + "\x00" + normalize("If-None-Match")
}

// fetchAndCache handles a cache miss (or a cache entry whose blob went missing):
// it fetches from upstream, forwarding the client's own conditional headers, and
// on success stores the blob and serves it.
func fetchAndCache(c *gin.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, upJoin string, coords base.Coords, defaultContentType string,
	rewrite func([]byte) []byte, release func(...outcome), opts ServeOptions,
) error {
	ctx := context.WithoutCancel(c.Request.Context())

	baseRemote, err := RemoteURL(repo)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return nil
	}
	upstream, err := JoinURL(baseRemote, upJoin)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return nil
	}

	upHdr := http.Header{}
	if ac := c.GetHeader("Accept"); ac != "" {
		upHdr.Set("Accept", ac)
	}
	if inm := c.GetHeader("If-None-Match"); inm != "" {
		upHdr.Set("If-None-Match", inm)
	}
	// Do not forward client Authorization to Docker Hub — Docker sends Nexspence Basic
	// credentials; Hub would reject them. Docker Hub anonymous pulls use auth.docker.io token.

	// Docker/registry clients often probe with HEAD. Upstream HEAD has no body, so we cannot
	// cache — always use GET upstream when we need to populate the blob (HEAD or GET miss).
	upstreamMethod := c.Request.Method
	if upstreamMethod == http.MethodHead {
		upstreamMethod = http.MethodGet
	}

	resp, err := fetchWithFallback(ctx, repo, upstreamMethod, upstream, baseRemote, upHdr, opts)
	if err != nil {
		release(outcome{err: err})
		DispatchProxyError(d, repo.Name, repoRelativePath, upstream, err)
		if upstreamMiss(c, http.StatusBadGateway) {
			c.Status(http.StatusNotFound)
			return nil
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream fetch failed: " + err.Error()})
		return nil
	}
	defer func() {
		if rewrite != nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
			_ = resp.Body.Close()
		}
	}()

	if resp.StatusCode == http.StatusNotModified {
		release(outcome{status: resp.StatusCode})
		copyRespHeaders(c.Writer.Header(), resp.Header)
		c.Status(http.StatusNotModified)
		return nil
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		release(outcome{status: resp.StatusCode})
		// A 404 is "not there" — a miss the group understands already. Any
		// other status means the member could not answer, and a member that
		// could not answer must not decide what the group serves (#847).
		if resp.StatusCode != http.StatusNotFound && upstreamMiss(c, resp.StatusCode) {
			c.Status(http.StatusNotFound)
			return nil
		}
		copyRespHeaders(c.Writer.Header(), resp.Header)
		c.Status(resp.StatusCode)
		c.Writer.WriteHeaderNow()
		_, _ = io.Copy(c.Writer, resp.Body)
		return nil
	}

	return storeAndServeResponse(c, d, repo, repoRelativePath, defaultContentType, coords, resp, opts, release)
}

// upstreamMissesName reports whether an upstream status means "I do not host
// that name": 404 for a name the registry does not have, and 401 for a name the
// registry refuses to serve under that scope — which is how Docker Hub answers
// an official image asked for by its short name ("nginx" instead of
// "library/nginx"). A 401 that is a credential problem is not answered
// differently: the fallback simply fails and the original answer stands.
func upstreamMissesName(status int) bool {
	return status == http.StatusNotFound || status == http.StatusUnauthorized
}

// upstreamMiss reports an upstream failure during a group fan-out.
//
// Straight at the proxy, the upstream's own status is the answer: a client that
// asked a mirror directly must learn that the mirror refused. As a member of a
// group, the same refusal means the member could not answer — and a member
// that could not answer must not decide what the group serves (#847): a group
// of two mirrors, one of which wants a credential, has to serve what the other
// one holds. The answer becomes a miss so the group asks the next member, and
// the status is kept on the context so the group can report what broke when
// no member can serve.
func upstreamMiss(c *gin.Context, status int) bool {
	if !c.GetBool(formats.GroupMemberKey) {
		return false
	}
	c.Set(formats.UpstreamFailureKey, status)
	return true
}

// UpstreamMissesName reports whether an upstream status means "I do not host
// that name". Callers that resolve an image name themselves use it to decide
// whether to try the name the upstream uses for it (#757).
func UpstreamMissesName(status int) bool {
	return upstreamMissesName(status)
}

// fetchWithFallback fetches the upstream path and, when the upstream does not
// know that name, the fallback path for the same artifact.
//
// The fallback response replaces the primary one only when it actually serves
// the request: a fallback that fails leaves the primary answer untouched, with
// its body intact. The caller is told through opts.OnFallbackUsed, so it can
// remember the mapping and skip the failed primary path next time.
func fetchWithFallback(ctx context.Context, repo *domain.Repository, method, upstreamURL, baseRemote string, hdr http.Header, opts ServeOptions) (*http.Response, error) {
	resp, err := fetchUpstreamWithDockerHubAuth(ctx, repo, ClientFor(repo), method, upstreamURL, baseRemote, hdr)
	if err != nil {
		return nil, err
	}
	if opts.FallbackUpstreamPath == "" || !upstreamMissesName(resp.StatusCode) {
		return resp, nil
	}
	alt, ok := tryFallbackUpstream(ctx, repo, method, baseRemote, opts.FallbackUpstreamPath, hdr)
	if !ok {
		return resp, nil
	}
	// The fallback served the request: the primary answer is dropped, and its
	// body drained so the connection stays reusable.
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if opts.OnFallbackUsed != nil {
		opts.OnFallbackUsed()
	}
	return alt, nil
}

// tryFallbackUpstream asks the upstream for the same artifact under the
// fallback path. It returns the response only when the fallback actually
// serves the request — a fallback that fails is not an error here, it just
// does not answer, and the primary answer stands.
func tryFallbackUpstream(ctx context.Context, repo *domain.Repository, method, baseRemote, fallbackPath string, hdr http.Header) (*http.Response, bool) {
	fallbackURL, err := JoinURL(baseRemote, fallbackPath)
	if err != nil {
		return nil, false
	}
	alt, err := fetchUpstreamWithDockerHubAuth(ctx, repo, ClientFor(repo), method, fallbackURL, baseRemote, hdr)
	if err != nil {
		return nil, false
	}
	if alt.StatusCode != http.StatusOK && alt.StatusCode != http.StatusNotModified {
		_ = alt.Body.Close()
		return nil, false
	}
	return alt, true
}

// revalidateAndServe is invoked when a cached metadata asset is older than its
// TTL, or was fetched from a previous remote_url. It asks upstream for a fresh
// copy with a conditional request and:
//   - 304 Not Modified → refresh the asset's freshness timestamp, serve the cache;
//   - 2xx             → replace the cached blob and serve the new copy;
//   - upstream error / other status → serve the stale cache so clients (e.g.
//     `apt update`) keep working, and record a proxy_error for the failure.
//
// A copy the previous remote_url served, or one whose source is not recorded,
// is asked for unconditionally (see UnconditionalRevalidation), and a 304 to
// that request confirms nothing. For a copy the previous remote_url served, a
// status saying the current remote does not serve the document (see
// RemoteLacksDocument) ends it: the request — and every request that waited
// on this revalidation — is answered with that miss rather than the copy, and
// a 404 or 410 drops the copy (#887).
//
// It takes ownership of rc (the open cache blob) and always closes it.
func revalidateAndServe(c *gin.Context, d formats.Deps, repo *domain.Repository, asset *domain.Asset,
	repoRelativePath, upJoin string, coords base.Coords, defaultContentType string, rc io.ReadCloser, opts ServeOptions,
) error {
	ctx := context.WithoutCancel(c.Request.Context())
	entry, release := cacheFills.acquire("revalidate:" + fillKey(c, repo.Name, repoRelativePath))
	if release == nil {
		return serveAfterRevalidation(ctx, c, d, repo, asset, repoRelativePath, entry, rc, opts)
	}
	defer release()
	// Another owner may have refreshed the asset before this acquire.
	fresh, lookupErr := d.Assets.GetByPath(ctx, repo.Name, repoRelativePath)
	if lookupErr == nil && fresh != nil && fresh.LastModified.After(asset.LastModified) && !FromPreviousRemote(repo, fresh) {
		store, storeErr := cacheFetchStore(ctx, d, fresh)
		if storeErr == nil {
			if body, _, getErr := store.Get(ctx, fresh.BlobKey); getErr == nil {
				_ = rc.Close()
				release()
				serveCachedAsset(c, d, fresh, body, opts)
				return nil
			}
		}
	}

	baseRemote, err := RemoteURL(repo)
	if err != nil {
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	}
	upstream, err := JoinURL(baseRemote, upJoin)
	if err != nil {
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	}

	upHdr := http.Header{}
	if ac := c.GetHeader("Accept"); ac != "" {
		upHdr.Set("Accept", ac)
	}
	// Conditional revalidation: request a fresh body only if the resource changed
	// since we cached it. We seed If-Modified-Since from the asset's stored
	// timestamp (the moment we last fetched/validated). We deliberately do NOT
	// derive If-None-Match from our SHA256: upstreams don't recognize our content
	// hash as their ETag, and per RFC 7232 If-None-Match would take precedence over
	// If-Modified-Since, forcing a 200 on every request and defeating revalidation.
	// A copy the previous remote_url served, or one whose source is not
	// recorded, is not revalidated conditionally: it is asked for whole.
	unconditional := UnconditionalRevalidation(repo, asset)
	if !asset.LastModified.IsZero() && !unconditional {
		upHdr.Set("If-Modified-Since", asset.LastModified.UTC().Format(http.TimeFormat))
	}

	resp, err := fetchWithFallback(ctx, repo, http.MethodGet, upstream, baseRemote, upHdr, opts)
	if err != nil {
		// Upstream unreachable → serve stale cache so metadata consumers keep working.
		DispatchProxyError(d, repo.Name, repoRelativePath, upstream, err)
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	}
	defer func() {
		if opts.Rewrite != nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
			_ = resp.Body.Close()
		}
	}()

	fromOldRemote := FromPreviousRemote(repo, asset)
	switch {
	case resp.StatusCode == http.StatusNotModified && unconditional:
		// No condition was sent, so a 304 confirms nothing. Serve the copy as
		// stale, without making it current — and without a proxy error: an
		// upstream that answers so does it on every request.
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	case resp.StatusCode == http.StatusNotModified:
		// Upstream confirms our copy is current: refresh freshness and serve cache.
		// Use context.Background so the touch survives request cancellation.
		if d.Assets != nil {
			_ = d.Assets.TouchLastModified(context.Background(), asset.ID)
		}
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		// Upstream returned a newer copy: replace the cached blob and serve it.
		_ = rc.Close()
		return storeAndServeResponse(c, d, repo, repoRelativePath, defaultContentType, coords, resp, opts, release)
	case fromOldRemote && RemoteLacksDocument(resp.StatusCode):
		// The current remote does not serve the document. The copy the
		// previous remote served is no answer for it; when the current remote
		// does not have the document at all, it is dropped, so a later failure
		// of the current remote does not bring it back.
		_ = rc.Close()
		if MissDropsCopy(resp.StatusCode) {
			if err := dropIfUnchanged(ctx, d, repo, repoRelativePath, asset); err != nil {
				DispatchProxyError(d, repo.Name, repoRelativePath, upstream, fmt.Errorf("drop the previous remote's copy: %w", err))
			}
		}
		release(outcome{status: resp.StatusCode})
		relayMiss(c, resp)
		return nil
	default:
		// Any other status (404/410/5xx): don't discard a good cache on a transient
		// upstream hiccup — serve stale and record the anomaly. A copy the
		// previous remote_url served is kept only through failures, not
		// through a miss (handled above).
		DispatchProxyError(d, repo.Name, repoRelativePath, upstream,
			fmt.Errorf("revalidation returned status %d", resp.StatusCode))
		release()
		serveCachedAsset(c, d, asset, rc, opts)
		return nil
	}
}

// serveAfterRevalidation answers a request that waited on another request's
// revalidation of the same path. It never revalidates again, even when an
// upstream failure left the cached copy stale: it serves the copy as it is
// now — unless the revalidation learned that the current remote does not
// serve a copy the previous remote_url did.
func serveAfterRevalidation(ctx context.Context, c *gin.Context, d formats.Deps, repo *domain.Repository,
	asset *domain.Asset, repoRelativePath string, entry *fillEntry, rc io.ReadCloser, opts ServeOptions,
) error {
	select {
	case <-entry.done:
	case <-c.Request.Context().Done():
		_ = rc.Close()
		return c.Request.Context().Err()
	}
	fresh, lookupErr := d.Assets.GetByPath(ctx, repo.Name, repoRelativePath)
	if lookupErr != nil {
		fresh = nil
	}
	current := asset
	if fresh != nil {
		current = fresh
	}
	if RemoteLacksDocument(entry.outcome.status) && FromPreviousRemote(repo, current) {
		_ = rc.Close()
		respondMiss(c, entry.outcome.status)
		return nil
	}
	if fresh != nil {
		if store, err := cacheFetchStore(ctx, d, fresh); err == nil {
			if body, _, err := store.Get(ctx, fresh.BlobKey); err == nil {
				_ = rc.Close()
				serveCachedAsset(c, d, fresh, body, opts)
				return nil
			}
		}
	}
	serveCachedAsset(c, d, asset, rc, opts)
	return nil
}

// relayMiss answers with the upstream's miss, as a miss when the request is
// a group member's (see upstreamMiss).
func relayMiss(c *gin.Context, resp *http.Response) {
	if resp.StatusCode != http.StatusNotFound && upstreamMiss(c, resp.StatusCode) {
		c.Status(http.StatusNotFound)
		c.Writer.WriteHeaderNow()
		return
	}
	copyRespHeaders(c.Writer.Header(), resp.Header)
	c.Status(resp.StatusCode)
	c.Writer.WriteHeaderNow()
	if c.Request.Method != http.MethodHead {
		_, _ = io.Copy(c.Writer, resp.Body)
	}
}

// storeAndServeResponse streams a successful (2xx) upstream response to the
// client while persisting it to the blob store and registering the DB asset,
// replacing any prior cache entry for repoRelativePath.
func storeAndServeResponse(c *gin.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, defaultContentType string, coords base.Coords, resp *http.Response, opts ServeOptions, release func(...outcome),
) (returnErr error) {
	defer abortStreamOnError(c, &returnErr)
	ctx := context.WithoutCancel(c.Request.Context())

	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = defaultContentType
	}
	// The rewrite may be restricted to one kind of document; a body of any
	// other type is served as it came.
	rewrite := opts.rewriteFor(ct)
	// The media type the response carries. The cached copy keeps the
	// upstream's own type; this is what the client is told.
	serveCT := servedContentType(ct, opts)

	// Rewritten metadata cannot stream: buffer the upstream body, persist the
	// ORIGINAL to the cache (hashes over the original), and serve the client
	// the transformed copy. Metadata documents are small, so buffering is fine.
	if rewrite != nil {
		// Same cap and +1 trick as serveCachedAsset's re-read below: a
		// hostile, compromised, or simply oversized-by-accident upstream
		// otherwise buffers without limit before any quota/size check runs.
		limit := rewrittenMetadataLimit(d)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if readErr != nil {
			return fmt.Errorf("proxy metadata read: %w", readErr)
		}
		if int64(len(body)) > limit {
			return fmt.Errorf("proxy metadata exceeds the %d byte rewrite size limit", limit)
		}
		if err := storeOriginal(ctx, c, d, repo, repoRelativePath, ct, coords, body, release); err != nil {
			return err
		}
		release()
		copyRespHeaders(c.Writer.Header(), resp.Header)
		c.Writer.Header().Del("Content-Length") // length changes after rewrite
		// gin's Data only sets the media type when the header is still empty,
		// and the upstream's own Content-Type was just copied in — so the
		// served type is set explicitly.
		c.Writer.Header().Set("Content-Type", serveCT)
		if c.Request.Method == http.MethodHead {
			c.Header("Content-Type", serveCT)
			c.Status(resp.StatusCode)
			return nil
		}
		c.Data(resp.StatusCode, serveCT, rewrite(body))
		return nil
	}

	copyRespHeaders(c.Writer.Header(), resp.Header)
	c.Header("Content-Type", serveCT)
	c.Status(resp.StatusCode)
	method := c.Request.Method
	tee := newClientTee(effectiveClientTeeBufferBytes())
	var sink io.Writer = tee
	if method == http.MethodHead {
		sink = io.Discard
	}
	resultCh := make(chan streamFillResult, 1)
	go func() {
		result := fillStreamSafely(ctx, d, repo, repoRelativePath, ct, coords, resp, sink, method)
		switch {
		case result.asset != nil:
			release(outcome{})
		case result.err != nil:
			release(outcome{err: result.err})
		default:
			release(outcome{status: resp.StatusCode})
		}
		tee.close()
		resultCh <- result
	}()
	var clientErr error
	if method != http.MethodHead {
		for {
			chunk, ok := tee.next()
			if !ok {
				break
			}
			if _, clientErr = c.Writer.Write(chunk); clientErr != nil {
				break
			}
			if clientErr = c.Request.Context().Err(); clientErr != nil {
				break
			}
		}
	}
	// Even after client cancellation the detached fill must finish before our
	// safety-net release (and the caller's response-body close) runs.
	result := <-resultCh
	if result.cleanup {
		defer dropUnreferencedBlob(ctx, d, repo, repoRelativePath, result.store, result.blobKey)
	}
	if clientErr != nil {
		return fmt.Errorf("proxy client write: %w", clientErr)
	}
	if result.err != nil {
		return result.err
	}
	if result.skip {
		defer func() { _ = resp.Body.Close() }()
		// There is no cache fill when the pre-check rejects storage. Release
		// waiters immediately and preserve the ordinary uncached stream.
		if method != http.MethodHead {
			_, clientErr = io.Copy(c.Writer, resp.Body)
		}
		return clientErr
	}
	lagging, sent := tee.progress()
	if lagging && method != http.MethodHead {
		rc, _, err := result.store.Get(ctx, result.blobKey)
		if err != nil {
			return fmt.Errorf("proxy catch-up open: %w", err)
		}
		defer func() { _ = rc.Close() }()
		// BlobStore has no range GET. Re-read the stored blob and discard the
		// ordered prefix; Azure therefore downloads this prefix a second time.
		if _, err = io.CopyN(io.Discard, rc, sent); err != nil {
			return fmt.Errorf("proxy catch-up skip: %w", err)
		}
		if _, err = io.Copy(c.Writer, rc); err != nil {
			return fmt.Errorf("proxy catch-up write: %w", err)
		}
	}
	return nil
}

type streamFillResult struct {
	asset         *domain.Asset
	store         storage.BlobStore
	blobKey       string
	size          int64
	err           error
	skip, cleanup bool
}

// fillStreamSafely runs a cache fill and turns a panic inside it into an
// ordinary failure.
//
// The fill runs on its own goroutine, where gin's recovery middleware does not
// reach: an unrecovered panic there takes the whole process down, so one
// misbehaving blob store driver would take every repository with it. Before
// the fill moved off the request goroutine the same panic was recovered into a
// 500 for that one request.
//
// The response body is closed here as well: a panic can leave it open, and an
// open body keeps the upstream connection — and the host permit that goes with
// it — occupied.
func fillStreamSafely(ctx context.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, ct string, coords base.Coords, resp *http.Response, clientSink io.Writer, method string,
) (result streamFillResult) {
	defer func() {
		if r := recover(); r != nil {
			_ = resp.Body.Close()
			result = streamFillResult{err: fmt.Errorf("proxy cache fill panic: %v", r)}
		}
	}()
	return fillStream(ctx, d, repo, repoRelativePath, ct, coords, resp, clientSink, method)
}

func fillStream(ctx context.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, ct string, coords base.Coords, resp *http.Response, clientSink io.Writer, method string,
) streamFillResult {
	// Quota gate (#189): when caching this artifact would exceed the repository
	// or blob-store quota, serve it straight from upstream and skip the cache —
	// clients keep working, the cache stops growing. Any check failure skips the
	// cache the same way: a DB blip during the check is not a license to cache
	// with no quota applied (#328).
	if resp.ContentLength > 0 {
		if qErr := base.CheckQuota(ctx, d, repo, resp.ContentLength); qErr != nil {
			return streamFillResult{skip: true}
		}
	}

	bodyClosed := false
	defer func() {
		if !bodyClosed {
			_ = resp.Body.Close()
		}
	}()

	blobKey := base.BlobKey(repo.Name, repoRelativePath)
	sha256h := sha256.New()
	sha1h := sha1.New() //nolint:gosec // protocol checksum, not security
	md5h := md5.New()   //nolint:gosec // protocol checksum, not security

	// Resolve the physical blob store for this repo so the write location matches
	// what RegisterStoredBlob will record in the DB asset row.
	resolvedID, resolvedName, physStore, resolveErr := base.ResolveBlobStore(ctx, d, repo)
	if resolveErr != nil {
		return streamFillResult{err: fmt.Errorf("proxy cache store: %w", resolveErr)}
	}

	pr, pw := io.Pipe()
	putErrCh := make(chan error, 1)
	go func() {
		// A panic in the storage driver must not take the process down: this
		// goroutine has no recovery middleware above it, and the fill it
		// belongs to still owes its waiters an outcome.
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("proxy cache store panic: %v", r)
			}
			// The io.Copy below runs on the client's own request goroutine, so a Put
			// that returns without draining pr — a disk-full or permission failure
			// fails before reading a single byte — would block that copy on
			// pw.Write forever: no response, no error, no timeout (#367). Closing
			// the read end makes the pending write return io.ErrClosedPipe at once,
			// and is a no-op once the pipe has already drained normally.
			_ = pr.Close()
			putErrCh <- err
		}()
		err = physStore.Put(ctx, blobKey, pr, resp.ContentLength)
	}()

	hashes := io.MultiWriter(sha256h, sha1h, md5h)
	mw := io.MultiWriter(pw, hashes, clientSink)

	written, copyErr := io.Copy(mw, resp.Body)
	// Release the host inflight permit as soon as the upstream is consumed,
	// independently of the owner's client writes and cache catch-up.
	_ = resp.Body.Close()
	bodyClosed = true
	_ = pw.CloseWithError(copyErr)
	putErr := <-putErrCh

	if copyErr != nil || putErr != nil {
		// No cleanup by blob key here (#198). A failed Put publishes nothing —
		// it stages under its own temp path and removes it on error (#196) — and
		// a copy error always fails the Put too, since the pipe is closed with
		// that error. So the only thing at blobKey is someone else's data: the
		// copy already cached at this path, or one a concurrent fill just
		// published and registered. Deleting it leaves an asset row with no
		// bytes behind it; leaving it costs nothing.
		return streamFillResult{err: fmt.Errorf("proxy cache write: %w", errors.Join(copyErr, putErr))}
	}

	sha256sum := hex.EncodeToString(sha256h.Sum(nil))
	sha1sum := hex.EncodeToString(sha1h.Sum(nil))
	md5sum := hex.EncodeToString(md5h.Sum(nil))

	size := written
	if size <= 0 {
		if s, e := physStore.Size(ctx, blobKey); e == nil {
			size = s
		}
	}

	// Post-write quota gate for upstreams that don't declare Content-Length: the
	// client already has the bytes, so just drop the over-quota blob unregistered.
	// A check that failed to evaluate drops the blob the same way — fail closed,
	// but the client keeps its stream (#328).
	if resp.ContentLength <= 0 && size > 0 {
		if qErr := base.CheckQuota(ctx, d, repo, size); qErr != nil {
			// Keep the stored body available until a lagging client catches up.
			return streamFillResult{store: physStore, blobKey: blobKey, cleanup: true, size: size}
		}
	}

	// Use context.Background so DB registration survives request context cancellation
	// after streaming (client closes connection once all bytes are received).
	regAsset, regErr := base.RegisterStoredBlob(ctx, d, repo, repoRelativePath, ct, coords, blobKey, sha256sum, sha1sum, md5sum, size, resolvedID, resolvedName)
	if regErr != nil {
		return streamFillResult{err: regErr}
	}
	// Count a download only for GET. Otherwise a HEAD probe + GET hit would
	// double-count the same pull.
	if regAsset != nil && regAsset.ID != "" && method == http.MethodGet && d.Downloads != nil {
		d.Downloads.Add(regAsset.ID)
	}
	return streamFillResult{asset: regAsset, store: physStore, blobKey: blobKey, size: size}
}

// dropUnreferencedBlob removes a blob this request wrote but will not register,
// but only while no asset row points at that path. The blob key is shared by
// every request caching the same artifact, so an existing row means the bytes
// belong to a cache entry — either the one that was already there or one a
// concurrent fill just registered — and deleting them would leave that row
// pointing at nothing (#198). The check narrows the window to the gap between
// the lookup and the delete; it cannot close it without store-level ownership.
func dropUnreferencedBlob(ctx context.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath string, physStore storage.BlobStore, blobKey string,
) {
	if d.Assets != nil {
		existing, err := d.Assets.GetByPath(ctx, repo.Name, repoRelativePath)
		if err == nil && existing != nil {
			return
		}
	}
	_ = physStore.Delete(ctx, blobKey)
}

// storeOriginal persists an already-buffered upstream body to the blob store
// and registers the DB asset (the buffered counterpart of the streaming path
// in storeAndServeResponse, used when a rewrite forces buffering).
func storeOriginal(ctx context.Context, c *gin.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, ct string, coords base.Coords, body []byte, release func(...outcome),
) error {
	// Quota gate (#189): over-quota metadata is served (rewritten) but not
	// cached; a check that failed to evaluate skips the cache the same way (#328).
	if qErr := base.CheckQuota(ctx, d, repo, int64(len(body))); qErr != nil {
		release(outcome{status: http.StatusOK})
		return nil //nolint:nilerr // deliberate: skip the cache, never fail the served response
	}

	blobKey := base.BlobKey(repo.Name, repoRelativePath)
	resolvedID, resolvedName, physStore, resolveErr := base.ResolveBlobStore(ctx, d, repo)
	if resolveErr != nil {
		return fmt.Errorf("proxy cache store: %w", resolveErr)
	}
	if err := physStore.Put(ctx, blobKey, bytes.NewReader(body), int64(len(body))); err != nil {
		return fmt.Errorf("proxy cache write: %w", err)
	}
	sha256sum := fmt.Sprintf("%x", sha256.Sum256(body))
	sha1sum := fmt.Sprintf("%x", sha1.Sum(body)) //nolint:gosec // protocol checksum, not security
	md5sum := fmt.Sprintf("%x", md5.Sum(body))   //nolint:gosec // protocol checksum, not security

	// context.Background so DB registration survives request cancellation.
	regAsset, regErr := base.RegisterStoredBlob(context.Background(), d, repo, repoRelativePath, ct, coords,
		blobKey, sha256sum, sha1sum, md5sum, int64(len(body)), resolvedID, resolvedName)
	if regErr != nil {
		return regErr
	}
	release(outcome{})
	if regAsset != nil && regAsset.ID != "" && c.Request.Method == http.MethodGet && d.Downloads != nil {
		d.Downloads.Add(regAsset.ID)
	}
	return nil
}

// DispatchProxyError records an upstream fetch/revalidation failure via the
// webhook bus (the package's proxy-error reporting channel), if configured.
// Exported because format handlers that talk upstream outside ServeGET — the OCI
// referrers endpoint, for one — must report a failure the same way; formats.Deps
// carries no logger, so this bus is the only operator-facing channel they have.
//
// path is the path on THIS side: the repository-relative path the client asked
// for, which for a cached artifact is also its asset path and cache key. It is
// not the upstream path — the upstream side of the request is the separate
// upstream argument, which carries the full URL actually requested. Every caller
// must pass the same side, or the payload's "path" key would mean one thing per
// caller and be unreadable to whoever consumes the webhook.
func DispatchProxyError(d formats.Deps, repoName, path, upstream string, cause error) {
	if d.Webhooks == nil {
		return
	}
	d.Webhooks.Dispatch(domain.WebhookPayload{
		Event:      domain.EventProxyError,
		Timestamp:  time.Now(),
		Repository: repoName,
		Asset: map[string]any{
			"path":     path,
			"upstream": upstream,
			"error":    cause.Error(),
		},
	})
}

// CargoIndexUpstreamPath strips the local /index/ route prefix before a
// sparse-index request leaves for the upstream registry (#347): the prefix is
// this codebase's own URL scheme, and index.crates.io's real keys are
// "se/rd/serde", not "index/se/rd/serde". Non-index paths pass through.
func CargoIndexUpstreamPath(p string) string {
	if rest, ok := strings.CutPrefix(p, "/index/"); ok {
		return "/" + rest
	}
	return p
}

// NPMMetadataPath returns the path segment npmjs.org uses for metadata (scoped packages use %2F).
func NPMMetadataPath(pkgPath string) string {
	pkg := strings.Trim(strings.TrimPrefix(pkgPath, "/"), "/")
	if strings.HasPrefix(pkg, "@") {
		slash := strings.Index(pkg, "/")
		if slash > 0 {
			return pkg[:slash] + "%2F" + pkg[slash+1:]
		}
	}
	return pkg
}

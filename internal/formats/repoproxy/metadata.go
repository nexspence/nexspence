package repoproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/repository"
)

// Metadata is a proxy's copy of a mutable metadata document.
type Metadata struct {
	// Asset is the stored copy.
	Asset *domain.Asset
	// Body is the document when it was fetched but could not be stored
	// because the repository quota left no room for it: the caller can still
	// use it, as ServeGET still relays a document it cannot cache.
	Body []byte
}

// CachedMetadata keeps a proxy's stored copy of a mutable metadata document
// up to date and returns it — the copy ServeGET keeps when it relays the
// document, for a format that needs the document itself: a Helm proxy parses
// its upstream index.yaml rather than relaying it.
//
// The copy is fetched from upstreamPath (repoRelativePath when empty) and
// stored under repoRelativePath. A copy younger than maxAge is returned as it
// is, whichever node stored it. An older one is revalidated with a conditional
// request: 304 refreshes its timestamp, 2xx replaces it. A copy whose blob has
// gone missing is fetched again in full. When upstream cannot be reached or
// answers anything else, the stale copy is returned together with the error,
// so the caller can keep using it; with no copy stored there is only the
// error. limit caps a document that has to be held in memory instead of
// stored.
func CachedMetadata(ctx context.Context, d formats.Deps, repo *domain.Repository,
	repoRelativePath, upstreamPath, defaultContentType string, maxAge time.Duration, limit int64,
) (Metadata, error) {
	if repo.Type != domain.TypeProxy {
		return Metadata{}, fmt.Errorf("repoproxy: repository %q is not a proxy", repo.Name)
	}
	asset, err := d.Assets.GetByPath(ctx, repo.Name, repoRelativePath)
	if err != nil && !errors.Is(err, repository.ErrNotFound) {
		return Metadata{}, fmt.Errorf("repoproxy: asset lookup: %w", err)
	}
	if asset != nil && !blobPresent(ctx, d, asset) {
		asset = nil
	}
	if asset != nil && time.Since(asset.LastModified) <= maxAge {
		return Metadata{Asset: asset}, nil
	}
	stale := Metadata{Asset: asset}

	upJoin := upstreamPath
	if upJoin == "" {
		upJoin = repoRelativePath
	}
	baseRemote, err := RemoteURL(repo)
	if err != nil {
		return stale, err
	}
	upstream, err := JoinURL(baseRemote, upJoin)
	if err != nil {
		return stale, err
	}
	hdr := http.Header{}
	if asset != nil && !asset.LastModified.IsZero() {
		hdr.Set("If-Modified-Since", asset.LastModified.UTC().Format(http.TimeFormat))
	}
	resp, err := fetchWithFallback(ctx, repo, http.MethodGet, upstream, baseRemote, hdr, ServeOptions{})
	if err != nil {
		DispatchProxyError(d, repo.Name, repoRelativePath, upstream, err)
		return stale, fmt.Errorf("upstream fetch failed: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusNotModified && asset != nil:
		_ = resp.Body.Close()
		if err := d.Assets.TouchLastModified(context.WithoutCancel(ctx), asset.ID); err != nil {
			return stale, nil //nolint:nilerr // the copy is current; only its timestamp is not
		}
		touched := *asset
		touched.LastModified = time.Now()
		return Metadata{Asset: &touched}, nil
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = defaultContentType
		}
		// Not a client download: the method only keeps the fill from counting
		// one. The version marks the component as metadata, as the formats
		// that cache metadata through ServeGET mark theirs.
		coords := base.Coords{Version: "metadata"}
		result := fillStreamSafely(ctx, d, repo, repoRelativePath, ct, coords, resp, io.Discard, http.MethodHead)
		switch {
		case result.err != nil:
			return stale, result.err
		case result.skip:
			// Refused before a byte was read: the body is still unread.
			defer func() { _ = resp.Body.Close() }()
			return unstored(stale, resp.Body, limit)
		case result.cleanup:
			// Written, then refused: read it back before dropping it.
			defer dropUnreferencedBlob(ctx, d, repo, repoRelativePath, result.store, result.blobKey)
			rc, _, err := result.store.Get(ctx, result.blobKey)
			if err != nil {
				return stale, err
			}
			defer func() { _ = rc.Close() }()
			return unstored(stale, rc, limit)
		}
		return Metadata{Asset: result.asset}, nil
	default:
		_ = resp.Body.Close()
		err := fmt.Errorf("upstream returned %d", resp.StatusCode)
		DispatchProxyError(d, repo.Name, repoRelativePath, upstream, err)
		return stale, err
	}
}

// unstored reads a document the quota kept out of storage, up to limit.
func unstored(stale Metadata, r io.Reader, limit int64) (Metadata, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return stale, fmt.Errorf("upstream read failed: %w", err)
	}
	if int64(len(body)) > limit {
		return stale, fmt.Errorf("upstream document exceeds %d bytes", limit)
	}
	return Metadata{Body: body}, nil
}

// blobPresent reports whether a stored copy's bytes are still there.
func blobPresent(ctx context.Context, d formats.Deps, asset *domain.Asset) bool {
	store, err := cacheFetchStore(ctx, d, asset)
	if err != nil {
		return false
	}
	ok, err := store.Exists(ctx, asset.BlobKey)
	return err == nil && ok
}

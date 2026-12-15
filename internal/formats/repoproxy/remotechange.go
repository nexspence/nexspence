package repoproxy

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/repository"
)

// FromPreviousRemote reports whether a stored copy was fetched from a remote
// other than repo's current remote_url (#887). Such a copy of mutable
// metadata is stale whatever its age, and must be fetched again in full:
// revalidating it would ask the new remote whether a document it never served
// has changed since, and a 304 would keep the old remote's content.
func FromPreviousRemote(repo *domain.Repository, asset *domain.Asset) bool {
	source := domain.CopySourceRemote(repo, asset)
	return source != "" && source != domain.ProxyRemote(repo)
}

// UnconditionalRevalidation reports whether a stored copy of metadata is
// revalidated without If-Modified-Since: one fetched from a previous
// remote_url, or one whose source is not recorded. An untracked copy was stored
// before sources were recorded — or by an instance still running an earlier
// version — and that version may have kept a previous remote's copy after a
// 304 (#887). Fetched whole once, it is repaired and tracked from then on;
// otherwise it is handled as any metadata: kept through every failure and miss.
func UnconditionalRevalidation(repo *domain.Repository, asset *domain.Asset) bool {
	return asset != nil && (asset.SourceRemote == "" || FromPreviousRemote(repo, asset))
}

// MissDropsCopy reports whether status, answered for a copy a previous
// remote_url served, drops the copy: the current remote does not have the
// document (404, 410). A refusal (401, 403) is a miss for the request but may
// pass — credentials, a rate limit, a WAF — so the copy is kept.
func MissDropsCopy(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone
}

// RemoteLacksDocument reports whether an upstream status says the remote does
// not serve the document: missing (404, 410), or refused, the way S3- and
// GCS-backed mirrors answer for a missing key (403) and a remote that wants
// credentials answers (401). For a copy a previous remote_url served that is
// the end of it, where a failure (5xx, a network error) is a hiccup the
// stored copy rides out.
func RemoteLacksDocument(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

// dropIfUnchanged deletes the stored copy at path when it is still asset, the
// copy just revalidated: another revalidation of the path — another Accept,
// another replica — may have stored the current remote's copy meanwhile, and
// that one must not be dropped.
func dropIfUnchanged(ctx context.Context, d formats.Deps, repo *domain.Repository, path string, asset *domain.Asset) error {
	current, err := d.Assets.GetByPath(ctx, repo.Name, path)
	if errors.Is(err, repository.ErrNotFound) || current == nil {
		return nil
	}
	if err != nil {
		return err
	}
	if current.ID != asset.ID || !current.LastModified.Equal(asset.LastModified) {
		return nil
	}
	return base.DeleteArtifact(ctx, d, repo.Name, path)
}

// respondMiss answers a request with status, as a miss when the request is a
// group member's (see upstreamMiss).
func respondMiss(c *gin.Context, status int) {
	if status != http.StatusNotFound && upstreamMiss(c, status) {
		status = http.StatusNotFound
	}
	c.Status(status)
	c.Writer.WriteHeaderNow()
}

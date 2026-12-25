// Package pub implements the Hosted Pub Repository Specification v2, the
// protocol of `dart pub` and `flutter pub`.
//
// The hosted URL is <base>/repository/<repo>. Layout below it:
//
//	GET    /api/packages/<pkg>                      → version listing
//	GET    /api/packages/<pkg>/versions/<v>         → one version (deprecated API)
//	GET    /api/packages/<pkg>/advisories           → proxied from upstream
//	GET    /packages/<pkg>/versions/<v>.tar.gz      → package archive
//	DELETE /packages/<pkg>/versions/<v>.tar.gz      → delete a version
//	GET    /api/packages/versions/new               → start publishing
//	POST   /api/packages/versions/newUpload         → multipart archive upload
//	GET    /api/packages/versions/newUploadFinish   → confirm publishing
package pub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
)

const (
	contentType = "application/vnd.pub.v2+json"

	listingPrefix = "/api/packages/"
	archivePrefix = "/packages/"

	newVersionPath = "/api/packages/versions/new"
	uploadPath     = "/api/packages/versions/newUpload"
	finishPath     = "/api/packages/versions/newUploadFinish"
)

var (
	listingRe    = regexp.MustCompile(`^/api/packages/([^/]+)$`)
	versionRe    = regexp.MustCompile(`^/api/packages/([^/]+)/versions/([^/]+)$`)
	advisoriesRe = regexp.MustCompile(`^/api/packages/([^/]+)/advisories$`)
	archiveRe    = regexp.MustCompile(`^/packages/([^/]+)/versions/([^/]+)\.tar\.gz$`)
)

// Handler serves the pub repository protocol.
type Handler struct{ deps formats.Deps }

// New creates a pub format Handler with the given dependencies.
func New(deps formats.Deps) *Handler { return &Handler{deps: deps} }

// Name returns the format identifier.
func (h *Handler) Name() string { return "pub" }

// ServeHTTP handles all requests for a pub repository.
func (h *Handler) ServeHTTP(c *gin.Context) {
	p := path.Clean("/" + strings.TrimPrefix(c.Param("path"), "/"))
	repoName := c.Param("repoName")

	repo, _ := h.deps.Repos.Get(c.Request.Context(), repoName)
	if repo != nil && repo.Type == domain.TypeProxy {
		h.serveProxy(c, repo, p)
		return
	}
	h.serveHosted(c, repo, repoName, p)
}

func (h *Handler) serveHosted(c *gin.Context, repo *domain.Repository, repoName, p string) {
	method := c.Request.Method
	read := method == http.MethodGet || method == http.MethodHead

	// Publishing addresses one repository; a group cannot fan it out.
	publishing := p == newVersionPath || p == uploadPath || p == finishPath
	switch {
	case publishing && c.GetBool(formats.GroupMemberKey):
		apiError(c, http.StatusNotFound, "publish to a hosted repository, not to a group")
	case p == newVersionPath && method == http.MethodGet:
		h.startPublish(c, repo, repoName)
	case p == uploadPath && method == http.MethodPost:
		h.upload(c, repo, repoName)
	case p == finishPath && method == http.MethodGet:
		pubJSON(c, http.StatusOK, gin.H{"success": gin.H{"message": "Package published."}})
	case listingRe.MatchString(p) && read:
		h.serveListing(c, repoName, listingRe.FindStringSubmatch(p)[1])
	case versionRe.MatchString(p) && read:
		m := versionRe.FindStringSubmatch(p)
		h.serveVersion(c, repoName, m[1], m[2])
	case archiveRe.MatchString(p) && read:
		h.serveArchive(c, repoName, p)
	case archiveRe.MatchString(p) && method == http.MethodDelete:
		if err := base.DeleteArtifact(c.Request.Context(), h.deps, repoName, p); err != nil {
			apiError(c, http.StatusNotFound, err.Error())
			return
		}
		c.Status(http.StatusNoContent)
	// A group can only move on to its next member on 404.
	case read:
		apiError(c, http.StatusNotFound, "not found")
	default:
		c.Status(http.StatusMethodNotAllowed)
	}
}

// repoURL is the hosted URL the client is talking to. A group member names the
// group, so that downloads come back through it.
func (h *Handler) repoURL(c *gin.Context, repoName string) string {
	if g := c.GetString(formats.GroupRepoKey); g != "" {
		repoName = g
	}
	base := ""
	if h.deps.PublicURL != nil {
		base = h.deps.PublicURL.PublicBaseURL(c.Request)
	}
	if base == "" {
		base = h.deps.BaseURL
	}
	return strings.TrimRight(base, "/") + "/repository/" + repoName
}

func (h *Handler) archiveURL(repoURL, name, version string) string {
	return repoURL + archivePath(name, version)
}

func archivePath(name, version string) string {
	return fmt.Sprintf("%s%s/versions/%s.tar.gz", archivePrefix, name, version)
}

func pubJSON(c *gin.Context, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	c.Data(status, contentType, body)
}

// apiError answers in the shape `dart pub` prints to the user.
func apiError(c *gin.Context, status int, message string) {
	pubJSON(c, status, gin.H{"error": gin.H{"code": http.StatusText(status), "message": message}})
}

// challenge refuses a publish request. The client drops its stored token on a
// 401, so a valid token lacking permission has to get 403.
func challenge(c *gin.Context, status int, message string) {
	c.Header("WWW-Authenticate", fmt.Sprintf(`Bearer realm="pub", message=%q`, message))
	apiError(c, status, message)
}

func (h *Handler) serveProxy(c *gin.Context, repo *domain.Repository, p string) {
	if repoproxy.RejectMutation(c, repo) {
		return
	}
	var err error
	switch {
	case archiveRe.MatchString(p):
		m := archiveRe.FindStringSubmatch(p)
		err = h.proxyArchive(c, repo, p, m[1], m[2])
	case listingRe.MatchString(p):
		name := listingRe.FindStringSubmatch(p)[1]
		repoURL := h.repoURL(c, repo.Name)
		err = repoproxy.ServeGETRewritten(c, h.deps, repo, p, "", metadataCoords(p), contentType,
			repoproxy.MetadataMaxAge(repo), func(body []byte) []byte { return h.rewriteListing(body, repoURL, name) })
	case versionRe.MatchString(p):
		m := versionRe.FindStringSubmatch(p)
		repoURL := h.repoURL(c, repo.Name)
		err = repoproxy.ServeGETRewritten(c, h.deps, repo, p, "", metadataCoords(p), contentType,
			repoproxy.MetadataMaxAge(repo), func(body []byte) []byte { return h.rewriteVersion(body, repoURL, m[1]) })
	case advisoriesRe.MatchString(p):
		err = repoproxy.ServeGET(c, h.deps, repo, p, "", metadataCoords(p), contentType, repoproxy.MetadataMaxAge(repo))
	default:
		apiError(c, http.StatusNotFound, "not found")
	}
	if err != nil {
		apiError(c, http.StatusBadGateway, err.Error())
	}
}

// metadataCoords keys a cached document by its path: it is not a version of a
// package.
func metadataCoords(p string) base.Coords {
	return base.Coords{Name: strings.TrimPrefix(p, "/"), Version: "metadata"}
}

// proxyArchive serves a cached archive, or fetches it from where the upstream
// listing says it is: only the listing's archive_url is part of the protocol,
// the path it takes is the upstream's business.
func (h *Handler) proxyArchive(c *gin.Context, repo *domain.Repository, p, name, version string) error {
	upstream := ""
	if asset, err := h.deps.Assets.GetByPath(c.Request.Context(), repo.Name, p); err != nil || asset == nil {
		upstream = h.upstreamArchiveURL(c, repo, name, version)
	}
	coords := base.Coords{Name: name, Version: version}
	return repoproxy.ServeGET(c, h.deps, repo, p, upstream, coords, "application/octet-stream", 0)
}

// upstreamArchiveURL returns "" when the listing does not say, leaving the
// conventional path to be tried.
func (h *Handler) upstreamArchiveURL(c *gin.Context, repo *domain.Repository, name, version string) string {
	resp, err := repoproxy.FetchUpstreamOnce(c.Request.Context(), repo, listingPrefix+name, "",
		http.Header{"Accept": []string{contentType}})
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var l listing
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListingBytes)).Decode(&l); err != nil {
		return ""
	}
	for _, v := range l.Versions {
		u, _ := v["archive_url"].(string)
		if v["version"] == version && (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
			return u
		}
	}
	return ""
}

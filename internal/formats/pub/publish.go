package pub

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
)

// extraPubspec is the component extra holding the published pubspec as JSON.
const extraPubspec = "pubspec"

// mayPublish reports whether the caller may write at filePath, answering the
// request when not. The repository's anonymous read access does not extend to
// publishing, and the client needs a Bearer challenge to know to send a token.
func (h *Handler) mayPublish(c *gin.Context, repo *domain.Repository, filePath string) bool {
	userID := c.GetString("userID")
	if userID == "" {
		challenge(c, http.StatusUnauthorized,
			"Publishing needs a Nexspence API token: run `dart pub token add <repository URL>`")
		return false
	}
	if h.deps.RBAC == nil || repo == nil {
		return true
	}
	ok, err := h.deps.RBAC.CanAccessRepo(c.Request.Context(), userID, c.GetStringSlice("roles"), repo, filePath, "write")
	if err != nil {
		apiError(c, http.StatusInternalServerError, "access check failed")
		return false
	}
	if !ok {
		challenge(c, http.StatusForbidden, "You are not allowed to publish to this repository")
	}
	return ok
}

func (h *Handler) startPublish(c *gin.Context, repo *domain.Repository, repoName string) {
	if !h.mayPublish(c, repo, uploadPath) {
		return
	}
	pubJSON(c, http.StatusOK, gin.H{"url": h.repoURL(c, repoName) + uploadPath, "fields": gin.H{}})
}

func (h *Handler) upload(c *gin.Context, repo *domain.Repository, repoName string) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxArchiveBytes)
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		apiError(c, http.StatusBadRequest, "expected a multipart 'file' field of at most 100 MB: "+err.Error())
		return
	}
	defer func() { _ = file.Close() }()

	spec, err := readPubspec(file)
	if err != nil {
		apiError(c, http.StatusBadRequest, err.Error())
		return
	}
	name, version, err := identity(spec)
	if err != nil {
		apiError(c, http.StatusBadRequest, err.Error())
		return
	}
	// A pubspec YAML can hold what JSON cannot, such as non-string map keys.
	specJSON, err := json.Marshal(spec)
	if err != nil {
		apiError(c, http.StatusBadRequest, "pubspec.yaml cannot be represented as JSON")
		return
	}
	filePath := archivePath(name, version)
	if !h.mayPublish(c, repo, filePath) {
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		apiError(c, http.StatusInternalServerError, err.Error())
		return
	}
	coords := base.Coords{Name: name, Version: version, Extra: map[string]any{extraPubspec: string(specJSON)}}
	if _, err := base.StoreArtifact(c.Request.Context(), h.deps, repoName, filePath,
		"application/octet-stream", coords, file, header.Size); err != nil {
		apiError(c, base.HTTPStatusForError(err), err.Error())
		return
	}
	c.Header("Location", h.repoURL(c, repoName)+finishPath)
	c.Status(http.StatusNoContent)
}

func (h *Handler) serveArchive(c *gin.Context, repoName, p string) {
	rc, asset, err := base.FetchArtifact(c.Request.Context(), h.deps, repoName, p)
	if err != nil {
		apiError(c, http.StatusNotFound, err.Error())
		return
	}
	defer func() { _ = rc.Close() }()
	if c.Request.Method == http.MethodHead {
		c.Header("Content-Length", strconv.FormatInt(asset.SizeBytes, 10))
		c.Status(http.StatusOK)
		return
	}
	c.DataFromReader(http.StatusOK, asset.SizeBytes, "application/octet-stream", rc, nil)
}

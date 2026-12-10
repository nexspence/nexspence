package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/oci"
	"github.com/nexspence-oss/nexspence/internal/service"
)

// SBOMHandler handles on-demand SBOM generation for hosted OCI images.
type SBOMHandler struct {
	deps    formats.Deps
	svc     *service.SBOMService
	signer  *service.LocalSigningService
	baseURL string
}

// NewSBOMHandler builds the handler that serves the SBOM and signature
// actions. The signing service is optional and may be attached later.
func NewSBOMHandler(deps formats.Deps, svc *service.SBOMService, baseURL string) *SBOMHandler {
	return &SBOMHandler{deps: deps, svc: svc, baseURL: strings.TrimSpace(baseURL)}
}

// WithSigner attaches the local signing service so the handler can sign.
func (h *SBOMHandler) WithSigner(signer *service.LocalSigningService) *SBOMHandler {
	h.signer = signer
	return h
}

type generateSBOMRequest struct {
	ImageName string `json:"imageName" binding:"required"`
	Reference string `json:"reference" binding:"required"`
	Format    string `json:"format,omitempty"`
}

type generateSBOMResponse struct {
	ArtifactDigest string `json:"artifactDigest"`
	ArtifactPath   string `json:"artifactPath"`
	SubjectDigest  string `json:"subjectDigest"`
	Format         string `json:"format"`
}

// Generate handles POST /api/v1/browse/repositories/:name/oci-sbom.
func (h *SBOMHandler) Generate(c *gin.Context) {
	var request generateSBOMRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "imageName, reference, and valid JSON are required"})
		return
	}
	if !validSBOMReference(request.ImageName, request.Reference) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid OCI image name or reference"})
		return
	}
	ctx := c.Request.Context()
	repoName := c.Param("name")
	repo, err := h.deps.Repos.Get(ctx, repoName)
	if err != nil || repo == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "repository not found"})
		return
	}
	if !repo.Format.IsOCIRegistry() || repo.Type != domain.TypeHosted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "SBOM generation requires a hosted OCI repository"})
		return
	}
	if !repo.Online {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository is offline"})
		return
	}
	status := h.svc.Status(ctx)
	if !status.Ready() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": status.Message, "syft": status})
		return
	}

	subjectDigest, err := h.subjectDigest(ctx, repoName, request.ImageName, request.Reference)
	if err != nil {
		statusCode := http.StatusBadRequest
		if errors.Is(err, errSubjectNotFound) {
			statusCode = http.StatusNotFound
		} else if errors.Is(err, errSubjectRead) {
			statusCode = http.StatusInternalServerError
		}
		c.JSON(statusCode, gin.H{"error": err.Error()})
		return
	}
	imageRef := service.DockerScanImageDigestRef(h.baseURL, repoName, request.ImageName, subjectDigest)
	if imageRef == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not construct an internal OCI image reference"})
		return
	}
	// The effective format is resolved once, here: the run, the media type of
	// the published artifact and the answer must all name the same document,
	// and the service must never resolve a default of its own.
	format := request.Format
	if format == "" {
		format = h.svc.DefaultFormat()
	}
	payload, err := h.svc.Generate(ctx, imageRef, format)
	if err != nil {
		c.JSON(sbomFailureStatus(err), gin.H{"error": err.Error()})
		return
	}
	mediaType := sbomMediaType(format)
	published, err := oci.PublishArtifact(ctx, h.deps, repoName, request.ImageName, subjectDigest, mediaType, mediaType, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("publish SBOM artifact: %v", err)})
		return
	}
	c.JSON(http.StatusCreated, generateSBOMResponse{
		ArtifactDigest: published.Digest,
		ArtifactPath:   published.ManifestPath,
		SubjectDigest:  published.SubjectDigest,
		Format:         format,
	})
}

// Sign handles POST /api/v1/browse/repositories/:name/oci-signature.
func (h *SBOMHandler) Sign(c *gin.Context) {
	var request generateSBOMRequest
	if err := c.ShouldBindJSON(&request); err != nil || !validSBOMReference(request.ImageName, request.Reference) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "imageName and reference are required"})
		return
	}
	ctx := c.Request.Context()
	repoName := c.Param("name")
	repo, err := h.deps.Repos.Get(ctx, repoName)
	if err != nil || repo == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "repository not found"})
		return
	}
	if !repo.Format.IsOCIRegistry() || repo.Type != domain.TypeHosted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "image signing requires a hosted OCI repository"})
		return
	}
	if !repo.Online {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository is offline"})
		return
	}
	// The key is checked after the repository, so that both sibling
	// endpoints answer the same way about a repository that is not there.
	if h.signer == nil || !h.signer.Ready() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "local image signing key is not configured or unavailable", "signingReady": false})
		return
	}
	subjectDigest, err := h.subjectDigest(ctx, repoName, request.ImageName, request.Reference)
	if err != nil {
		statusCode := http.StatusBadRequest
		if errors.Is(err, errSubjectNotFound) {
			statusCode = http.StatusNotFound
		}
		if errors.Is(err, errSubjectRead) {
			statusCode = http.StatusInternalServerError
		}
		c.JSON(statusCode, gin.H{"error": err.Error()})
		return
	}
	imageRef := service.DockerScanImageDigestRef(h.baseURL, repoName, request.ImageName, subjectDigest)
	if imageRef == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not construct an internal OCI image reference"})
		return
	}
	signed, err := h.signer.Sign(ctx, imageRef, subjectDigest)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error(), "signingReady": false})
		return
	}
	published, err := oci.PublishArtifactWithLayerAnnotations(ctx, h.deps, repoName, request.ImageName, subjectDigest,
		signed.ArtifactType, signed.LayerMediaType, signed.Payload,
		map[string]string{service.CosignSignatureAnnotation: signed.Signature})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("publish signature artifact: %v", err)})
		return
	}
	c.JSON(http.StatusCreated, generateSBOMResponse{ArtifactDigest: published.Digest, ArtifactPath: published.ManifestPath, SubjectDigest: subjectDigest})
}

// Status reports only capability booleans and tool availability; it never
// returns the configured key path, key bytes, or passphrase.
func (h *SBOMHandler) Status(c *gin.Context) {
	syft := h.svc.Status(c.Request.Context())
	signingReady := h.signer != nil && h.signer.Ready()
	c.JSON(http.StatusOK, gin.H{"syft": syft, "signingReady": signingReady})
}

var (
	errSubjectNotFound = errors.New("subject manifest not found")
	errSubjectRead     = errors.New("subject manifest could not be read")
)

func (h *SBOMHandler) subjectDigest(ctx context.Context, repoName, imageName, reference string) (string, error) {
	asset, err := h.deps.Assets.GetByPath(ctx, repoName, "/manifests/"+imageName+"/"+reference)
	if err != nil || asset == nil || asset.SHA256 == "" {
		return "", fmt.Errorf("%w: %s:%s", errSubjectNotFound, imageName, reference)
	}
	digest := "sha256:" + asset.SHA256
	// Read the immutable digest alias, never the mutable tag path. This pins
	// both the Syft pull and the published OCI subject to the same manifest.
	pinned, err := h.deps.Assets.GetByPath(ctx, repoName, "/manifests/"+imageName+"/"+digest)
	if err != nil || pinned == nil || pinned.SHA256 != asset.SHA256 {
		return "", fmt.Errorf("%w: digest alias %s is unavailable", errSubjectNotFound, digest)
	}
	store, err := base.AssetPhysicalStore(ctx, h.deps, pinned)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSubjectRead, err)
	}
	reader, _, err := store.Get(ctx, pinned.BlobKey)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSubjectRead, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(reader, (4<<20)+1))
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || len(body) > 4<<20 {
		return "", fmt.Errorf("%w: invalid or oversized manifest", errSubjectRead)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != pinned.SHA256 {
		return "", fmt.Errorf("%w: stored bytes do not match digest %s", errSubjectRead, digest)
	}
	if !isContainerImageManifest(body) {
		return "", errors.New("selected OCI artifact is not a container image manifest")
	}
	return digest, nil
}

func isContainerImageManifest(body []byte) bool {
	var doc struct {
		MediaType string `json:"mediaType"`
		Config    struct {
			MediaType string `json:"mediaType"`
		} `json:"config"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	switch doc.MediaType {
	case "application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json":
		return true
	case "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json":
		return doc.Config.MediaType == "application/vnd.oci.image.config.v1+json" ||
			doc.Config.MediaType == "application/vnd.docker.container.image.v1+json"
	default:
		return false
	}
}

func validSBOMReference(imageName, reference string) bool {
	if imageName == "" || strings.HasPrefix(imageName, "/") || strings.HasSuffix(imageName, "/") || strings.Contains(imageName, "//") || strings.ContainsAny(imageName, "?#\\") {
		return false
	}
	for _, segment := range strings.Split(imageName, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	if reference == "" || strings.ContainsAny(reference, "/?#\\") || strings.Contains(reference, "..") {
		return false
	}
	return true
}

func sbomMediaType(format string) string {
	switch format {
	case service.SBOMFormatSPDXJSON:
		return "application/spdx+json"
	case service.SBOMFormatCycloneDXJSON:
		return "application/vnd.cyclonedx+json"
	default:
		return ""
	}
}

// sbomFailureStatus maps a generation failure to the status the caller
// deserves. The service returns typed errors, so the status never depends on
// the text of a message the caller partly controls: a format called
// "not found" is a client mistake, not an unavailable service.
func sbomFailureStatus(err error) int {
	switch {
	case errors.Is(err, service.ErrSBOMUnsupportedFormat), errors.Is(err, service.ErrSBOMInvalidImageReference):
		return http.StatusBadRequest
	case errors.Is(err, service.ErrSBOMDisabled), errors.Is(err, service.ErrSBOMToolMissing):
		return http.StatusServiceUnavailable
	case errors.Is(err, service.ErrSBOMTimeout):
		return http.StatusGatewayTimeout
	default:
		// A failed run, an exceeded output limit and anything the service
		// does not classify are the server's failure, not the caller's.
		return http.StatusInternalServerError
	}
}

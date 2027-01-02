package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
)

const (
	mediaTypeOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeOCIEmpty    = "application/vnd.oci.empty.v1+json"
)

// PublishedArtifact identifies a stored OCI artifact manifest and its subject.
type PublishedArtifact struct {
	Digest        string `json:"digest"`
	SubjectDigest string `json:"subjectDigest"`
	ManifestPath  string `json:"manifestPath"`
	LayerDigest   string `json:"layerDigest"`
}

type artifactDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type artifactManifest struct {
	SchemaVersion int                  `json:"schemaVersion"`
	MediaType     string               `json:"mediaType"`
	ArtifactType  string               `json:"artifactType"`
	Config        artifactDescriptor   `json:"config"`
	Layers        []artifactDescriptor `json:"layers"`
	Subject       artifactDescriptor   `json:"subject"`
}

// BuildArtifactManifest creates a plain OCI 1.1 artifact manifest with one
// payload layer and an immutable subject descriptor.
func BuildArtifactManifest(artifactType, subjectMediaType, subjectDigest string, subjectSize int64, layerMediaType, layerDigest string, layerSize int64) ([]byte, error) {
	return BuildArtifactManifestWithLayerAnnotations(artifactType, subjectMediaType, subjectDigest, subjectSize, layerMediaType, layerDigest, layerSize, nil)
}

// BuildArtifactManifestWithLayerAnnotations builds the manifest of an OCI 1.1
// artifact whose single layer carries the annotations a signature needs.
func BuildArtifactManifestWithLayerAnnotations(artifactType, subjectMediaType, subjectDigest string, subjectSize int64, layerMediaType, layerDigest string, layerSize int64, layerAnnotations map[string]string) ([]byte, error) {
	if strings.TrimSpace(artifactType) == "" || strings.TrimSpace(layerMediaType) == "" {
		return nil, errors.New("artifact type and layer media type are required")
	}
	if !validDigest(subjectDigest) || !validDigest(layerDigest) {
		return nil, errors.New("subject and layer must have valid digests")
	}
	if subjectSize < 0 || layerSize < 0 {
		return nil, errors.New("subject and layer sizes cannot be negative")
	}
	if subjectMediaType == "" {
		subjectMediaType = mediaTypeOCIManifest
	}
	empty := []byte(`{}`)
	config := artifactDescriptor{MediaType: mediaTypeOCIEmpty, Digest: sha256Digest(empty), Size: int64(len(empty))}
	manifest := artifactManifest{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		ArtifactType:  artifactType,
		Config:        config,
		Layers:        []artifactDescriptor{{MediaType: layerMediaType, Digest: layerDigest, Size: layerSize, Annotations: layerAnnotations}},
		Subject:       artifactDescriptor{MediaType: subjectMediaType, Digest: subjectDigest, Size: subjectSize},
	}
	return json.Marshal(manifest)
}

// PublishArtifact stores payload, OCI empty config, and a digest-addressed
// manifest under a hosted OCI image. The manifest is written last, so a failed
// earlier write cannot create a discoverable but incomplete referrer.
func PublishArtifact(ctx context.Context, deps formats.Deps, repoName, imageName, subjectDigest, artifactType, layerMediaType string, payload []byte) (*PublishedArtifact, error) {
	return PublishArtifactWithLayerAnnotations(ctx, deps, repoName, imageName, subjectDigest, artifactType, layerMediaType, payload, nil)
}

// PublishArtifactWithLayerAnnotations stores an artifact whose payload layer
// carries the given annotations, bound to the immutable subject digest.
func PublishArtifactWithLayerAnnotations(ctx context.Context, deps formats.Deps, repoName, imageName, subjectDigest, artifactType, layerMediaType string, payload []byte, layerAnnotations map[string]string) (*PublishedArtifact, error) {
	if strings.TrimSpace(repoName) == "" || !validOCIImageName(imageName) {
		return nil, errors.New("repository and valid OCI image name are required")
	}
	if !validDigest(subjectDigest) {
		return nil, fmt.Errorf("invalid subject digest %q", subjectDigest)
	}
	if len(payload) == 0 {
		return nil, errors.New("artifact payload cannot be empty")
	}
	repo, err := deps.Repos.Get(ctx, repoName)
	if err != nil || repo == nil {
		return nil, fmt.Errorf("repository %q not found", repoName)
	}
	if !repo.Format.IsOCIRegistry() || repo.Type != domain.TypeHosted {
		return nil, errors.New("OCI artifacts can only be published to a hosted OCI repository")
	}
	if !repo.Online {
		return nil, fmt.Errorf("repository %q is offline", repoName)
	}
	subjectAsset, err := deps.Assets.GetByPath(ctx, repoName, manifestPath(imageName, subjectDigest))
	if err != nil || subjectAsset == nil || subjectAsset.SHA256 == "" {
		return nil, fmt.Errorf("subject manifest %s not found", subjectDigest)
	}
	if "sha256:"+subjectAsset.SHA256 != subjectDigest {
		return nil, fmt.Errorf("subject manifest digest mismatch: requested %s, stored sha256:%s", subjectDigest, subjectAsset.SHA256)
	}

	payloadDigest := sha256Digest(payload)
	manifestBody, err := BuildArtifactManifestWithLayerAnnotations(artifactType, subjectAsset.ContentType, subjectDigest, subjectAsset.SizeBytes,
		layerMediaType, payloadDigest, int64(len(payload)), layerAnnotations)
	if err != nil {
		return nil, err
	}
	if len(manifestBody) > maxManifestBytes {
		return nil, fmt.Errorf("artifact manifest exceeds %d bytes", maxManifestBytes)
	}
	manifestDigest := sha256Digest(manifestBody)

	emptyConfig := []byte(`{}`)
	configDigest := sha256Digest(emptyConfig)
	pub := &publication{repoName: repoName, deps: deps}
	if _, err := pub.store(ctx, blobPath(imageName, payloadDigest), layerMediaType,
		base.Coords{Name: imageName, Version: payloadDigest}, payload); err != nil {
		return nil, fmt.Errorf("store artifact payload: %w", err)
	}
	if _, err := pub.store(ctx, blobPath(imageName, configDigest), mediaTypeOCIEmpty,
		base.Coords{Name: imageName, Version: configDigest}, emptyConfig); err != nil {
		pub.cleanup(ctx)
		return nil, fmt.Errorf("store OCI artifact config: %w", err)
	}
	manifestAssetPath := manifestPath(imageName, manifestDigest)
	result, err := pub.store(ctx, manifestAssetPath, mediaTypeOCIManifest,
		base.Coords{Name: imageName, Version: manifestDigest}, manifestBody)
	if err != nil {
		pub.cleanup(ctx)
		return nil, fmt.Errorf("store artifact manifest: %w", err)
	}
	if result == nil || result.Asset == nil {
		pub.cleanup(ctx)
		return nil, errors.New("store artifact manifest returned no asset")
	}
	meta, ok := parseManifestMeta(manifestBody)
	if !ok {
		pub.cleanup(ctx)
		return nil, errors.New("constructed OCI artifact manifest could not be parsed")
	}
	if err := deps.Components.UpdateExtra(ctx, result.Asset.ComponentID, extraFrom(meta)); err != nil {
		pub.cleanup(ctx)
		return nil, fmt.Errorf("record artifact referrer metadata: %w", err)
	}
	return &PublishedArtifact{Digest: manifestDigest, SubjectDigest: subjectDigest, ManifestPath: manifestAssetPath, LayerDigest: payloadDigest}, nil
}

// publication tracks the assets one publication wrote. A later step failing
// removes exactly those: the empty config is shared by every artifact of an
// image and an identical payload can repeat, so removing those would break
// an earlier publication that still points at them.
type publication struct {
	repoName string
	deps     formats.Deps
	created  []string
}

// store writes one part of the artifact and remembers it as this
// publication's own when the path was empty before.
func (p *publication) store(ctx context.Context, filePath, contentType string, coords base.Coords, payload []byte) (*base.StoreResult, error) {
	existed := p.exists(ctx, filePath)
	result, err := storeArtifactPart(ctx, p.deps, p.repoName, filePath, contentType, coords, payload)
	if err != nil {
		return nil, err
	}
	if !existed {
		p.created = append(p.created, filePath)
	}
	return result, nil
}

func (p *publication) exists(ctx context.Context, filePath string) bool {
	asset, err := p.deps.Assets.GetByPath(ctx, p.repoName, filePath)
	return err == nil && asset != nil
}

// cleanup removes what this publication wrote. A stored artifact that
// nothing can discover is dead weight, and a retried signature writes a
// different manifest every time, so the orphans accumulate.
func (p *publication) cleanup(ctx context.Context) {
	for _, filePath := range p.created {
		// Best effort: the failure that brought us here is the one the
		// caller has to hear about.
		_ = base.DeleteArtifact(ctx, p.deps, p.repoName, filePath)
	}
	p.created = nil
	_ = p.deps.Components.DeleteOrphans(ctx, p.repoName)
}

func storeArtifactPart(ctx context.Context, deps formats.Deps, repoName, filePath, contentType string, coords base.Coords, payload []byte) (*base.StoreResult, error) {
	return base.StoreArtifact(base.WithoutWritePolicy(ctx), deps, repoName, filePath, contentType, coords,
		bytes.NewReader(payload), int64(len(payload)))
}

func sha256Digest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validOCIImageName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\?#") {
			return false
		}
	}
	return true
}

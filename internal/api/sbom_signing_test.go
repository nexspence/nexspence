package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/api/handlers"
	"github.com/nexspence-oss/nexspence/internal/config"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/service"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// sbom.enabled is the master switch of the section: with it off, signing is
// unavailable even though its own switch is on. An operator who switches the
// section off must not leave a signing key armed behind it.
func TestNewSigningService_SectionSwitchIsTheMasterSwitch(t *testing.T) {
	keyPath := writeSigningKey(t)

	off := newSigningService(config.SBOMConfig{Enabled: false,
		Signing: config.SigningConfig{Enabled: true, PrivateKeyPath: keyPath}})
	assert.False(t, off.Ready(), "the section switch must arm nothing")
	_, err := off.Sign(t.Context(), "registry.example/team/app", "sha256:"+strings.Repeat("a", 64))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signing is disabled")

	on := newSigningService(config.SBOMConfig{Enabled: true,
		Signing: config.SigningConfig{Enabled: true, PrivateKeyPath: keyPath}})
	assert.True(t, on.Ready(), "both switches on must arm the signer")

	onlySub := newSigningService(config.SBOMConfig{Enabled: true,
		Signing: config.SigningConfig{Enabled: false, PrivateKeyPath: keyPath}})
	assert.False(t, onlySub.Ready(), "the sub-switch alone arms nothing")
}

// writeSigningKey writes an owner-only Cosign-compatible key and returns its path.
func writeSigningKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "signing.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return path
}

// sbom.enabled is the master switch of the section on the SBOM side too: with
// it off, generation is unavailable and nothing is published. The signing
// half of the same switch is pinned above; this is the other half, and the
// router is what carries the operator's setting into the service.
func TestNewSBOMService_SectionSwitchIsTheMasterSwitch(t *testing.T) {
	bin := fakeSyftBin(t)
	off := newSBOMService(&config.Config{SBOM: config.SBOMConfig{
		Enabled: false, Syft: config.SyftConfig{Bin: bin}}})
	assert.Equal(t, service.ScannerDisabled, off.Status(t.Context()).State,
		"the section switch must arm nothing")

	// The endpoint the switch guards must refuse the work and publish
	// nothing: a caller that gets a document out of a switched-off section
	// would be reading a capability the operator took away.
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI,
		Type: domain.TypeHosted, Online: true}
	deps := sbomTestDeps(repo)
	subjectDigest := storeSubjectManifest(t, deps, repo.Name, "team/app", "1.0.0")
	before := sbomAssetPaths(t, deps, repo.Name)

	w := postSBOM(sbomRouter(deps, off), repo.Name, `{"imageName":"team/app","reference":"1.0.0"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "disabled by configuration")

	referrers, err := deps.Components.ListOCIReferrers(t.Context(), []string{repo.Name}, "team/app", subjectDigest)
	require.NoError(t, err)
	assert.Empty(t, referrers, "a refused generation must publish nothing")
	assert.Equal(t, before, sbomAssetPaths(t, deps, repo.Name),
		"a refused generation must leave no artifact behind")

	on := newSBOMService(&config.Config{SBOM: config.SBOMConfig{
		Enabled: true, Syft: config.SyftConfig{Bin: bin}}})
	assert.Equal(t, service.ScannerReady, on.Status(t.Context()).State,
		"the section switch on must arm the generator")
}

// The operator's sbom.default_format must reach the service: the setting
// exists to choose the document, so a service that ignores it publishes the
// other one without saying so.
func TestNewSBOMService_ConfiguredDefaultFormatReachesThePublishedArtifact(t *testing.T) {
	svc := newSBOMService(&config.Config{SBOM: config.SBOMConfig{
		Enabled: true, DefaultFormat: "cyclonedx-json", Syft: config.SyftConfig{Bin: fakeSyftBin(t)}}})
	assert.Equal(t, service.SBOMFormatCycloneDXJSON, svc.DefaultFormat(),
		"the configured default format must reach the service")

	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI,
		Type: domain.TypeHosted, Online: true}
	deps := sbomTestDeps(repo)
	subjectDigest := storeSubjectManifest(t, deps, repo.Name, "team/app", "1.0.0")

	w := postSBOM(sbomRouter(deps, svc), repo.Name, `{"imageName":"team/app","reference":"1.0.0"}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var response map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, "cyclonedx-json", response["format"],
		"the request without a format must get the configured one")

	// The published artifact must carry the format the operator configured:
	// that is what a client reads out of the referrers index.
	referrers, err := deps.Components.ListOCIReferrers(t.Context(), []string{repo.Name}, "team/app", subjectDigest)
	require.NoError(t, err)
	require.Len(t, referrers, 1, "the published artifact must be listed for its subject")
	assert.Equal(t, "application/vnd.cyclonedx+json", referrers[0].Extra["oci_artifact_type"],
		"the published artifact must carry the configured format")
}

// fakeSyftBin writes an executable that answers the readiness probe and then
// prints an SBOM document, so a generation run succeeds without a Syft.
func fakeSyftBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "syft")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo 1.0.0; exit 0; fi\nprintf '{\"spdxVersion\":\"SPDX-2.3\"}'\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	return bin
}

// sbomTestDeps builds the dependencies the generation handler needs: a hosted
// OCI repository, the component and asset stores, and a blob store.
func sbomTestDeps(repo *domain.Repository) formats.Deps {
	comps, assets := testutil.NewComponentRepo(), testutil.NewAssetRepo()
	comps.HasAssets = assets.HasComponent
	return formats.Deps{
		Repos:      testutil.NewRepoRepo(repo),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: comps,
		Assets:     assets,
		BlobStore:  testutil.NewBlobStore(),
		BaseURL:    "https://registry.example/nex",
	}
}

// storeSubjectManifest stores an image manifest under its tag and under its
// digest alias — the two paths the generation handler reads to pin the
// subject — and returns the digest.
func storeSubjectManifest(t *testing.T, deps formats.Deps, repoName, imageName, reference string) string {
	t.Helper()
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":2},"layers":[]}`)
	result, err := base.StoreArtifact(t.Context(), deps, repoName, "/manifests/"+imageName+"/"+reference,
		"application/vnd.oci.image.manifest.v1+json",
		base.Coords{Name: imageName, Version: reference}, bytes.NewReader(manifest), int64(len(manifest)))
	require.NoError(t, err)
	require.NotNil(t, result)
	digest := "sha256:" + result.SHA256
	_, err = base.StoreArtifact(t.Context(), deps, repoName, "/manifests/"+imageName+"/"+digest,
		"application/vnd.oci.image.manifest.v1+json",
		base.Coords{Name: imageName, Version: digest}, bytes.NewReader(manifest), int64(len(manifest)))
	require.NoError(t, err)
	return digest
}

// sbomRouter mounts the generation endpoint the router wires.
func sbomRouter(deps formats.Deps, svc *service.SBOMService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/browse/repositories/:name/oci-sbom", handlers.NewSBOMHandler(deps, svc, deps.BaseURL).Generate)
	return r
}

// postSBOM issues a generation request against the mounted endpoint.
func postSBOM(r *gin.Engine, repoName, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost,
		"/api/v1/browse/repositories/"+repoName+"/oci-sbom", strings.NewReader(body)))
	return w
}

// sbomAssetPaths lists the stored asset paths of a repository, sorted.
func sbomAssetPaths(t *testing.T, deps formats.Deps, repoName string) []string {
	t.Helper()
	page, err := deps.Assets.List(t.Context(), repoName, 1000, 0)
	require.NoError(t, err)
	paths := make([]string, 0, len(page.Items))
	for _, asset := range page.Items {
		paths = append(paths, asset.Path)
	}
	sort.Strings(paths)
	return paths
}

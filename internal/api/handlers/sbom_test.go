package handlers_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/api/handlers"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/oci"
	"github.com/nexspence-oss/nexspence/internal/requestctx"
	"github.com/nexspence-oss/nexspence/internal/service"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

func mountSBOM(t *testing.T, repo *domain.Repository, syftEnabled bool, bin, baseURL string, signer ...*service.LocalSigningService) (*gin.Engine, formats.Deps, string) {
	t.Helper()
	comps, assets, store := testutil.NewComponentRepo(), testutil.NewAssetRepo(), testutil.NewBlobStore()
	comps.HasAssets = assets.HasComponent
	d := formats.Deps{Repos: testutil.NewRepoRepo(repo), Components: comps, Assets: assets,
		Blobs: testutil.NewBlobStoreRepo(), BlobStore: store, BaseURL: baseURL}
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":2},"layers":[]}`)
	result, err := base.StoreArtifact(context.Background(), d, repo.Name, "/manifests/team/app/1.0.0", "application/vnd.oci.image.manifest.v1+json",
		base.Coords{Name: "team/app", Version: "1.0.0"}, bytes.NewReader(manifest), int64(len(manifest)))
	require.NoError(t, err)
	require.NotNil(t, result)
	digest := "sha256:" + result.SHA256
	_, err = base.StoreArtifact(context.Background(), d, repo.Name, "/manifests/team/app/"+digest, "application/vnd.oci.image.manifest.v1+json",
		base.Coords{Name: "team/app", Version: digest}, bytes.NewReader(manifest), int64(len(manifest)))
	require.NoError(t, err)
	format := service.SBOMFormatSPDXJSON
	svc := service.NewSBOMService(service.SyftOptions{Enabled: syftEnabled, Bin: bin, Timeout: time.Minute, MaxOutputBytes: 1 << 20, DefaultFormat: format})
	h := handlers.NewSBOMHandler(d, svc, baseURL)
	if len(signer) > 0 {
		h.WithSigner(signer[0])
	}
	r := gin.New()
	r.POST("/api/v1/browse/repositories/:name/oci-sbom", h.Generate)
	r.POST("/api/v1/browse/repositories/:name/oci-signature", h.Sign)
	r.GET("/api/v1/security/sbom", h.Status)
	return r, d, digest
}

func TestSBOMHandler_GenerateUsesPinnedDigestAndPublishes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI, Type: domain.TypeHosted, Online: true}
	capture := filepath.Join(t.TempDir(), "args")
	bin := filepath.Join(t.TempDir(), "syft")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SBOM_TEST_ARGS\"\nprintf '{\\\"spdxVersion\\\":\\\"SPDX-2.3\\\"}'\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	t.Setenv("SBOM_TEST_ARGS", capture)
	r, deps, subjectDigest := mountSBOM(t, repo, true, bin, "https://registry.example/nex")
	body := `{"imageName":"team/app","reference":"1.0.0","format":"spdx-json"}`
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/browse/repositories/oci-hosted/oci-sbom", strings.NewReader(body)))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var response map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, subjectDigest, response["subjectDigest"])
	assert.Equal(t, "spdx-json", response["format"])
	args, err := os.ReadFile(capture)
	require.NoError(t, err)
	assert.Contains(t, string(args), "registry.example/nex/repository/oci-hosted/team/app@"+subjectDigest)

	ociHandler := newOCIReadRouter(deps)
	ref := httptest.NewRecorder()
	ociHandler.ServeHTTP(ref, httptest.NewRequest(http.MethodGet, "/repository/oci-hosted/v2/team/app/referrers/"+subjectDigest, nil))
	require.Equal(t, http.StatusOK, ref.Code)
	assert.Contains(t, ref.Body.String(), "application/spdx+json")
}

func TestSBOMHandler_RejectsMissingToolAndNonHostedRepo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI, Type: domain.TypeHosted, Online: true}
	r, _, _ := mountSBOM(t, repo, false, "/no/syft", "http://localhost:8081")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/browse/repositories/oci-hosted/oci-sbom",
		strings.NewReader(`{"imageName":"team/app","reference":"1.0.0"}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	proxy := &domain.Repository{ID: "p1", Name: "oci-proxy", Format: domain.FormatOCI, Type: domain.TypeProxy, Online: true}
	r, _, _ = mountSBOM(t, proxy, true, "/bin/echo", "http://localhost:8081")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/browse/repositories/oci-proxy/oci-sbom",
		strings.NewReader(`{"imageName":"team/app","reference":"1.0.0"}`)))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func newOCIReadRouter(deps formats.Deps) *gin.Engine {
	h := oci.New(deps)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(requestctx.WithUser(c.Request.Context(), "u1", "test"))
		c.Next()
	})
	r.Any("/repository/:repoName/*path", func(c *gin.Context) { h.ServeHTTP(c) })
	return r
}

func TestSBOMHandler_SignPinsDigestAndPublishesCosignReferrer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI, Type: domain.TypeHosted, Online: true}
	privateKey, keyPath := generateHandlerSigningKey(t)
	signing := service.NewLocalSigningService(service.SigningOptions{Enabled: true, PrivateKeyPath: keyPath})
	r, deps, subjectDigest := mountSBOM(t, repo, false, "/no/syft", "https://registry.example/nex", signing)
	body := `{"imageName":"team/app","reference":"1.0.0","privateKey":"must-be-ignored"}`
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/browse/repositories/oci-hosted/oci-signature", strings.NewReader(body)))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var response map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, subjectDigest, response["subjectDigest"])
	assert.NotContains(t, w.Body.String(), "must-be-ignored")

	ociHandler := newOCIReadRouter(deps)
	ref := httptest.NewRecorder()
	ociHandler.ServeHTTP(ref, httptest.NewRequest(http.MethodGet, "/repository/oci-hosted/v2/team/app/referrers/"+subjectDigest, nil))
	require.Equal(t, http.StatusOK, ref.Code)
	assert.Contains(t, ref.Body.String(), "application/vnd.dev.cosign.artifact.sig.v1+json")

	manifestResp := requestArtifact(t, ociHandler, http.MethodGet, "/repository/"+repo.Name+"/v2/team/app/manifests/"+response["artifactDigest"])
	require.Equal(t, http.StatusOK, manifestResp.Code)
	var manifest struct {
		ArtifactType string `json:"artifactType"`
		Subject      struct {
			Digest string `json:"digest"`
		} `json:"subject"`
		Layers []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"layers"`
	}
	require.NoError(t, json.Unmarshal(manifestResp.Body.Bytes(), &manifest))
	assert.Equal(t, service.CosignSignatureArtifactType, manifest.ArtifactType)
	assert.Equal(t, subjectDigest, manifest.Subject.Digest)
	require.Len(t, manifest.Layers, 1)
	sig := manifest.Layers[0].Annotations[service.CosignSignatureAnnotation]
	require.NotEmpty(t, sig)
	payloadResp := requestArtifact(t, ociHandler, http.MethodGet, "/repository/"+repo.Name+"/v2/team/app/blobs/"+manifest.Layers[0].Digest)
	require.Equal(t, http.StatusOK, payloadResp.Code)
	var payload struct {
		Critical struct {
			Image map[string]string `json:"image"`
		} `json:"critical"`
	}
	require.NoError(t, json.Unmarshal(payloadResp.Body.Bytes(), &payload))
	assert.Equal(t, subjectDigest, payload.Critical.Image["Docker-manifest-digest"])
	sigBytes, err := base64.StdEncoding.DecodeString(sig)
	require.NoError(t, err)
	hash := sha256.Sum256(payloadResp.Body.Bytes())
	assert.True(t, ecdsa.VerifyASN1(&privateKey.PublicKey, hash[:], sigBytes))
}

func TestSBOMHandler_SignReturnsUnavailableWhenLocalKeyIsNotReady(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI, Type: domain.TypeHosted, Online: true}
	signing := service.NewLocalSigningService(service.SigningOptions{Enabled: true, PrivateKeyPath: "/no/key.pem"})
	r, _, _ := mountSBOM(t, repo, false, "/no/syft", "http://localhost:8081", signing)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/browse/repositories/oci-hosted/oci-signature",
		strings.NewReader(`{"imageName":"team/app","reference":"1.0.0"}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.NotContains(t, w.Body.String(), "key.pem")
}

func generateHandlerSigningKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "local-signing.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return key, path
}

func requestArtifact(t *testing.T, r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestSBOMHandler_StatusDoesNotExposeKeyOrPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &domain.Repository{ID: "r1", Name: "oci-hosted", Format: domain.FormatOCI, Type: domain.TypeHosted, Online: true}
	_, keyPath := generateHandlerSigningKey(t)
	signing := service.NewLocalSigningService(service.SigningOptions{Enabled: true, PrivateKeyPath: keyPath, Password: "private-passphrase"})
	r, _, _ := mountSBOM(t, repo, false, "/no/syft", "http://localhost:8081", signing)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/security/sbom", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"signingReady":true`)
	assert.NotContains(t, w.Body.String(), keyPath)
	assert.NotContains(t, w.Body.String(), "private-passphrase")
}

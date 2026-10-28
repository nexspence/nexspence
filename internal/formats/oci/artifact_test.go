package oci

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildArtifactManifest_DeclaresOCI11ArtifactAndSubject(t *testing.T) {
	subject := "sha256:" + strings.Repeat("a", 64)
	layer := "sha256:" + strings.Repeat("b", 64)
	body, err := BuildArtifactManifest("application/spdx+json", "application/vnd.oci.image.manifest.v1+json", subject, 123,
		"application/spdx+json", layer, 456)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, 2, int(got["schemaVersion"].(float64)))
	assert.Equal(t, mediaTypeOCIManifest, got["mediaType"])
	assert.Equal(t, "application/spdx+json", got["artifactType"])
	assert.Equal(t, subject, got["subject"].(map[string]any)["digest"])
	assert.Equal(t, float64(123), got["subject"].(map[string]any)["size"])
	assert.Equal(t, layer, got["layers"].([]any)[0].(map[string]any)["digest"])
	assert.Equal(t, sha256Digest([]byte(`{}`)), got["config"].(map[string]any)["digest"])
}

func TestBuildArtifactManifest_RejectsInvalidDescriptors(t *testing.T) {
	_, err := BuildArtifactManifest("", mediaTypeOCIManifest, "sha256:abcd", 1, "application/spdx+json", "sha256:abcd", 1)
	require.Error(t, err)
}

func TestBuildArtifactManifest_CosignSignatureAnnotationIsOnLayer(t *testing.T) {
	subject := "sha256:" + strings.Repeat("a", 64)
	layer := "sha256:" + strings.Repeat("b", 64)
	body, err := BuildArtifactManifestWithLayerAnnotations("application/vnd.dev.cosign.artifact.sig.v1+json",
		mediaTypeOCIManifest, subject, 100, "application/vnd.dev.cosign.simplesigning.v1+json", layer, 210,
		map[string]string{"dev.cosignproject.cosign/signature": "base64-signature"})
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	annotations := got["layers"].([]any)[0].(map[string]any)["annotations"].(map[string]any)
	assert.Equal(t, "base64-signature", annotations["dev.cosignproject.cosign/signature"])
	assert.Equal(t, subject, got["subject"].(map[string]any)["digest"])
}

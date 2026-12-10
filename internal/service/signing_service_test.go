package service

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalSigningService_CreatesCosignSimpleSigningPayload(t *testing.T) {
	key, keyPath := generateSigningTestKey(t)
	digest := "sha256:" + strings.Repeat("a", 64)
	svc := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: keyPath})
	got, err := svc.Sign(t.Context(), "registry.example/team/app", digest)
	require.NoError(t, err)

	var payload struct {
		Critical struct {
			Identity map[string]string `json:"identity"`
			Image    map[string]string `json:"image"`
			Type     string            `json:"type"`
		} `json:"critical"`
		Optional map[string]any `json:"optional"`
	}
	require.NoError(t, json.Unmarshal(got.Payload, &payload))
	assert.Equal(t, digest, payload.Critical.Image["Docker-manifest-digest"])
	assert.Equal(t, "registry.example/team/app", payload.Critical.Identity["docker-reference"])
	assert.Equal(t, "cosign container image signature", payload.Critical.Type)
	assert.Equal(t, "application/vnd.dev.cosign.simplesigning.v1+json", got.LayerMediaType)
	assert.Equal(t, "application/vnd.dev.cosign.artifact.sig.v1+json", got.ArtifactType)

	signature, err := base64.StdEncoding.DecodeString(got.Signature)
	require.NoError(t, err)
	hash := sha256.Sum256(got.Payload)
	assert.True(t, ecdsa.VerifyASN1(&key.PublicKey, hash[:], signature), "signature must verify over the exact payload bytes")
}

func TestLocalSigningService_RejectsWrongDigestAndInvalidKey(t *testing.T) {
	_, keyPath := generateSigningTestKey(t)
	svc := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: keyPath})
	_, err := svc.Sign(t.Context(), "image", "sha256:abc")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "valid sha256 digest")

	bad := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem")})
	_, err = bad.Sign(t.Context(), "image", "sha256:"+strings.Repeat("a", 64))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "PRIVATE KEY")
}

func TestLocalSigningService_RejectsDisabled(t *testing.T) {
	svc := NewLocalSigningService(SigningOptions{Enabled: false})
	_, err := svc.Sign(t.Context(), "image", "sha256:"+strings.Repeat("a", 64))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signing is disabled")
}

// A private key that group or world can read is not a key this service will
// use: the operator's key must not be readable by anyone else on the host.
func TestLocalSigningService_RejectsKeyWithGroupOrWorldPermissions(t *testing.T) {
	_, keyPath := generateSigningTestKey(t)
	require.NoError(t, os.Chmod(keyPath, 0o644))
	svc := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: keyPath})
	assert.False(t, svc.Ready(), "a world-readable key must not be ready")
	_, err := svc.Sign(t.Context(), "registry.example/team/app", "sha256:"+strings.Repeat("a", 64))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not load configured local signing key")
}

// The rule above must not reject the key it is meant to accept.
func TestLocalSigningService_AcceptsOwnerOnlyKey(t *testing.T) {
	_, keyPath := generateSigningTestKey(t)
	require.NoError(t, os.Chmod(keyPath, 0o600))
	svc := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: keyPath})
	assert.True(t, svc.Ready(), "an owner-only key must be ready")
	_, err := svc.Sign(t.Context(), "registry.example/team/app", "sha256:"+strings.Repeat("a", 64))
	require.NoError(t, err)
}

func generateSigningTestKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "signing.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return key, path
}

func TestLocalSigningService_LoadsEncryptedCosignPEM(t *testing.T) {
	privatePEM, publicPEM, err := cryptoutils.GeneratePEMEncodedECDSAKeyPair(elliptic.P256(), cryptoutils.StaticPasswordFunc([]byte("cosign-pass")))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "cosign.key")
	require.NoError(t, os.WriteFile(path, privatePEM, 0o600))
	publicBlock, _ := pem.Decode(publicPEM)
	require.NotNil(t, publicBlock)
	publicAny, err := x509.ParsePKIXPublicKey(publicBlock.Bytes)
	require.NoError(t, err)
	publicKey := publicAny.(*ecdsa.PublicKey)

	svc := NewLocalSigningService(SigningOptions{Enabled: true, PrivateKeyPath: path, Password: "cosign-pass"})
	got, err := svc.Sign(t.Context(), "registry.example/app", "sha256:"+strings.Repeat("d", 64))
	require.NoError(t, err)
	signature, err := base64.StdEncoding.DecodeString(got.Signature)
	require.NoError(t, err)
	hash := sha256.Sum256(got.Payload)
	assert.True(t, ecdsa.VerifyASN1(publicKey, hash[:], signature))
}

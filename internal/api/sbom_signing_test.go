package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/config"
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

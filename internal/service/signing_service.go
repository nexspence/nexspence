package service

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
)

// The artifact types and annotation a cosign-compatible signature uses. The
// annotation carries the signature, the layer carries the signed payload.
const (
	CosignSignatureArtifactType  = "application/vnd.dev.cosign.artifact.sig.v1+json"
	CosignSimpleSigningMediaType = "application/vnd.dev.cosign.simplesigning.v1+json"
	CosignSignatureAnnotation    = "dev.cosignproject.cosign/signature"
)

// SigningOptions describes where the operator keeps the private key.
type SigningOptions struct {
	Enabled        bool
	PrivateKeyPath string
	Password       string
}

// SignatureResult is the published form of one signature: the payload that
// was signed, the signature over it, and the artifact types to publish them.
type SignatureResult struct {
	Payload        []byte
	Signature      string
	ArtifactType   string
	LayerMediaType string
}

// LocalSigningService signs image digests with a key the operator manages.
type LocalSigningService struct{ options SigningOptions }

// NewLocalSigningService builds the signing service from the operator's
// configuration.
func NewLocalSigningService(options SigningOptions) *LocalSigningService {
	return &LocalSigningService{options: options}
}

// Ready reports whether the configured local key can be read and parsed.
func (s *LocalSigningService) Ready() bool {
	if !s.options.Enabled || strings.TrimSpace(s.options.PrivateKeyPath) == "" {
		return false
	}
	_, err := loadLocalSigner(s.options.PrivateKeyPath, s.options.Password)
	return err == nil
}

// Sign creates a cosign Simple Signing payload and signs its exact bytes with
// the configured local PEM key. It performs no network or keyless operation.
func (s *LocalSigningService) Sign(ctx context.Context, imageRef, digest string) (*SignatureResult, error) {
	if !s.options.Enabled {
		return nil, errors.New("signing is disabled by configuration")
	}
	if strings.TrimSpace(imageRef) == "" {
		return nil, errors.New("image reference is required")
	}
	if !validSBOMDigest(digest) {
		return nil, errors.New("image digest must be a valid sha256 digest")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signer, err := loadLocalSigner(s.options.PrivateKeyPath, s.options.Password)
	if err != nil {
		return nil, errors.New("could not load configured local signing key")
	}
	payload, err := json.Marshal(struct {
		Critical struct {
			Identity map[string]string `json:"identity"`
			Image    map[string]string `json:"image"`
			Type     string            `json:"type"`
		} `json:"critical"`
		Optional map[string]any `json:"optional"`
	}{
		Critical: struct {
			Identity map[string]string `json:"identity"`
			Image    map[string]string `json:"image"`
			Type     string            `json:"type"`
		}{
			Identity: map[string]string{"docker-reference": imageRef},
			Image:    map[string]string{"Docker-manifest-digest": digest},
			Type:     "cosign container image signature",
		},
		Optional: map[string]any{},
	})
	if err != nil {
		return nil, fmt.Errorf("encode signature payload: %w", err)
	}
	var toSign []byte
	var opts crypto.SignerOpts
	switch signer.Public().(type) {
	case ed25519.PublicKey:
		toSign = payload
		opts = crypto.Hash(0)
	default:
		hash := sha256.Sum256(payload)
		toSign = hash[:]
		opts = crypto.SHA256
	}
	signature, err := signer.Sign(rand.Reader, toSign, opts)
	if err != nil {
		return nil, errors.New("could not create local image signature")
	}
	return &SignatureResult{Payload: payload, Signature: base64.StdEncoding.EncodeToString(signature),
		ArtifactType: CosignSignatureArtifactType, LayerMediaType: CosignSimpleSigningMediaType}, nil
}

func loadLocalSigner(path, password string) (crypto.Signer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("key path is empty")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("key file is missing, not regular, or has group/world permissions")
	}
	// #nosec G304 — the path comes from the operator's own configuration, and
	// the file was checked to be a regular file without group/world access.
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("key file could not be read or exceeds 1 MiB")
	}
	passFunc := cryptoutils.SkipPassword
	if password != "" {
		passFunc = cryptoutils.StaticPasswordFunc([]byte(password))
	}
	parsed, err := cryptoutils.UnmarshalPEMToPrivateKey(data, passFunc)
	if err != nil {
		return nil, errors.New("PEM does not contain a readable private signing key")
	}
	signer, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, errors.New("PEM does not contain a supported private signing key")
	}
	switch key := signer.(type) {
	case *ecdsa.PrivateKey:
		if key.Curve != elliptic.P256() {
			return nil, errors.New("cosign-compatible ECDSA signing requires P-256")
		}
	case *rsa.PrivateKey:
		if key.Size() < 256 {
			return nil, errors.New("RSA signing key must be at least 2048 bits")
		}
	case ed25519.PrivateKey:
	default:
		return nil, errors.New("unsupported private key type")
	}
	return signer, nil
}

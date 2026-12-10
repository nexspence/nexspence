package service

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ErrSBOMOutputLimit reports that Syft produced more output than the
// configured cap allows, so the document was discarded instead of truncated.
var ErrSBOMOutputLimit = errors.New("SBOM output exceeded configured limit")

// The formats the service can produce. Syft writes both of them as JSON, and
// the SPDX one is the default because it is the format the ecosystem reads.
const (
	SBOMFormatSPDXJSON      = "spdx-json"
	SBOMFormatCycloneDXJSON = "cyclonedx-json"
	maxSyftErrorBytes       = 8 << 10
)

// SyftOptions controls an operator-supplied Syft executable.
type SyftOptions struct {
	Enabled        bool
	Bin            string
	Timeout        time.Duration
	MaxOutputBytes int64
	DefaultFormat  string
}

type syftRunner func(context.Context, string, []string, []string, int64) ([]byte, []byte, error)

// SBOMService runs Syft on demand. It has no upload hook and never generates
// SBOMs automatically.
type SBOMService struct {
	options           SyftOptions
	registryAuthority string
	registryUseHTTP   bool
	username          string
	password          string
	runner            syftRunner
}

// NewSBOMService builds the on-demand SBOM service. It fills in the defaults
// the operator left out, so a partially configured instance still starts.
func NewSBOMService(options SyftOptions) *SBOMService {
	if options.Bin == "" {
		options.Bin = "syft"
	}
	if options.Timeout <= 0 {
		options.Timeout = 10 * time.Minute
	}
	if options.MaxOutputBytes <= 0 {
		options.MaxOutputBytes = 64 << 20
	}
	if options.DefaultFormat == "" {
		options.DefaultFormat = SBOMFormatSPDXJSON
	}
	return &SBOMService{options: options, runner: runSyft}
}

// WithCredentials supplies registry pull credentials through Syft's supported
// environment settings rather than command-line arguments.
func (s *SBOMService) WithCredentials(username, password string) *SBOMService {
	s.username, s.password = username, password
	return s
}

// WithRegistryURL configures Syft for this instance's registry authority and
// transport. Syft uses these settings to scope credentials and to pull from
// local HTTP installations without downgrading HTTPS registries.
func (s *SBOMService) WithRegistryURL(registryURL string) *SBOMService {
	u, err := url.Parse(strings.TrimSpace(registryURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		s.registryAuthority = ""
		s.registryUseHTTP = false
		return s
	}
	s.registryAuthority = u.Host
	s.registryUseHTTP = u.Scheme == "http"
	return s
}

// Status reports whether the configured Syft executable can be invoked.
func (s *SBOMService) Status(ctx context.Context) ScannerStatus {
	if !s.options.Enabled {
		return ScannerStatus{State: ScannerDisabled, Message: "SBOM generation is disabled by configuration"}
	}
	bin := s.options.Bin
	looked := bin
	if !strings.ContainsRune(bin, '/') {
		looked += " on PATH"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return ScannerStatus{State: ScannerMissing, Message: "Syft not found: looked for " + looked}
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// #nosec G204 — the binary is an operator-configured path resolved through
	// exec.LookPath, and the only argument is a fixed literal.
	out, err := exec.CommandContext(probeCtx, resolved, "version").CombinedOutput()
	if err != nil {
		return ScannerStatus{State: ScannerBroken, Path: resolved, Message: "Syft found at " + resolved + " but will not run: " + boundedText(out, maxSyftErrorBytes)}
	}
	version := strings.TrimSpace(string(out))
	return ScannerStatus{State: ScannerReady, Path: resolved, Version: version, Message: "Syft ready"}
}

// Generate returns one SPDX JSON or CycloneDX JSON document for imageRef.
func (s *SBOMService) Generate(ctx context.Context, imageRef, format string) ([]byte, error) {
	if !s.options.Enabled {
		return nil, errors.New("SBOM generation is disabled by configuration")
	}
	imageRef = strings.TrimSpace(imageRef)
	if imageRef == "" || strings.HasPrefix(imageRef, "-") {
		return nil, errors.New("invalid image reference")
	}
	if format == "" {
		format = s.options.DefaultFormat
	}
	if format != SBOMFormatSPDXJSON && format != SBOMFormatCycloneDXJSON {
		return nil, fmt.Errorf("unsupported SBOM format %q: use %s or %s", format, SBOMFormatSPDXJSON, SBOMFormatCycloneDXJSON)
	}
	bin, err := exec.LookPath(s.options.Bin)
	if err != nil {
		return nil, fmt.Errorf("the Syft executable was not found: %s", s.options.Bin)
	}
	callCtx, cancel := context.WithTimeout(ctx, s.options.Timeout)
	defer cancel()
	args := []string{"scan", imageRef, "--output", format}
	out, stderr, runErr := s.runner(callCtx, bin, args,
		syftEnv(os.Environ(), s.registryAuthority, s.registryUseHTTP, s.username, s.password),
		s.options.MaxOutputBytes)
	if int64(len(out)) > s.options.MaxOutputBytes || errors.Is(runErr, ErrSBOMOutputLimit) {
		return nil, fmt.Errorf("the SBOM output exceeds the configured limit of %d bytes", s.options.MaxOutputBytes)
	}
	if runErr != nil {
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("the SBOM generation timed out after %s", s.options.Timeout)
		}
		message := sanitizeSyftText(strings.TrimSpace(string(stderr)), s.username, s.password)
		if message == "" {
			message = "process failed"
		}
		return nil, fmt.Errorf("the Syft run failed: %s", boundedText([]byte(message), maxSyftErrorBytes))
	}
	if len(out) == 0 {
		return nil, errors.New("the Syft run produced an empty SBOM")
	}
	return out, nil
}

func syftEnv(parent []string, authority string, useHTTP bool, username, password string) []string {
	env := make([]string, 0, len(parent)+4)
	for _, item := range parent {
		key, _, _ := strings.Cut(item, "=")
		switch key {
		case "SYFT_REGISTRY_AUTH_AUTHORITY", "SYFT_REGISTRY_AUTH_USERNAME", "SYFT_REGISTRY_AUTH_PASSWORD", "SYFT_REGISTRY_INSECURE_USE_HTTP":
			continue
		}
		env = append(env, item)
	}
	if authority != "" {
		env = append(env, "SYFT_REGISTRY_AUTH_AUTHORITY="+authority)
	}
	if username != "" {
		env = append(env, "SYFT_REGISTRY_AUTH_USERNAME="+username)
	}
	if password != "" {
		env = append(env, "SYFT_REGISTRY_AUTH_PASSWORD="+password)
	}
	if useHTTP {
		env = append(env, "SYFT_REGISTRY_INSECURE_USE_HTTP=true")
	}
	return env
}

func runSyft(ctx context.Context, bin string, args, env []string, maxOutput int64) ([]byte, []byte, error) {
	stdout := &cappedBuffer{limit: maxOutput}
	stderr := &cappedBuffer{limit: maxSyftErrorBytes}
	// #nosec G204 — executable is operator-configured and args are passed directly,
	// without a shell; image refs beginning with a flag are rejected above.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, stdout, stderr
	err := cmd.Run()
	if stdout.exceeded {
		return stdout.Bytes(), stderr.Bytes(), ErrSBOMOutputLimit
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

type cappedBuffer struct {
	buf      []byte
	limit    int64
	exceeded bool
}

func (b *cappedBuffer) Bytes() []byte { return b.buf }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	remaining := b.limit - int64(len(b.buf))
	if remaining <= 0 {
		b.exceeded = b.exceeded || original > 0
		return original, nil
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
		b.exceeded = true
	}
	b.buf = append(b.buf, p...)
	return original, nil
}

func sanitizeSyftText(message, username, password string) string {
	if username != "" {
		message = strings.ReplaceAll(message, username, "[REDACTED]")
	}
	if password != "" {
		message = strings.ReplaceAll(message, password, "[REDACTED]")
	}
	return message
}

func boundedText(data []byte, limit int) string {
	if len(data) > limit {
		return string(data[:limit]) + "…"
	}
	return string(data)
}

// DockerScanImageDigestRef builds an OCI pull reference pinned to an immutable
// manifest digest in a repository served by this Nexspence instance.
func DockerScanImageDigestRef(baseURL, repoName, imageName, digest string) string {
	baseURL = strings.TrimSpace(baseURL)
	repoName = strings.Trim(strings.TrimSpace(repoName), "/")
	imageName = strings.Trim(strings.TrimSpace(imageName), "/")
	if baseURL == "" || repoName == "" || imageName == "" || !validSBOMDigest(digest) {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	prefix := strings.TrimSuffix(strings.TrimSpace(u.Path), "/")
	if prefix == "/" {
		prefix = ""
	}
	return u.Host + prefix + "/repository/" + repoName + "/" + imageName + "@" + digest
}

func validSBOMDigest(digest string) bool {
	algorithm, value, ok := strings.Cut(digest, ":")
	if !ok || algorithm != "sha256" || len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

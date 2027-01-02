package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSBOMGenerateUsesFormatImageAndRegistryCredentials(t *testing.T) {
	var gotBin string
	var gotArgs, gotEnv []string
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"}).
		WithCredentials("registry-user", "registry-pass").
		WithRegistryURL("http://localhost:8081")
	svc.runner = func(_ context.Context, bin string, args, env []string, _ int64) ([]byte, []byte, error) {
		gotBin, gotArgs, gotEnv = bin, args, env
		return []byte(`{"spdxVersion":"SPDX-2.3"}`), nil, nil
	}

	got, err := svc.Generate(context.Background(), "localhost:8081/repository/oci/a/b:1.2", "cyclonedx-json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"spdxVersion":"SPDX-2.3"}`, string(got))
	assert.Equal(t, "/bin/echo", gotBin)
	assert.Equal(t, []string{"scan", "localhost:8081/repository/oci/a/b:1.2", "--output", "cyclonedx-json"}, gotArgs)
	assert.Contains(t, gotEnv, "SYFT_REGISTRY_AUTH_USERNAME=registry-user")
	assert.Contains(t, gotEnv, "SYFT_REGISTRY_AUTH_PASSWORD=registry-pass")
	assert.Contains(t, gotEnv, "SYFT_REGISTRY_AUTH_AUTHORITY=localhost:8081")
	assert.Contains(t, gotEnv, "SYFT_REGISTRY_INSECURE_USE_HTTP=true")
}

func TestSBOMRegistryURLKeepsTLSForHTTPSRegistries(t *testing.T) {
	var gotEnv []string
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"}).
		WithRegistryURL("https://registry.example:5443/prefix")
	svc.runner = func(_ context.Context, _ string, _ []string, env []string, _ int64) ([]byte, []byte, error) {
		gotEnv = env
		return []byte("{}"), nil, nil
	}
	_, err := svc.Generate(context.Background(), "registry.example:5443/prefix/repository/oci/app:1", "")
	require.NoError(t, err)
	assert.Contains(t, gotEnv, "SYFT_REGISTRY_AUTH_AUTHORITY=registry.example:5443")
	assert.NotContains(t, gotEnv, "SYFT_REGISTRY_INSECURE_USE_HTTP=true")
}

func TestSBOMGenerateDefaultsFormatAndRejectsFlagShapedImage(t *testing.T) {
	var gotArgs []string
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"}).WithCredentials("", "")
	svc.runner = func(_ context.Context, _ string, args, _ []string, _ int64) ([]byte, []byte, error) {
		gotArgs = args
		return []byte("{}"), nil, nil
	}
	_, err := svc.Generate(context.Background(), "registry.example/team/image:tag", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"scan", "registry.example/team/image:tag", "--output", "spdx-json"}, gotArgs)
	_, err = svc.Generate(context.Background(), "--help", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid image reference")
}

func TestSBOMGenerateRejectsUnsupportedFormatsBeforeRunning(t *testing.T) {
	run := false
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"})
	svc.runner = func(context.Context, string, []string, []string, int64) ([]byte, []byte, error) {
		run = true
		return nil, nil, nil
	}
	_, err := svc.Generate(context.Background(), "image:latest", "xml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported SBOM format")
	assert.False(t, run)
}

func TestSBOMGenerateBoundsOutputAndSanitizesErrors(t *testing.T) {
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 4, DefaultFormat: "spdx-json"}).WithCredentials("alice", "s3cret")
	svc.runner = func(context.Context, string, []string, []string, int64) ([]byte, []byte, error) {
		return []byte("12345"), []byte("login alice failed with s3cret"), errors.New("exit status 1")
	}
	_, err := svc.Generate(context.Background(), "image:tag", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds the configured limit")
	assert.NotContains(t, err.Error(), "alice")
	assert.NotContains(t, err.Error(), "s3cret")
}

func TestSBOMGenerateReturnsActionableToolError(t *testing.T) {
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Minute, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"})
	svc.runner = func(context.Context, string, []string, []string, int64) ([]byte, []byte, error) {
		return nil, []byte("registry unavailable"), errors.New("exit status 1")
	}
	_, err := svc.Generate(context.Background(), "image:tag", "")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "Syft") && strings.Contains(err.Error(), "registry unavailable"))
}

func TestSBOMGenerateHonorsTimeout(t *testing.T) {
	svc := NewSBOMService(SyftOptions{Enabled: true, Bin: "/bin/echo", Timeout: time.Millisecond, MaxOutputBytes: 1024, DefaultFormat: "spdx-json"})
	svc.runner = func(ctx context.Context, _ string, _ []string, _ []string, _ int64) ([]byte, []byte, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	_, err := svc.Generate(context.Background(), "image:tag", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
}

func TestSBOMStatusDisabledAndMissing(t *testing.T) {
	disabled := NewSBOMService(SyftOptions{Enabled: false, Bin: "/bin/echo"}).Status(context.Background())
	assert.Equal(t, ScannerDisabled, disabled.State)
	missing := NewSBOMService(SyftOptions{Enabled: true, Bin: "/no/such/syft"}).Status(context.Background())
	assert.Equal(t, ScannerMissing, missing.State)
	assert.True(t, strings.Contains(missing.Message, "Syft"))
}

func TestRunSyftCapsChildStdout(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-syft")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nprintf 12345\n"), 0o700))
	out, _, err := runSyft(context.Background(), bin, nil, os.Environ(), 4)
	t.Logf("out=%q err=%v", out, err)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSBOMOutputLimit)
	assert.LessOrEqual(t, len(out), 4)
}

func TestCappedBufferCapsWrites(t *testing.T) {
	b := &cappedBuffer{limit: 4}
	n, err := b.Write([]byte("12345"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Equal(t, "1234", string(b.Bytes()))
	assert.True(t, b.exceeded)
}

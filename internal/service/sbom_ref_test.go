package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDockerScanImageDigestRef(t *testing.T) {
	assert.Equal(t, "registry.example/prefix/repository/oci-hosted/team/app@sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd",
		DockerScanImageDigestRef("https://registry.example/prefix/", "oci-hosted", "team/app", "sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"))
	assert.Empty(t, DockerScanImageDigestRef("not a url", "oci", "app", "sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"))
	assert.Empty(t, DockerScanImageDigestRef("https://registry.example", "oci", "app", ""))
}

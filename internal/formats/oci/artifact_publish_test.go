package oci_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/oci"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

const sbomPayload = `{"spdxVersion":"SPDX-2.3"}`

// A publication that is listed as a referrer is the only kind a client can
// find: the whole point of publishing an artifact is that the referrers
// index names it.
func TestPublishArtifact_SuccessIsListedAsReferrer(t *testing.T) {
	repo := hostedOCIRepo("r1", "oci-hosted")
	r, deps := setupWithDeps(repo)
	subjectDigest := pushManifestBody(t, r, repo.Name, "app/service", "1.2.3", helmChartManifest)

	published, err := oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
		"application/spdx+json", "application/spdx+json", []byte(sbomPayload))
	require.NoError(t, err)

	referrers, err := deps.Components.ListOCIReferrers(t.Context(), []string{repo.Name}, "app/service", subjectDigest)
	require.NoError(t, err)
	require.Len(t, referrers, 1, "a published artifact must be listed for its subject")
	assert.Equal(t, published.Digest, referrers[0].Version)

	_, _, descriptors := getReferrers(t, r, repo.Name, "app/service", subjectDigest, "")
	require.Len(t, descriptors, 1, "the referrers endpoint must name the published artifact")
	assert.Equal(t, published.Digest, descriptors[0].Digest)
}

// A publication whose registration failed is not a publication: the caller
// must not receive a digest, and no referrer index may list the artifact.
func TestPublishArtifact_FailedRegistrationIsNotPublishedAndNotDiscoverable(t *testing.T) {
	repo := hostedOCIRepo("r1", "oci-hosted")
	r, deps := setupWithDeps(repo)
	subjectDigest := pushManifestBody(t, r, repo.Name, "app/service", "1.2.3", helmChartManifest)
	comps, ok := deps.Components.(*testutil.ComponentRepo)
	require.True(t, ok)
	comps.UpdateExtraErr = errors.New("db is down")

	published, err := oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
		"application/spdx+json", "application/spdx+json", []byte(sbomPayload))
	require.Error(t, err)
	assert.Nil(t, published, "a failed publication must not be reported as published")

	referrers, err := deps.Components.ListOCIReferrers(t.Context(), []string{repo.Name}, "app/service", subjectDigest)
	require.NoError(t, err)
	assert.Empty(t, referrers, "an artifact no referrer index lists must not be advertised")

	_, _, descriptors := getReferrers(t, r, repo.Name, "app/service", subjectDigest, "")
	assert.Empty(t, descriptors)
}

// A failed publication leaves nothing behind: the manifest, the payload and
// the config it wrote are stored but discoverable by nobody, and a retried
// signature writes a different manifest every time, so they accumulate.
func TestPublishArtifact_FailedRegistrationLeavesNoAssetsBehind(t *testing.T) {
	repo := hostedOCIRepo("r1", "oci-hosted")
	r, deps := setupWithDeps(repo)
	subjectDigest := pushManifestBody(t, r, repo.Name, "app/service", "1.2.3", helmChartManifest)
	before := assetPaths(t, deps, repo.Name)
	comps, ok := deps.Components.(*testutil.ComponentRepo)
	require.True(t, ok)
	comps.UpdateExtraErr = errors.New("db is down")

	_, err := oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
		"application/spdx+json", "application/spdx+json", []byte(sbomPayload))
	require.Error(t, err)
	assert.Equal(t, before, assetPaths(t, deps, repo.Name),
		"a failed publication must leave no manifest, payload or config behind")
}

// The manifest write is the step that can fail after the payload and the
// config are already stored. Those two must not stay behind either.
func TestPublishArtifact_FailedManifestWriteLeavesNoAssetsBehind(t *testing.T) {
	repo := hostedOCIRepo("r1", "oci-hosted")
	r, deps := setupWithDeps(repo)
	subjectDigest := pushManifestBody(t, r, repo.Name, "app/service", "1.2.3", helmChartManifest)
	before := assetPaths(t, deps, repo.Name)

	// A quota that fits the payload and the empty config but not the
	// manifest: the manifest write is refused after the two are stored.
	used, err := deps.Assets.SumSizeByRepo(t.Context(), repo.Name)
	require.NoError(t, err)
	quota := used + int64(len(sbomPayload)) + 2 + 1
	repo.QuotaBytes = &quota

	_, err = oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
		"application/spdx+json", "application/spdx+json", []byte(sbomPayload))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "store artifact manifest")
	assert.Equal(t, before, assetPaths(t, deps, repo.Name),
		"a failed publication must leave no manifest, payload or config behind")
}

// assetPaths lists the stored asset paths of a repository, sorted.
func assetPaths(t *testing.T, deps formats.Deps, repoName string) []string {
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

// A failed publication must not take an earlier publication's assets with it.
// The empty config is shared by every artifact of an image and an identical
// payload repeats, so the cleanup may only remove what this publication
// actually created. Removing more would delete the config, the payload or
// the manifest a client is still pulling, while the referrers index keeps
// advertising the artifact whose bytes are gone.
func TestPublishArtifact_FailedSecondPublicationKeepsEarlierArtifacts(t *testing.T) {
	cases := map[string]string{
		// A different payload writes a new payload blob and a new manifest,
		// but shares the empty config with every other artifact of the image.
		"different payload": `{"spdxVersion":"SPDX-2.3","name":"other"}`,
		// The identical artifact repeats every path: payload, config and
		// manifest.
		"identical artifact": sbomPayload,
	}
	for name, secondPayload := range cases {
		t.Run(name, func(t *testing.T) {
			repo := hostedOCIRepo("r1", "oci-hosted")
			r, deps := setupWithDeps(repo)
			subjectDigest := pushManifestBody(t, r, repo.Name, "app/service", "1.2.3", helmChartManifest)

			first, err := oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
				"application/spdx+json", "application/spdx+json", []byte(sbomPayload))
			require.NoError(t, err)

			// The referrer registration is the step that fails after the
			// payload, the config and the manifest are already stored.
			comps, ok := deps.Components.(*testutil.ComponentRepo)
			require.True(t, ok)
			comps.UpdateExtraErr = errors.New("db is down")

			_, err = oci.PublishArtifact(t.Context(), deps, repo.Name, "app/service", subjectDigest,
				"application/spdx+json", "application/spdx+json", []byte(secondPayload))
			require.Error(t, err, "the second publication must fail")

			assert.True(t, assetStored(t, deps, repo.Name, first.ManifestPath),
				"the earlier publication's manifest must survive the failed one")
			assert.True(t, assetStored(t, deps, repo.Name, "/blobs/app/service/"+first.LayerDigest),
				"the earlier publication's payload must survive the failed one")
			assert.True(t, assetStored(t, deps, repo.Name, "/blobs/app/service/"+emptyConfigDigest()),
				"the empty config every artifact of the image names must survive the failed one")

			referrers, err := deps.Components.ListOCIReferrers(t.Context(), []string{repo.Name}, "app/service", subjectDigest)
			require.NoError(t, err)
			require.Len(t, referrers, 1, "the earlier publication must still be listed as a referrer")
			assert.Equal(t, first.Digest, referrers[0].Version)
		})
	}
}

// assetStored reports whether the path is still stored in the repository.
func assetStored(t *testing.T, deps formats.Deps, repoName, path string) bool {
	t.Helper()
	asset, err := deps.Assets.GetByPath(t.Context(), repoName, path)
	return err == nil && asset != nil
}

// emptyConfigDigest is the digest of the OCI empty config ("{}") that every
// artifact of an image names in its config descriptor.
func emptyConfigDigest() string {
	sum := sha256.Sum256([]byte(`{}`))
	return "sha256:" + hex.EncodeToString(sum[:])
}

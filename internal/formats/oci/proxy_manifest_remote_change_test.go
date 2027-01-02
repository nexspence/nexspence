package oci_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A tag's manifest fetched from a previous remote_url is fetched from the new
// one at once and without a conditional request, which the new remote could
// answer 304 (#887).
func TestHandler_ProxyManifest_TagFromPreviousRemoteIsFetchedAgain(t *testing.T) {
	const oldBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	const newBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[],"annotations":{"remote":"new"}}`
	serve := func(body string, conditional *atomic.Bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-Modified-Since") != "" {
				conditional.Store(true)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", proxyOCIIndexType)
			fmt.Fprint(w, body)
		}))
	}
	var oldConditional, newConditional atomic.Bool
	oldUp := serve(oldBody, &oldConditional)
	defer oldUp.Close()
	newUp := serve(newBody, &newConditional)
	defer newUp.Close()

	repo := proxyManifestRepo(oldUp.URL)
	r, _ := setupWithDeps(repo)
	require.Equal(t, oldBody, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())

	repo.ProxyConfig["remote_url"] = newUp.URL
	assert.Equal(t, newBody, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())
	assert.False(t, newConditional.Load(), "the new remote is not asked about the old remote's manifest")
	assert.False(t, oldConditional.Load(), "the old remote is not asked again")
}

// A tag the new remote does not serve (401, 403, 404, 410) is its miss, not
// the previous remote's manifest. A 404/410 untags it, so a later failure of
// the new remote does not bring it back, while the manifest stays reachable by
// digest; after a 401/403 a failure still serves it.
func TestHandler_ProxyManifest_TagFromPreviousRemoteOnMissOrFailure(t *testing.T) {
	const oldBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	for _, miss := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(miss), func(t *testing.T) {
			oldUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", proxyOCIIndexType)
				fmt.Fprint(w, oldBody)
			}))
			defer oldUp.Close()
			var status atomic.Int32
			status.Store(int32(miss))
			newUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(int(status.Load()))
			}))
			defer newUp.Close()

			repo := proxyManifestRepo(oldUp.URL)
			r, _ := setupWithDeps(repo)
			require.Equal(t, oldBody, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())
			tagsList := func() string {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/proxy/v2/library/mongo/tags/list", nil))
				return w.Body.String()
			}
			require.Contains(t, tagsList(), "8.2.5", "the tag is listed while cached")

			repo.ProxyConfig["remote_url"] = newUp.URL
			w := manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType)
			assert.Equal(t, miss, w.Code)
			assert.NotContains(t, w.Body.String(), "manifests")

			status.Store(http.StatusServiceUnavailable)
			w = manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType)
			if miss == http.StatusNotFound || miss == http.StatusGone {
				assert.Equal(t, http.StatusServiceUnavailable, w.Code, "untagged: the failure is relayed")
				assert.NotContains(t, w.Body.String(), "manifests")
				assert.NotContains(t, tagsList(), "8.2.5", "an untagged tag is not listed")
				repo.ProxyConfig["remote_url"] = oldUp.URL
				status.Store(http.StatusOK)
				oldUp.Close()
				byDigest := manifestRequest(r, http.MethodGet, digest(oldBody), proxyOCIIndexType)
				assert.Equal(t, oldBody, byDigest.Body.String(), "the manifest stays reachable by digest")
				return
			}
			assert.Equal(t, oldBody, w.Body.String(), "kept through a refusal")
		})
	}
}

// A 304 to the unconditional request for a previous remote's tag confirms
// nothing, and is no proxy error: an upstream that answers so does it every
// time.
func TestHandler_ProxyManifest_UnconditionalNotModifiedIsNoProxyError(t *testing.T) {
	const oldBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	oldUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", proxyOCIIndexType)
		fmt.Fprint(w, oldBody)
	}))
	defer oldUp.Close()
	var hits atomic.Int32
	newUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotModified)
	}))
	defer newUp.Close()

	repo := proxyManifestRepo(oldUp.URL)
	disp := &recordingDispatcher{}
	r := setupWithWebhooks(repo, disp)
	require.Equal(t, oldBody, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())

	repo.ProxyConfig["remote_url"] = newUp.URL
	for range 2 {
		assert.Equal(t, oldBody, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())
	}
	assert.Equal(t, int32(2), hits.Load(), "not confirmed: asked again")
	for _, e := range disp.events {
		assert.NotEqual(t, domain.EventProxyError, e.Event)
	}
}

// A tag's manifest whose source is not recorded — stored before sources were
// — is revalidated without a condition once, and conditionally again once it
// is tracked (#887).
func TestHandler_ProxyManifest_UntrackedTagIsRevalidatedWhole(t *testing.T) {
	const body = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	var conditional atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") != "" {
			conditional.Store(true)
		}
		w.Header().Set("Content-Type", proxyOCIIndexType)
		fmt.Fprint(w, body)
	}))
	defer up.Close()
	repo := proxyManifestRepo(up.URL)
	repo.ProxyConfig["metadata_max_age"] = 0.000000001
	r, d := setupWithDeps(repo)
	require.Equal(t, body, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())

	assets := d.Assets.(*testutil.AssetRepo)
	for _, p := range assets.CreatedPaths() {
		if a, err := assets.GetByPath(t.Context(), repo.Name, p); err == nil && a != nil {
			a.SourceRemote = ""
		}
	}
	require.Equal(t, body, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())
	assert.False(t, conditional.Load(), "an untracked tag is asked for whole")

	require.Equal(t, body, manifestRequest(r, http.MethodGet, "8.2.5", proxyOCIIndexType).Body.String())
	assert.True(t, conditional.Load(), "tracked again, it is revalidated conditionally")
}

package helm_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/helm"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// countingUpstream serves a one-chart index.yaml and its tarball, counting
// index downloads. fail makes the index answer 500; delay slows it down.
type countingUpstream struct {
	*httptest.Server
	indexHits atomic.Int32
	fail      atomic.Bool
	delay     atomic.Int64 // time.Duration
	version   atomic.Value
}

func newCountingUpstream(t *testing.T) *countingUpstream {
	t.Helper()
	u := &countingUpstream{}
	u.version.Store("1.0.0")
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			u.indexHits.Add(1)
			time.Sleep(time.Duration(u.delay.Load()))
			if u.fail.Load() {
				http.Error(w, "upstream down", http.StatusInternalServerError)
				return
			}
			v := u.version.Load().(string)
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  widget:\n  - name: widget\n    version: \"" + v +
				"\"\n    urls:\n    - widget-" + v + ".tgz\n"))
		case "/widget-1.0.0.tgz":
			_, _ = w.Write([]byte("widget-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func getIndex(t *testing.T, r http.Handler, repoName string) (int, []string) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/"+repoName+"/index.yaml", nil))
	if w.Code != http.StatusOK {
		return w.Code, nil
	}
	var doc struct {
		Entries map[string][]struct {
			Version string `json:"version"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
	var versions []string
	for _, v := range doc.Entries["widget"] {
		versions = append(versions, v.Version)
	}
	return w.Code, versions
}

// The catalog and the download path share one upstream fetch per freshness
// window.
func TestHelm_ProxyIndex_ServedFromCache(t *testing.T) {
	up := newCountingUpstream(t)
	r, _ := setupProxyWithIndexTTL(t, "helm-cache", up.URL, time.Minute)

	for range 3 {
		code, versions := getIndex(t, r, "helm-cache")
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, []string{"1.0.0"}, versions)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/helm-cache/widget-1.0.0.tgz", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, int32(1), up.indexHits.Load(),
		"three catalog requests and a tarball lookup within the TTL cost one upstream fetch")
}

// The freshness window is the repository's metadata_max_age; unset, it is
// helm.index_cache_ttl when that is set, else the default metadata_max_age.
func TestHelm_ProxyIndex_FreshnessWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ttl     time.Duration
		maxAge  any
		refetch bool
	}{
		{name: "default metadata_max_age", refetch: false},
		{name: "helm.index_cache_ttl replaces the default", ttl: 50 * time.Millisecond, refetch: true},
		{name: "metadata_max_age wins over helm.index_cache_ttl", ttl: 50 * time.Millisecond, maxAge: 3600, refetch: false},
		{name: "metadata_max_age alone", maxAge: 0.05, refetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newCountingUpstream(t)
			repo := helmProxy("helm-window", up.URL)
			if tc.maxAge != nil {
				repo.ProxyConfig["metadata_max_age"] = tc.maxAge
			}
			r := node(t, sharedDeps(tc.ttl, repo))

			_, versions := getIndex(t, r, "helm-window")
			assert.Equal(t, []string{"1.0.0"}, versions)
			up.version.Store("2.0.0")
			time.Sleep(100 * time.Millisecond)
			_, versions = getIndex(t, r, "helm-window")
			if tc.refetch {
				assert.Equal(t, []string{"2.0.0"}, versions)
			} else {
				assert.Equal(t, []string{"1.0.0"}, versions)
			}
		})
	}
}

// After the window the catalog is refetched and picks up upstream changes.
func TestHelm_ProxyIndex_RefetchedAfterWindow(t *testing.T) {
	up := newCountingUpstream(t)
	r, _ := setupProxyWithIndexTTL(t, "helm-expire", up.URL, time.Second)

	_, versions := getIndex(t, r, "helm-expire")
	assert.Equal(t, []string{"1.0.0"}, versions)
	up.version.Store("2.0.0")
	_, versions = getIndex(t, r, "helm-expire")
	assert.Equal(t, []string{"1.0.0"}, versions, "within the TTL the cached catalog answers")

	time.Sleep(1200 * time.Millisecond)
	_, versions = getIndex(t, r, "helm-expire")
	assert.Equal(t, []string{"2.0.0"}, versions)
	assert.Equal(t, int32(2), up.indexHits.Load())
}

// While upstream is down the stored copy is served.
func TestHelm_ProxyIndex_ServesStoredCopyWhileUpstreamDown(t *testing.T) {
	up := newCountingUpstream(t)
	r, _ := setupProxyWithIndexTTL(t, "helm-stale", up.URL, 50*time.Millisecond)

	code, versions := getIndex(t, r, "helm-stale")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, []string{"1.0.0"}, versions)

	up.fail.Store(true)
	time.Sleep(80 * time.Millisecond)
	code, versions = getIndex(t, r, "helm-stale")
	require.Equal(t, http.StatusOK, code, "a failed refetch must not take the catalog away")
	assert.Equal(t, []string{"1.0.0"}, versions)
	assert.Equal(t, int32(2), up.indexHits.Load(), "the refetch was attempted")

	up.fail.Store(false)
	up.version.Store("2.0.0")
	time.Sleep(80 * time.Millisecond)
	_, versions = getIndex(t, r, "helm-stale")
	assert.Equal(t, []string{"2.0.0"}, versions, "a recovered upstream replaces the stale copy")
}

// With no stored copy yet, an upstream failure is still a 502.
func TestHelm_ProxyIndex_FailureWithoutStoredCopy(t *testing.T) {
	up := newCountingUpstream(t)
	up.fail.Store(true)
	r, _ := setupProxyWithIndexTTL(t, "helm-nogood", up.URL, time.Minute)

	code, _ := getIndex(t, r, "helm-nogood")
	assert.Equal(t, http.StatusBadGateway, code)
}

// Concurrent catalog requests share one upstream download.
func TestHelm_ProxyIndex_ConcurrentRequestsShareOneFetch(t *testing.T) {
	up := newCountingUpstream(t)
	up.delay.Store(int64(100 * time.Millisecond))
	r, _ := setupProxyWithIndexTTL(t, "helm-burst", up.URL, time.Minute)

	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/helm-burst/index.yaml", nil))
			codes[i] = w.Code
		}()
	}
	wg.Wait()
	for _, c := range codes {
		assert.Equal(t, http.StatusOK, c)
	}
	assert.Equal(t, int32(1), up.indexHits.Load())
}

// node is one Nexspence node: its own Helm handler over storage it shares with
// the other nodes.
func node(t *testing.T, d formats.Deps) http.Handler {
	t.Helper()
	h := helm.New(d)
	t.Cleanup(h.Close)
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) { h.ServeHTTP(c) })
	return r
}

func sharedDeps(ttl time.Duration, repos ...*domain.Repository) formats.Deps {
	return formats.Deps{
		Repos:      testutil.NewRepoRepo(repos...),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
		BaseURL:    testBaseURL,

		HelmIndexCacheTTL: ttl,
	}
}

func helmProxy(name, remote string) *domain.Repository {
	return &domain.Repository{
		ID: name, Name: name, Format: "helm",
		Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": remote},
	}
}

// The upstream index is stored: a second node answers from the copy the first
// one stored, and a restarted node keeps serving it while upstream is down.
func TestHelm_ProxyIndex_StoredCopyIsShared(t *testing.T) {
	up := newCountingUpstream(t)
	d := sharedDeps(time.Minute, helmProxy("helm-shared", up.URL))

	code, versions := getIndex(t, node(t, d), "helm-shared")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, []string{"1.0.0"}, versions)

	code, versions = getIndex(t, node(t, d), "helm-shared")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, []string{"1.0.0"}, versions)
	assert.Equal(t, int32(1), up.indexHits.Load(), "the second node uses the stored copy")

	up.fail.Store(true)
	d.HelmIndexCacheTTL = time.Nanosecond
	code, versions = getIndex(t, node(t, d), "helm-shared")
	require.Equal(t, http.StatusOK, code, "a restarted node serves the stored copy while upstream is down")
	assert.Equal(t, []string{"1.0.0"}, versions)
}

// While upstream is down a stored copy answers, and upstream is asked again
// only once the TTL has passed, not on every request.
func TestHelm_ProxyIndex_FailedRefreshWaitsForTTL(t *testing.T) {
	up := newCountingUpstream(t)
	r, _ := setupProxyWithIndexTTL(t, "helm-offline", up.URL, 200*time.Millisecond)

	code, _ := getIndex(t, r, "helm-offline")
	require.Equal(t, http.StatusOK, code)
	up.fail.Store(true)
	time.Sleep(250 * time.Millisecond)
	for range 5 {
		code, _ := getIndex(t, r, "helm-offline")
		require.Equal(t, http.StatusOK, code)
	}
	assert.Equal(t, int32(2), up.indexHits.Load(), "one failed refresh, then the stored copy until the TTL passes")
}

// With a minimum package age the catalog is filtered again on every refresh:
// a version that has grown old enough appears although upstream has not
// changed its index.
func TestHelm_ProxyIndex_AgedVersionAppearsWithoutUpstreamChange(t *testing.T) {
	created := time.Now().UTC().Add(-500 * time.Millisecond).Format(time.RFC3339Nano)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  widget:\n  - name: widget\n    version: \"1.0.0\"\n    created: \"" +
			created + "\"\n    urls:\n    - widget-1.0.0.tgz\n"))
	}))
	t.Cleanup(up.Close)
	repo := helmProxy("helm-aging", up.URL)
	repo.ProxyConfig["minimum_package_age"] = 2
	r := node(t, sharedDeps(100*time.Millisecond, repo))

	_, versions := getIndex(t, r, "helm-aging")
	assert.Empty(t, versions, "too young to be listed")
	time.Sleep(2 * time.Second)
	_, versions = getIndex(t, r, "helm-aging")
	assert.Equal(t, []string{"1.0.0"}, versions, "old enough now, with the same upstream index")
}

// While one request refreshes an index, the others are answered with the copy
// at hand instead of waiting for the upstream.
func TestHelm_ProxyIndex_RefreshDoesNotHoldOtherRequests(t *testing.T) {
	up := newCountingUpstream(t)
	r, _ := setupProxyWithIndexTTL(t, "helm-busy", up.URL, 100*time.Millisecond)
	_, versions := getIndex(t, r, "helm-busy")
	require.Equal(t, []string{"1.0.0"}, versions)

	up.version.Store("2.0.0")
	up.delay.Store(int64(2 * time.Second))
	time.Sleep(150 * time.Millisecond)
	refreshed := make(chan string, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/helm-busy/index.yaml", nil))
		refreshed <- w.Body.String()
	}()
	require.Eventually(t, func() bool { return up.indexHits.Load() == 2 }, time.Second, 10*time.Millisecond,
		"the first request starts the refresh")

	start := time.Now()
	_, versions = getIndex(t, r, "helm-busy")
	assert.Less(t, time.Since(start), time.Second, "another request must not wait for the refresh")
	assert.Equal(t, []string{"1.0.0"}, versions)
	assert.Contains(t, <-refreshed, `"version":"2.0.0"`, "the request that refreshed gets the new catalog")
}

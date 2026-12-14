package group_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
	"github.com/nexspence-oss/nexspence/internal/formats/helm"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// helmUpstream is a Helm repository serving one chart whose version and
// response delay a test can change.
type helmUpstream struct {
	*httptest.Server
	hits    atomic.Int32
	version atomic.Value
	delay   atomic.Int64
	fail    atomic.Bool
	desc    string
}

func newHelmUpstream(t *testing.T, chart, version, desc string) *helmUpstream {
	t.Helper()
	u := &helmUpstream{desc: desc}
	u.version.Store(version)
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.yaml" {
			http.NotFound(w, r)
			return
		}
		u.hits.Add(1)
		time.Sleep(time.Duration(u.delay.Load()))
		if u.fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		v := u.version.Load().(string)
		_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  %s:\n  - name: %s\n    version: %q\n    description: %s\n    urls:\n    - %s-%s.tgz\n",
			chart, chart, v, u.desc, chart, v)
	}))
	t.Cleanup(u.Close)
	return u
}

type builtHelmGroup struct {
	r     *gin.Engine
	repos *testutil.RepoRepo
	group *domain.Repository
	deps  formats.Deps
}

// newBuiltHelmGroup serves group "helm" over the given members, with ttl as
// helm.index_cache_ttl.
func newBuiltHelmGroup(t *testing.T, ttl time.Duration, members ...*domain.Repository) *builtHelmGroup {
	t.Helper()
	names := make([]interface{}, 0, len(members))
	for _, m := range members {
		names = append(names, m.Name)
	}
	g := &domain.Repository{
		ID: "repo-helm", Name: "helm", Format: "helm",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": names},
	}
	repoRepo := testutil.NewRepoRepo(append(members, g)...)
	d := formats.Deps{
		Repos:      repoRepo,
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
		BaseURL:    "http://localhost:8080",

		HelmIndexCacheTTL: ttl,
	}
	return &builtHelmGroup{r: helmGroupNode(t, d, repoRepo), repos: repoRepo, group: g, deps: d}
}

// helmGroupNode is one node serving Helm repositories over d.
func helmGroupNode(t *testing.T, d formats.Deps, repoRepo *testutil.RepoRepo) *gin.Engine {
	t.Helper()
	helmH := helm.New(d)
	t.Cleanup(helmH.Close)
	groupH := group.New(d, map[string]formats.FormatHandler{"helm": helmH})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := repoRepo.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		helmH.ServeHTTP(c)
	})
	return r
}

// restart replaces the node with a fresh one over the same storage.
func (b *builtHelmGroup) restart(t *testing.T) {
	t.Helper()
	b.r = helmGroupNode(t, b.deps, b.repos)
}

// versions returns the group index's versions per chart.
func (b *builtHelmGroup) versions(t *testing.T) map[string][]string {
	t.Helper()
	w := get(b.r, "/repository/helm/index.yaml")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	return indexVersions(t, w.Body.Bytes())
}

// alphaVersion reads the group index without failing the test, for use in
// assert.Eventually conditions, which run off the test goroutine.
func (b *builtHelmGroup) alphaVersion() string {
	w := get(b.r, "/repository/helm/index.yaml")
	var doc struct {
		Entries map[string][]struct {
			Version string `json:"version"`
		} `json:"entries"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &doc) != nil || len(doc.Entries["alpha"]) != 1 {
		return ""
	}
	return doc.Entries["alpha"][0].Version
}

func indexVersions(t *testing.T, body []byte) map[string][]string {
	t.Helper()
	var doc struct {
		Entries map[string][]struct {
			Version string `json:"version"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(body, &doc))
	out := map[string][]string{}
	for name, charts := range doc.Entries {
		for _, c := range charts {
			out[name] = append(out[name], c.Version)
		}
	}
	return out
}

// Requests are answered from the built index: after the first one, no request
// reaches an upstream, and the index is the merge of every proxy member.
func TestGroupHelmBuilt_RequestsDoNotReachUpstream(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	b := newHelmUpstream(t, "beta", "2.0.0", "b")
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-a", a.URL), helmProxyRepo("remote-b", b.URL))

	for range 5 {
		assert.Equal(t, map[string][]string{"alpha": {"1.0.0"}, "beta": {"2.0.0"}}, g.versions(t))
	}
	assert.Equal(t, int32(1), a.hits.Load())
	assert.Equal(t, int32(1), b.hits.Load())
}

// The first requests for a group share one build.
func TestGroupHelmBuilt_FirstRequestsShareOneBuild(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	a.delay.Store(int64(100 * time.Millisecond))
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-a", a.URL))

	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = get(g.r, "/repository/helm/index.yaml").Code
		}()
	}
	wg.Wait()
	for _, c := range codes {
		assert.Equal(t, http.StatusOK, c)
	}
	assert.Equal(t, int32(1), a.hits.Load())
}

// The index is rebuilt in the background every TTL: an upstream change shows
// without any request having to wait for the upstream.
func TestGroupHelmBuilt_RebuiltInBackground(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	g := newBuiltHelmGroup(t, 100*time.Millisecond, helmProxyRepo("remote-a", a.URL))
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])

	a.delay.Store(int64(2 * time.Second))
	a.version.Store("1.1.0")
	var slowest atomic.Int64
	assert.Eventually(t, func() bool {
		start := time.Now()
		v := g.alphaVersion()
		if d := int64(time.Since(start)); d > slowest.Load() {
			slowest.Store(d)
		}
		return v == "1.1.0"
	}, 6*time.Second, 50*time.Millisecond)
	assert.Less(t, time.Duration(slowest.Load()), time.Second, "a request must not wait for the upstream, which takes 2s")
}

// A hosted member is read on every request: an upload shows at once, and a
// hosted chart version shadows a proxied one of the same name and version.
func TestGroupHelmBuilt_HostedIsLiveAndWins(t *testing.T) {
	a := newHelmUpstream(t, "widget", "1.0.0", "from-proxy")
	hosted := testutil.SimpleRepo("helm-hosted", "helm")
	g := newBuiltHelmGroup(t, time.Minute, hosted, helmProxyRepo("remote-a", a.URL))
	assert.Equal(t, map[string][]string{"widget": {"1.0.0"}}, g.versions(t))

	for _, v := range []string{"1.0.0", "2.0.0"} {
		req := httptest.NewRequest(http.MethodPut, "/repository/helm-hosted/widget-"+v+".tgz", strings.NewReader("hosted"))
		req.Header.Set("Content-Type", "application/x-tar")
		req.ContentLength = int64(len("hosted"))
		w := httptest.NewRecorder()
		g.r.ServeHTTP(w, req)
		require.Contains(t, []int{http.StatusCreated, http.StatusOK}, w.Code, w.Body.String())
	}

	w := get(g.r, "/repository/helm/index.yaml")
	require.Equal(t, http.StatusOK, w.Code)
	assert.ElementsMatch(t, []string{"1.0.0", "2.0.0"}, indexVersions(t, w.Body.Bytes())["widget"])
	assert.NotContains(t, w.Body.String(), "from-proxy", "the hosted 1.0.0 shadows the proxied one")
	assert.Equal(t, "helm-hosted,remote-a", w.Header().Get("X-Nexspence-Source"))
	assert.Equal(t, int32(1), a.hits.Load())
}

// A change of the group's proxy members takes effect on the next request.
func TestGroupHelmBuilt_MemberChangeRebuilds(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	b := newHelmUpstream(t, "beta", "2.0.0", "b")
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-a", a.URL), helmProxyRepo("remote-b", b.URL))
	assert.Len(t, g.versions(t), 2)

	g.group.FormatConfig = map[string]any{"member_names": []interface{}{"remote-a"}}
	require.NoError(t, g.repos.Update(t.Context(), g.group))
	assert.Equal(t, map[string][]string{"alpha": {"1.0.0"}}, g.versions(t))
}

// A member whose upstream fails keeps contributing its stored copy, and
// one that never had a catalog only drops out of the merge.
func TestGroupHelmBuilt_FailingMember(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	g := newBuiltHelmGroup(t, 100*time.Millisecond, helmProxyRepo("remote-a", a.URL), helmProxyRepo("remote-down", down.URL))

	w := get(g.r, "/repository/helm/index.yaml")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "remote-a", w.Header().Get("X-Nexspence-Source"))

	before := a.hits.Load()
	a.fail.Store(true)
	require.Eventually(t, func() bool { return a.hits.Load() > before }, 2*time.Second, 20*time.Millisecond,
		"a background rebuild asks the failing upstream")
	assert.Equal(t, map[string][]string{"alpha": {"1.0.0"}}, g.versions(t))
}

// With no member able to contribute the group reports why.
func TestGroupHelmBuilt_NoMemberAnswers(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-down", down.URL))

	w := get(g.r, "/repository/helm/index.yaml")
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), "remote-down")
}

// HEAD announces the length GET delivers.
func TestGroupHelmBuilt_HeadLength(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-a", a.URL))

	body := get(g.r, "/repository/helm/index.yaml").Body.Len()
	req := httptest.NewRequest(http.MethodHead, "/repository/helm/index.yaml", nil)
	w := httptest.NewRecorder()
	g.r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, fmt.Sprint(body), w.Header().Get("Content-Length"))
}

// A restarted node answers its first group request from the stored indexes at
// once, even when they are stale and an upstream hangs; the refresh follows in
// the background.
func TestGroupHelmBuilt_RestartAnswersFromStoredIndexes(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	g := newBuiltHelmGroup(t, 100*time.Millisecond, helmProxyRepo("remote-a", a.URL))
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])

	a.delay.Store(int64(time.Second))
	a.version.Store("1.1.0")
	time.Sleep(150 * time.Millisecond)
	g.restart(t)

	start := time.Now()
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])
	assert.Less(t, time.Since(start), 500*time.Millisecond, "the first request must not wait for the hanging upstream")
	assert.Eventually(t, func() bool { return g.alphaVersion() == "1.1.0" },
		5*time.Second, 50*time.Millisecond, "the background rebuild brings the index up to date")
}

// The group is rebuilt as often as its members are refreshed: members with a
// long metadata_max_age keep the group from re-asking upstream every
// helm.index_cache_ttl.
func TestGroupHelmBuilt_IntervalFollowsMembers(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	member := helmProxyRepo("remote-a", a.URL)
	member.ProxyConfig["metadata_max_age"] = 3600
	g := newBuiltHelmGroup(t, 50*time.Millisecond, member)

	for range 5 {
		assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])
		time.Sleep(60 * time.Millisecond)
	}
	assert.Equal(t, int32(1), a.hits.Load())
}

// An empty hosted member does not hide a proxied chart (#99).
func TestGroupHelmBuilt_EmptyHostedDoesNotHideProxy(t *testing.T) {
	a := newHelmUpstream(t, "redis", "1.0.0", "r")
	g := newBuiltHelmGroup(t, time.Minute, testutil.SimpleRepo("helm-hosted", "helm"), helmProxyRepo("remote-a", a.URL))

	w := get(g.r, "/repository/helm/index.yaml")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string][]string{"redis": {"1.0.0"}}, indexVersions(t, w.Body.Bytes()))
	assert.Equal(t, "helm-hosted,remote-a", w.Header().Get("X-Nexspence-Source"))
}

// A member whose upstream index cannot be parsed contributes nothing; the
// others are served.
func TestGroupHelmBuilt_MalformedMemberSkipped(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("entries: [unclosed"))
	}))
	t.Cleanup(bad.Close)
	g := newBuiltHelmGroup(t, time.Minute, helmProxyRepo("remote-bad", bad.URL), helmProxyRepo("remote-a", a.URL))

	w := get(g.r, "/repository/helm/index.yaml")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string][]string{"alpha": {"1.0.0"}}, indexVersions(t, w.Body.Bytes()))
	assert.Equal(t, "remote-a", w.Header().Get("X-Nexspence-Source"))
}

// A background rebuild reads the members again: a proxy pointed at another
// remote_url since the last group request is not fetched from the old one.
func TestGroupHelmBuilt_RebuildUsesCurrentMemberSettings(t *testing.T) {
	oldRemote := newHelmUpstream(t, "alpha", "1.0.0", "old")
	newRemote := newHelmUpstream(t, "beta", "2.0.0", "new")
	member := helmProxyRepo("remote-a", oldRemote.URL)
	g := newBuiltHelmGroup(t, 100*time.Millisecond, member)
	assert.Equal(t, map[string][]string{"alpha": {"1.0.0"}}, g.versions(t))

	moved := *member
	moved.ProxyConfig = map[string]any{"remote_url": newRemote.URL}
	require.NoError(t, g.repos.Update(t.Context(), &moved))
	require.Eventually(t, func() bool { return newRemote.hits.Load() > 0 }, 2*time.Second, 20*time.Millisecond,
		"the rebuild asks the new remote")
	before := oldRemote.hits.Load()
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, before, oldRemote.hits.Load(), "the old remote is not asked again")
}

// A deleted group stops being rebuilt.
func TestGroupHelmBuilt_DeletedGroupStopsRebuilding(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	g := newBuiltHelmGroup(t, 100*time.Millisecond, helmProxyRepo("remote-a", a.URL))
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])

	require.NoError(t, g.repos.Delete(t.Context(), "helm"))
	time.Sleep(300 * time.Millisecond)
	settled := a.hits.Load()
	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, settled, a.hits.Load(), "nothing rebuilds the deleted group's members")
}

// A restarted node's first group build takes a member's stored index even
// while a direct request is refreshing that member against a hanging upstream.
func TestGroupHelmBuilt_FirstBuildDoesNotWaitForAMemberRefresh(t *testing.T) {
	a := newHelmUpstream(t, "alpha", "1.0.0", "a")
	g := newBuiltHelmGroup(t, 100*time.Millisecond, helmProxyRepo("remote-a", a.URL))
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])

	a.delay.Store(int64(3 * time.Second))
	time.Sleep(150 * time.Millisecond)
	g.restart(t)
	before := a.hits.Load()
	go func() { _ = get(g.r, "/repository/remote-a/index.yaml") }()
	require.Eventually(t, func() bool { return a.hits.Load() > before }, 2*time.Second, 10*time.Millisecond,
		"the direct request starts a refresh")

	start := time.Now()
	assert.Equal(t, []string{"1.0.0"}, g.versions(t)["alpha"])
	assert.Less(t, time.Since(start), 2*time.Second, "the group must not wait for the member's refresh")
}

package repoproxy_test

import (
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
	"github.com/nexspence-oss/nexspence/internal/formats/base"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// changeRemote points repo at another remote.
func changeRemote(repo *domain.Repository, remote string) {
	repo.ProxyConfig["remote_url"] = remote
}

// Metadata fetched from a previous remote_url is fetched from the new remote
// at once and in full — not revalidated, which a 304 from the new remote
// would answer with the old remote's content (#887).
func TestServeGET_MetadataFromPreviousRemoteIsFetchedAgain(t *testing.T) {
	useUnguardedUpstream(t)
	_, oldSrv := newFakeUpstream("index-from-old")
	defer oldSrv.Close()
	newUp, newSrv := newFakeUpstream("index-from-new")
	defer newSrv.Close()
	newUp.set("index-from-new", true) // answers 304 to any conditional request

	repo := proxyRepo("movedproxy", oldSrv.URL)
	d, _, _ := newRevalDeps(repo)
	require.Equal(t, "index-from-old", revalGET(d, repo, "/index", time.Hour).Body.String())

	changeRemote(repo, newSrv.URL)
	w := revalGET(d, repo, "/index", time.Hour)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "index-from-new", w.Body.String(), "within its window, but from the previous remote")
	assert.Empty(t, newUp.lastIfModifiedSince, "the new remote is not asked about the old remote's copy")

	assert.Equal(t, "index-from-new", revalGET(d, repo, "/index", time.Hour).Body.String())
	assert.Equal(t, 1, newUp.count(), "the new copy is fresh again")
}

// Immutable content is kept across a remote_url change: a version is the same
// file on any mirror.
func TestServeGET_ImmutableSurvivesRemoteChange(t *testing.T) {
	useUnguardedUpstream(t)
	_, oldSrv := newFakeUpstream("artifact")
	defer oldSrv.Close()
	newUp, newSrv := newFakeUpstream("artifact")
	defer newSrv.Close()

	repo := proxyRepo("movedimm", oldSrv.URL)
	d, _, _ := newRevalDeps(repo)
	require.Equal(t, http.StatusOK, revalGET(d, repo, "/pkg/1.0/a.jar", 0).Code)

	changeRemote(repo, newSrv.URL)
	assert.Equal(t, "artifact", revalGET(d, repo, "/pkg/1.0/a.jar", 0).Body.String())
	assert.Zero(t, newUp.count())
}

// A document the new remote does not have is a miss, and the previous
// remote's copy is dropped: a later failure of the new remote does not bring
// it back. A failure on its own still serves the stored copy, as for any
// metadata.
func TestServeGET_PreviousRemoteCopyOnNewRemoteMissOrFailure(t *testing.T) {
	t.Run("miss then failure", func(t *testing.T) {
		var status atomic.Int32
		status.Store(http.StatusNotFound)
		d, repo, assets := movedProxy(t, "movedmiss", "/index", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(int(status.Load()))
		})
		assert.Equal(t, http.StatusNotFound, revalGET(d, repo, "/index", time.Hour).Code)
		_, err := assets.GetByPath(t.Context(), "movedmiss", "/index")
		assert.Error(t, err, "the previous remote's copy is dropped")

		status.Store(http.StatusBadGateway)
		w := revalGET(d, repo, "/index", time.Hour)
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.NotContains(t, w.Body.String(), "index-from-old")
	})
	t.Run("failure", func(t *testing.T) {
		d, repo, _ := movedProxy(t, "movedfail", "/index", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		})
		w := revalGET(d, repo, "/index", time.Hour)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "index-from-old", w.Body.String())
	})
}

func TestFromPreviousRemote(t *testing.T) {
	repo := proxyRepo("source", "https://user:secret@example.invalid/")
	assert.False(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{SourceRemote: "https://example.invalid"}),
		"credentials and a trailing slash name the same remote")
	assert.False(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{}), "no source recorded and no legacy remote: the current one")
	assert.False(t, repoproxy.FromPreviousRemote(repo, nil))

	changeRemote(repo, "https://other.invalid")
	assert.True(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{SourceRemote: "https://example.invalid"}))
	assert.False(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{SourceRemote: "https://other.invalid"}))

	// A copy from before sources were recorded came from the remote the
	// repository had then.
	repo.ProxyConfig[domain.LegacySourceRemoteKey] = "https://example.invalid/"
	assert.True(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{}))
	changeRemote(repo, "https://example.invalid")
	assert.False(t, repoproxy.FromPreviousRemote(repo, &domain.Asset{}))
}

// revalDo is revalGET with the method and group membership chosen.
func revalDo(d formats.Deps, repo *domain.Repository, method, path string, groupMember bool) (*httptest.ResponseRecorder, *gin.Context) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, path, nil)
	if groupMember {
		c.Set(formats.GroupMemberKey, true)
	}
	_ = repoproxy.ServeGET(c, d, repo, path, "", base.Coords{Name: "meta", Version: "metadata"}, "text/plain", time.Hour)
	return w, c
}

// movedProxy caches path from an old remote, then points the repository at a
// new remote answering with handler.
func movedProxy(t *testing.T, name, path string, handler http.HandlerFunc) (formats.Deps, *domain.Repository, *testutil.AssetRepo) {
	t.Helper()
	useUnguardedUpstream(t)
	_, oldSrv := newFakeUpstream("index-from-old")
	t.Cleanup(oldSrv.Close)
	newSrv := httptest.NewServer(handler)
	t.Cleanup(newSrv.Close)
	repo := proxyRepo(name, oldSrv.URL)
	d, assets, _ := newRevalDeps(repo)
	require.Equal(t, "index-from-old", revalGET(d, repo, path, time.Hour).Body.String())
	changeRemote(repo, newSrv.URL)
	return d, repo, assets
}

// Every status that says the current remote does not serve the document
// ends the previous remote's copy; a group member reads it as a miss.
func TestServeGET_PreviousRemoteCopyEndsOnEveryMissStatus(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			miss := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
			d, repo, _ := movedProxy(t, "missproxy", "/index", miss)
			w, _ := revalDo(d, repo, http.MethodGet, "/index", false)
			assert.Equal(t, status, w.Code)

			d, repo, _ = movedProxy(t, "missmember", "/index", miss)
			w, c := revalDo(d, repo, http.MethodGet, "/index", true)
			assert.Equal(t, http.StatusNotFound, w.Code, "a group member's miss")
			if status != http.StatusNotFound {
				got, _ := c.Get(formats.UpstreamFailureKey)
				assert.Equal(t, status, got)
			}
		})
	}
}

// Concurrent requests for a previous remote's copy all get the current
// remote's miss, whether they waited on one revalidation (see
// TestServeAfterRevalidation_RelaysTheOwnersMiss) or came after the copy was
// dropped.
func TestServeGET_PreviousRemoteMissReachesWaitingRequests(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})
	d, repo, _ := movedProxy(t, "missburst", "/index", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		<-gate
		w.WriteHeader(http.StatusNotFound)
	})
	var wg sync.WaitGroup
	codes := make([]int, 5)
	bodies := make([]string, 5)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, _ := revalDo(d, repo, http.MethodGet, "/index", false)
			codes[i], bodies[i] = w.Code, w.Body.String()
		}()
	}
	require.Eventually(t, func() bool { return hits.Load() >= 1 }, 2*time.Second, 5*time.Millisecond)
	close(gate)
	wg.Wait()
	for i := range codes {
		assert.Equal(t, http.StatusNotFound, codes[i])
		assert.NotContains(t, bodies[i], "index-from-old")
	}
}

// A HEAD is answered from the current remote too, not from the previous
// remote's copy.
func TestServeGET_HeadOnPreviousRemoteCopy(t *testing.T) {
	d, repo, _ := movedProxy(t, "movedhead", "/index", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	w, _ := revalDo(d, repo, http.MethodHead, "/index", false)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// A 304 to the unconditional request for the previous remote's copy confirms
// nothing: the copy is served stale and stays due.
func TestServeGET_BogusNotModifiedDoesNotConfirmPreviousRemoteCopy(t *testing.T) {
	var hits atomic.Int32
	d, repo, assets := movedProxy(t, "moved304", "/index", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotModified)
	})
	before, err := assets.GetByPath(t.Context(), "moved304", "/index")
	require.NoError(t, err)
	stamp := before.LastModified

	w, _ := revalDo(d, repo, http.MethodGet, "/index", false)
	assert.Equal(t, "index-from-old", w.Body.String())
	after, err := assets.GetByPath(t.Context(), "moved304", "/index")
	require.NoError(t, err)
	assert.Equal(t, stamp, after.LastModified, "not made current")
	_, _ = revalDo(d, repo, http.MethodGet, "/index", false)
	assert.Equal(t, int32(2), hits.Load(), "still due")
}

// A HEAD on the previous remote's copy is answered with the current remote's
// document, and stores it.
func TestServeGET_HeadOnPreviousRemoteCopyStoresTheNewOne(t *testing.T) {
	d, repo, assets := movedProxy(t, "movedhead200", "/index", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("index-from-new"))
	})
	w, _ := revalDo(d, repo, http.MethodHead, "/index", false)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Body.String())

	a, err := assets.GetByPath(t.Context(), "movedhead200", "/index")
	require.NoError(t, err)
	assert.False(t, repoproxy.FromPreviousRemote(repo, a), "the new remote's copy is stored")
	assert.Equal(t, "index-from-new", revalGET(d, repo, "/index", time.Hour).Body.String())
}

// A fill records the remote of the repository the request read, so one from
// the previous remote that finishes after remote_url changed is not taken for
// the new remote's copy, however long it took.
func TestServeGET_FillFromPreviousRemoteKeepsItsSource(t *testing.T) {
	useUnguardedUpstream(t)
	_, oldSrv := newFakeUpstream("index-from-old")
	defer oldSrv.Close()
	newUp, newSrv := newFakeUpstream("index-from-new")
	defer newSrv.Close()
	newUp.set("index-from-new", true)

	repo := proxyRepo("slowfill", newSrv.URL)
	d, _, _ := newRevalDeps(repo)
	asRead := *repo
	asRead.ProxyConfig = map[string]any{"remote_url": oldSrv.URL}
	require.Equal(t, "index-from-old", revalGET(d, &asRead, "/index", time.Hour).Body.String())

	assert.Equal(t, "index-from-new", revalGET(d, repo, "/index", time.Hour).Body.String())
	assert.Empty(t, newUp.lastIfModifiedSince)
}

// seedUntracked stores body at path as a copy from before sources were
// recorded: no source, and the repository's legacy remote its current one.
func seedUntracked(t *testing.T, d formats.Deps, assets *testutil.AssetRepo, repo *domain.Repository, path, body string, age time.Duration) {
	t.Helper()
	repo.ProxyConfig[domain.LegacySourceRemoteKey] = repo.ProxyConfig["remote_url"]
	key := base.BlobKey(repo.Name, path)
	require.NoError(t, d.BlobStore.Put(t.Context(), key, strings.NewReader(body), int64(len(body))))
	a := &domain.Asset{RepositoryID: repo.ID, Repository: repo.Name, Path: path, BlobKey: key, SizeBytes: int64(len(body))}
	require.NoError(t, assets.Create(t.Context(), a))
	a.LastModified = time.Now().Add(-age)
}

// A copy from before sources were recorded is revalidated whole once — an
// earlier version may have kept it from an even earlier remote — and is
// tracked from then on.
func TestServeGET_UntrackedCopyIsRevalidatedWholeOnce(t *testing.T) {
	useUnguardedUpstream(t)
	up, srv := newFakeUpstream("index-current")
	defer srv.Close()
	up.set("index-current", true) // answers 304 to any conditional request
	repo := proxyRepo("untracked", srv.URL)
	d, assets, _ := newRevalDeps(repo)
	seedUntracked(t, d, assets, repo, "/index", "index-stuck", time.Hour)

	assert.Equal(t, "index-current", revalGET(d, repo, "/index", time.Minute).Body.String())
	assert.Empty(t, up.lastIfModifiedSince, "asked for whole")
	a, err := assets.GetByPath(t.Context(), "untracked", "/index")
	require.NoError(t, err)
	assert.Equal(t, domain.ProxyRemote(repo), a.SourceRemote, "tracked from then on")

	makeStale(t, assets, "untracked", "/index")
	assert.Equal(t, "index-current", revalGET(d, repo, "/index", time.Minute).Body.String())
	assert.NotEmpty(t, up.lastIfModifiedSince, "a tracked copy is revalidated conditionally")
}

// An untracked copy is otherwise handled as any metadata: served from cache
// while fresh, kept through a miss and a failure, and a 304 to the
// unconditional request does not make it current.
func TestServeGET_UntrackedCopyKeepsTheUsualSafety(t *testing.T) {
	useUnguardedUpstream(t)
	var status atomic.Int32
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	repo := proxyRepo("untrackedsafe", srv.URL)
	d, assets, _ := newRevalDeps(repo)

	seedUntracked(t, d, assets, repo, "/fresh", "fresh-copy", 0)
	assert.Equal(t, "fresh-copy", revalGET(d, repo, "/fresh", time.Hour).Body.String())
	assert.Zero(t, hits.Load(), "a fresh untracked copy is served from cache")

	seedUntracked(t, d, assets, repo, "/index", "stored-copy", time.Hour)
	for _, s := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusBadGateway} {
		status.Store(int32(s))
		w := revalGET(d, repo, "/index", time.Minute)
		assert.Equal(t, http.StatusOK, w.Code, "status %d", s)
		assert.Equal(t, "stored-copy", w.Body.String(), "status %d", s)
	}

	status.Store(http.StatusNotModified)
	before, err := assets.GetByPath(t.Context(), "untrackedsafe", "/index")
	require.NoError(t, err)
	stamp := before.LastModified
	assert.Equal(t, "stored-copy", revalGET(d, repo, "/index", time.Minute).Body.String())
	after, err := assets.GetByPath(t.Context(), "untrackedsafe", "/index")
	require.NoError(t, err)
	assert.Equal(t, stamp, after.LastModified, "a 304 to an unconditional request confirms nothing")
}

// A refusal from the new remote (401, 403) is a miss for the request, but may
// pass — credentials, a rate limit, a WAF — so the previous remote's copy is
// kept; only a document the new remote does not have (404, 410) drops it.
func TestServeGET_RefusalKeepsThePreviousRemoteCopy(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusForbidden)
	d, repo, assets := movedProxy(t, "movedrefused", "/index", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
	})
	assert.Equal(t, http.StatusForbidden, revalGET(d, repo, "/index", time.Hour).Code)
	_, err := assets.GetByPath(t.Context(), "movedrefused", "/index")
	assert.NoError(t, err, "kept through a refusal")

	status.Store(http.StatusGone)
	assert.Equal(t, http.StatusGone, revalGET(d, repo, "/index", time.Hour).Code)
	_, err = assets.GetByPath(t.Context(), "movedrefused", "/index")
	assert.Error(t, err, "dropped when the new remote does not have it")
}

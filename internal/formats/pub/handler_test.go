package pub_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/pub"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

func init() { gin.SetMode(gin.TestMode) }

const baseURL = "http://nexspence.test"

type listing struct {
	Name   string `json:"name"`
	Latest struct {
		Version string `json:"version"`
	} `json:"latest"`
	Versions []struct {
		Version       string         `json:"version"`
		ArchiveURL    string         `json:"archive_url"`
		ArchiveSHA256 string         `json:"archive_sha256"`
		Pubspec       map[string]any `json:"pubspec"`
	} `json:"versions"`
}

func newHandler(repo *domain.Repository) *pub.Handler {
	return pub.New(formats.Deps{
		Repos:      testutil.NewRepoRepo(repo),
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
		BaseURL:    baseURL,
	})
}

// server mounts h as the router does, signed in as userID unless it is empty.
func server(h *pub.Handler, userID string) *gin.Engine {
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		h.ServeHTTP(c)
	})
	return r
}

func do(r *gin.Engine, method, url string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, url, nil))
	return w
}

func archive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func upload(t *testing.T, r *gin.Engine, repo string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "package.tar.gz")
	require.NoError(t, err)
	_, err = part.Write(body)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(http.MethodPost, "/repository/"+repo+"/api/packages/versions/newUpload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func publish(t *testing.T, r *gin.Engine, repo, name, version string) {
	t.Helper()
	w := upload(t, r, repo, archive(t, map[string]string{
		"pubspec.yaml": "name: " + name + "\nversion: " + version + "\n",
	}))
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
}

func getListing(t *testing.T, r *gin.Engine, url string) listing {
	t.Helper()
	w := do(r, http.MethodGet, url)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var l listing
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &l))
	return l
}

func TestPublishFlow(t *testing.T) {
	r := server(newHandler(testutil.SimpleRepo("pub-hosted", "pub")), "u1")

	w := do(r, http.MethodGet, "/repository/pub-hosted/api/packages/versions/new")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/vnd.pub.v2+json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"url":"`+baseURL+`/repository/pub-hosted/api/packages/versions/newUpload","fields":{}}`, w.Body.String())

	body := archive(t, map[string]string{
		"pubspec.yaml": "name: greet\nversion: 1.0.0\ndescription: Says hello\n",
		"lib/a.dart":   "",
	})
	w = upload(t, r, "pub-hosted", body)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	finish := baseURL + "/repository/pub-hosted/api/packages/versions/newUploadFinish"
	assert.Equal(t, finish, w.Header().Get("Location"))
	assert.Equal(t, http.StatusOK, do(r, http.MethodGet, "/repository/pub-hosted/api/packages/versions/newUploadFinish").Code)

	l := getListing(t, r, "/repository/pub-hosted/api/packages/greet")
	require.Len(t, l.Versions, 1)
	v := l.Versions[0]
	assert.Equal(t, baseURL+"/repository/pub-hosted/packages/greet/versions/1.0.0.tar.gz", v.ArchiveURL)
	assert.NotEmpty(t, v.ArchiveSHA256)
	assert.Equal(t, "Says hello", v.Pubspec["description"])

	w = do(r, http.MethodGet, "/repository/pub-hosted/packages/greet/versions/1.0.0.tar.gz")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, body, w.Body.Bytes())
	assert.Equal(t, http.StatusOK, do(r, http.MethodHead, "/repository/pub-hosted/packages/greet/versions/1.0.0.tar.gz").Code)
	assert.Equal(t, http.StatusOK, do(r, http.MethodGet, "/repository/pub-hosted/api/packages/greet/versions/1.0.0").Code)
	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-hosted/api/packages/greet/versions/9.0.0").Code)

	assert.Equal(t, http.StatusNoContent, do(r, http.MethodDelete, "/repository/pub-hosted/packages/greet/versions/1.0.0.tar.gz").Code)
	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-hosted/api/packages/greet").Code)
}

func TestListingOrderAndLatest(t *testing.T) {
	r := server(newHandler(testutil.SimpleRepo("pub-hosted", "pub")), "u1")
	for _, v := range []string{"1.10.0", "1.2.0", "2.0.0-dev.1", "1.10.0+1", "1.9.0"} {
		publish(t, r, "pub-hosted", "greet", v)
	}
	l := getListing(t, r, "/repository/pub-hosted/api/packages/greet")
	var got []string
	for _, v := range l.Versions {
		got = append(got, v.Version)
	}
	assert.Equal(t, []string{"1.2.0", "1.9.0", "1.10.0", "1.10.0+1", "2.0.0-dev.1"}, got)
	assert.Equal(t, "1.10.0+1", l.Latest.Version, "a pre-release is not latest while a release exists")
}

func TestPublishNeedsSignIn(t *testing.T) {
	r := server(newHandler(testutil.SimpleRepo("pub-hosted", "pub")), "")
	w := do(r, http.MethodGet, "/repository/pub-hosted/api/packages/versions/new")
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Header().Get("WWW-Authenticate"), `Bearer realm="pub", message=`)
	w = upload(t, r, "pub-hosted", archive(t, map[string]string{"pubspec.yaml": "name: a\nversion: 1.0.0\n"}))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestUploadRejectsBadArchives(t *testing.T) {
	r := server(newHandler(testutil.SimpleRepo("pub-hosted", "pub")), "u1")
	spec := func(s string) []byte { return archive(t, map[string]string{"pubspec.yaml": s}) }
	cases := map[string][]byte{
		"not gzip":     []byte("plain"),
		"no pubspec":   archive(t, map[string]string{"lib/pubspec.yaml": "name: a\nversion: 1.0.0\n"}),
		"bad yaml":     spec("name: [\n"),
		"path in name": spec("name: ../a\nversion: 1.0.0\n"),
		"bad version":  spec("name: a\nversion: 1.0/..\n"),
		"yaml alias":   spec("name: a\nversion: 1.0.0\nx: &x big\ny: [*x, *x]\n"),
		"non-JSON key": spec("name: a\nversion: 1.0.0\nx:\n  ? [1]\n  : 2\n"),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, http.StatusBadRequest, upload(t, r, "pub-hosted", body).Code)
		})
	}
}

func proxyRepo(upstream string) *domain.Repository {
	repo := testutil.SimpleRepo("pub-proxy", "pub")
	repo.Type = domain.TypeProxy
	repo.ProxyConfig = map[string]any{"remote_url": upstream}
	return repo
}

func TestProxyRewritesAndCaches(t *testing.T) {
	var upstreamURL string
	hits := map[string]int{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits[req.URL.Path]++
		switch req.URL.Path {
		case "/api/packages/http":
			entry := `{"version":"1.0.0","archive_url":"` + upstreamURL + `/elsewhere/http.tgz","archive_sha256":"ab","pubspec":{}}`
			w.Header().Set("Content-Type", "application/vnd.pub.v2+json")
			_, _ = w.Write([]byte(`{"name":"http","advisoriesUpdated":"2026-01-01","latest":` + entry + `,"versions":[` + entry + `]}`))
		case "/elsewhere/http.tgz":
			_, _ = w.Write([]byte("tarball"))
		default:
			http.NotFound(w, req)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL
	r := server(newHandler(proxyRepo(upstream.URL)), "")

	w := do(r, http.MethodGet, "/repository/pub-proxy/api/packages/http")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	want := baseURL + "/repository/pub-proxy/packages/http/versions/1.0.0.tar.gz"
	assert.NotContains(t, w.Body.String(), upstream.URL)
	assert.Contains(t, w.Body.String(), `"advisoriesUpdated"`, "unknown fields pass through")
	l := getListing(t, r, "/repository/pub-proxy/api/packages/http")
	assert.Equal(t, want, l.Versions[0].ArchiveURL)
	assert.Equal(t, "ab", l.Versions[0].ArchiveSHA256)

	// The archive comes from where the listing says, not from the same path.
	for range 2 {
		w = do(r, http.MethodGet, "/repository/pub-proxy/packages/http/versions/1.0.0.tar.gz")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "tarball", w.Body.String())
	}
	assert.Equal(t, 1, hits["/elsewhere/http.tgz"])

	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-proxy/api/packages/nope").Code)
	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-proxy/api/packages/versions/new").Code)
	assert.NotEqual(t, http.StatusNoContent, upload(t, r, "pub-proxy", []byte("x")).Code)
}

func TestGroupMergesListings(t *testing.T) {
	h := newHandler(testutil.SimpleRepo("pub-hosted", "pub"))
	source, ok := h.GroupIndexSourcePath("/api/packages/greet")
	require.True(t, ok)
	assert.Equal(t, "/api/packages/greet", source)
	_, ok = h.GroupIndexSourcePath("/api/packages/versions/new")
	assert.False(t, ok)

	first := []byte(`{"name":"greet","versions":[{"version":"1.0.0","archive_url":"first"}]}`)
	advised := []byte(`{"name":"greet","advisoriesUpdated":"2026-01-01","versions":[{"version":"1.0.0"}]}`)
	withFields, _, err := h.MergeGroupIndex("g", source, []formats.GroupIndexPart{{Body: first}, {Body: advised}})
	require.NoError(t, err)
	assert.Contains(t, string(withFields), `"advisoriesUpdated":"2026-01-01"`)
	second := []byte(`{"name":"greet","versions":[{"version":"1.0.0","archive_url":"second"},{"version":"0.9.0"}]}`)
	body, ct, err := h.MergeGroupIndex("g", source, []formats.GroupIndexPart{{Body: first}, {Body: second}})
	require.NoError(t, err)
	assert.Equal(t, "application/vnd.pub.v2+json", ct)
	var l listing
	require.NoError(t, json.Unmarshal(body, &l))
	require.Len(t, l.Versions, 2)
	assert.Equal(t, "0.9.0", l.Versions[0].Version)
	assert.Equal(t, "first", l.Versions[1].ArchiveURL, "the first member wins a version")
	assert.Equal(t, "1.0.0", l.Latest.Version)

	assert.True(t, h.GroupIndexClaimsName(source, first))
	assert.False(t, h.GroupIndexClaimsName(source, []byte(`{}`)))
}

// A member answering a group names the group, so downloads come back through it.
func TestGroupMemberNamesTheGroup(t *testing.T) {
	h := newHandler(testutil.SimpleRepo("pub-hosted", "pub"))
	publish(t, server(h, "u1"), "pub-hosted", "greet", "1.0.0")

	member := gin.New()
	member.Any("/repository/:repoName/*path", func(c *gin.Context) {
		c.Set(formats.GroupMemberKey, true)
		c.Set(formats.GroupRepoKey, "pub-group")
		h.ServeHTTP(c)
	})
	l := getListing(t, member, "/repository/pub-hosted/api/packages/greet")
	assert.Equal(t, baseURL+"/repository/pub-group/packages/greet/versions/1.0.0.tar.gz", l.Versions[0].ArchiveURL)
	assert.Equal(t, http.StatusNotFound, do(member, http.MethodGet, "/repository/pub-hosted/api/packages/versions/new").Code)
}

func TestProxySingleVersionAndAdvisories(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/packages/http/versions/1.0.0":
			_, _ = w.Write([]byte(`{"version":"1.0.0","archive_url":"https://elsewhere.test/a.tgz"}`))
		case "/api/packages/http/advisories":
			_, _ = w.Write([]byte(`{"advisories":[]}`))
		case "/packages/old/versions/1.0.0.tar.gz":
			_, _ = w.Write([]byte("conventional"))
		default:
			http.NotFound(w, req)
		}
	}))
	defer upstream.Close()
	r := server(newHandler(proxyRepo(upstream.URL)), "")

	w := do(r, http.MethodGet, "/repository/pub-proxy/api/packages/http/versions/1.0.0")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), baseURL+"/repository/pub-proxy/packages/http/versions/1.0.0.tar.gz")

	w = do(r, http.MethodGet, "/repository/pub-proxy/api/packages/http/advisories")
	assert.JSONEq(t, `{"advisories":[]}`, w.Body.String())

	// Without a listing to say otherwise, the conventional path is tried.
	w = do(r, http.MethodGet, "/repository/pub-proxy/packages/old/versions/1.0.0.tar.gz")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "conventional", w.Body.String())

	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-proxy/nothing").Code)
}

func TestUnknownRequests(t *testing.T) {
	r := server(newHandler(testutil.SimpleRepo("pub-hosted", "pub")), "u1")
	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-hosted/nothing").Code)
	assert.Equal(t, http.StatusMethodNotAllowed, do(r, http.MethodPut, "/repository/pub-hosted/nothing").Code)
	// Deleting is idempotent, as in the other formats.
	assert.Equal(t, http.StatusNoContent, do(r, http.MethodDelete, "/repository/pub-hosted/packages/a/versions/1.0.0.tar.gz").Code)
	assert.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/repository/pub-hosted/packages/a/versions/1.0.0.tar.gz").Code)
}

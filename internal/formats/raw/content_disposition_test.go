package raw_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/raw"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

func putRawAsset(t *testing.T, router *gin.Engine, repo, filePath, contentType, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/repository/"+repo+"/"+filePath, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = int64(len(body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
}

func TestRawHandler_DownloadHTML_SetsAttachmentDisposition(t *testing.T) {
	repo := testutil.SimpleRepo("raw-html", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-html", "docs/index.html", "text/html", "<html><script>alert(1)</script></html>")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-html/docs/index.html", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "text/html", w.Header().Get("Content-Type"))
	assert.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
	assert.Contains(t, w.Header().Get("Content-Disposition"), `filename="index.html"`)
}

func TestRawHandler_DownloadSVG_SetsAttachmentDisposition(t *testing.T) {
	repo := testutil.SimpleRepo("raw-svg", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-svg", "art/logo.svg", "image/svg+xml", "<svg xmlns=\"http://www.w3.org/2000/svg\"/>")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-svg/art/logo.svg", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
	assert.Contains(t, w.Header().Get("Content-Disposition"), `filename="logo.svg"`)
}

func TestRawHandler_DownloadXHTML_SetsAttachmentDisposition(t *testing.T) {
	repo := testutil.SimpleRepo("raw-xhtml", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-xhtml", "legacy.xhtml", "application/xhtml+xml", "<html xmlns=\"http://www.w3.org/1999/xhtml\"/>")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-xhtml/legacy.xhtml", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
}

func TestRawHandler_DownloadSafeContentType_KeepsRendering(t *testing.T) {
	repo := testutil.SimpleRepo("raw-safe", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-safe", "notes.txt", "text/plain", "plain text")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-safe/notes.txt", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Content-Disposition"))
}

func TestRawHandler_HeadHTML_SetsAttachmentDisposition(t *testing.T) {
	repo := testutil.SimpleRepo("raw-head-html", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-head-html", "index.html", "text/html", "<html></html>")

	req := httptest.NewRequest(http.MethodHead, "/repository/raw-head-html/index.html", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
}

func TestRawHandler_TextHTMLWithParams_SetsAttachmentDisposition(t *testing.T) {
	repo := testutil.SimpleRepo("raw-params", "raw")
	router, _ := setupRouter(repo)

	putRawAsset(t, router, "raw-params", "page.html", "text/html; charset=utf-8", "<html></html>")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-params/page.html", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
}

// The header value is built by concatenation, so the filename inside it is
// attacker-controlled bytes: a quote ends the quoted-string early and a
// backslash escapes the next character. Both are replaced, and the value the
// browser receives is well-formed.
func TestRawHandler_DownloadHTML_EscapesQuotesAndBackslashesInFilename(t *testing.T) {
	repo := testutil.SimpleRepo("raw-escaped-name", "raw")
	router, _ := setupRouter(repo)

	// The path travels percent-encoded, as a browser sends it; the server
	// decodes it, so the stored name holds a literal quote and backslash.
	putRawAsset(t, router, "raw-escaped-name", "a%22b%5Cc.txt", "text/html", "<html></html>")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-escaped-name/a%22b%5Cc.txt", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, `attachment; filename="a_b_c.txt"`, w.Header().Get("Content-Disposition"))
}

// The upstream of a proxy repository is served on the app origin too, so it
// gets the same layer a hosted asset gets: an upstream HTML document downloads
// instead of rendering.
func TestRawProxy_DownloadHTML_SetsAttachmentDisposition(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
	}))
	defer upstream.Close()

	r := setupProxy(proxyRepo("raw-proxy-html", upstream.URL+"/dist"))

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-proxy-html/page.html", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, `attachment; filename="page.html"`, w.Header().Get("Content-Disposition"))
}

// A file that cannot render as a document keeps being served as it was: the
// disposition is scoped to the types that can.
func TestRawProxy_PlainFile_KeepsRendering(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("plain text"))
	}))
	defer upstream.Close()

	r := setupProxy(proxyRepo("raw-proxy-plain", upstream.URL+"/dist"))

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-proxy-plain/notes.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Content-Disposition"))
}

// An asset whose content type was never recorded — an import copies the
// upstream's type verbatim, and that can be blank — is still served with an
// explicit type: a response without one is sniffed by the browser, and
// nosniff does not apply to an absent type.
func TestRawHandler_BlankStoredContentType_ServesOctetStream(t *testing.T) {
	repo := testutil.SimpleRepo("raw-no-type", "raw")
	router := setupRouterWithAsset(t, repo, &domain.Asset{
		ID:          "a-no-type",
		Repository:  "raw-no-type",
		Path:        "/payload.bin",
		BlobKey:     "bk-no-type",
		SizeBytes:   5,
		ContentType: "",
	}, "bytes")

	req := httptest.NewRequest(http.MethodGet, "/repository/raw-no-type/payload.bin", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
}

// setupRouterWithAsset mounts the raw handler for a repository whose asset
// repository already holds the given asset — the way an imported asset
// arrives, with the upstream's own content type recorded verbatim.
func setupRouterWithAsset(t *testing.T, repo *domain.Repository, asset *domain.Asset, body string) *gin.Engine {
	t.Helper()
	repos := testutil.NewRepoRepo(repo)
	blobs := testutil.NewBlobStoreRepo()
	comps := testutil.NewComponentRepo()
	assets := testutil.NewAssetRepo()
	blobStore := testutil.NewBlobStore()

	assets.SeedAsset(asset)
	require.NoError(t, blobStore.PutBytes(context.Background(), asset.BlobKey, []byte(body)))

	d := formats.Deps{
		Repos:      repos,
		Blobs:      blobs,
		Components: comps,
		Assets:     assets,
		BlobStore:  blobStore,
		BaseURL:    "http://localhost:8080",
	}
	h := raw.New(d)
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		h.ServeHTTP(c)
	})
	return r
}

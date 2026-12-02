package raw_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

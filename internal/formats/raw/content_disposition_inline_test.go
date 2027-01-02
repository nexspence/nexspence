package raw_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

func TestRawHandler_InlineRepository_RendersActiveDocuments(t *testing.T) {
	repo := testutil.SimpleRepo("raw-inline", "raw")
	repo.FormatConfig = map[string]any{domain.ContentDispositionKey: domain.ContentDispositionInline}
	router, _ := setupRouter(repo)

	for file, contentType := range map[string]string{
		"page.html":    "text/html; charset=utf-8",
		"legacy.xhtml": "application/xhtml+xml",
		"logo.svg":     "image/svg+xml",
	} {
		putRawAsset(t, router, "raw-inline", file, contentType, "<x/>")
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(method, "/repository/raw-inline/"+file, nil))

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, contentType, w.Header().Get("Content-Type"))
			assert.Empty(t, w.Header().Get("Content-Disposition"), "%s %s", method, file)
		}
	}
}

func TestRawProxy_InlineRepository_RendersUpstreamHTML(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html></html>"))
	}))
	defer upstream.Close()

	repo := proxyRepo("raw-proxy-inline", upstream.URL)
	repo.FormatConfig = map[string]any{domain.ContentDispositionKey: domain.ContentDispositionInline}
	r := setupProxy(repo)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repository/raw-proxy-inline/page.html", nil))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Content-Disposition"))
}

package helm_test

// Helm 3 resolves an index.yaml `urls:` entry in two ways:
//
//   - repo.ResolveReferenceURL (a URL reference) when the repository is not
//     registered on the client;
//   - normalizeURL in pkg/downloader/manager.go, path.Join onto the repository
//     URL, when it was added with `helm repo add`.
//
// A chart URL must land on the same file under both. A root-relative
// "/repository/<repo>/x.tgz" does not: path.Join doubles the repository path.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/helm"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// helm3Resolutions returns the request path each Helm 3 strategy derives from
// entry for the repository at repoURLPath.
func helm3Resolutions(t *testing.T, repoURLPath, entry string) (reference, joined string) {
	t.Helper()
	ref, err := url.Parse(entry)
	require.NoError(t, err)
	require.False(t, ref.IsAbs(), "entry %q must not carry a scheme", entry)

	base := &url.URL{Path: repoURLPath + "/"}
	reference = base.ResolveReference(ref).Path
	joined = path.Join(repoURLPath, entry)
	return reference, joined
}

func onlyChartURL(t *testing.T, r *gin.Engine, repoName string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/repository/"+repoName+"/index.yaml", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var index struct {
		Entries map[string][]struct {
			URLs []string `yaml:"urls"`
		} `yaml:"entries"`
	}
	require.NoError(t, yaml.Unmarshal(w.Body.Bytes(), &index))
	require.Len(t, index.Entries, 1)
	for _, versions := range index.Entries {
		require.Len(t, versions, 1)
		require.Len(t, versions[0].URLs, 1)
		return versions[0].URLs[0]
	}
	return ""
}

func TestHelm_HostedChartURL_SameUnderBothHelm3Resolutions(t *testing.T) {
	repo := testutil.SimpleRepo("helm-h3-hosted", "helm")
	r := setup(repo)
	require.Equal(t, http.StatusCreated,
		uploadMultipart(r, "helm-h3-hosted", "widget-1.2.3.tgz", "widget-bytes"))

	entry := onlyChartURL(t, r, "helm-h3-hosted")
	reference, joined := helm3Resolutions(t, "/repository/helm-h3-hosted", entry)
	assert.Equal(t, "/repository/helm-h3-hosted/widget-1.2.3.tgz", reference)
	assert.Equal(t, reference, joined, "helm repo add + dependency build must fetch the same file")

	req := httptest.NewRequest(http.MethodGet, joined, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "widget-bytes", w.Body.String())
}

func TestHelm_ProxyChartURL_SameUnderBothHelm3Resolutions(t *testing.T) {
	upstream := nestedUpstream(t, "charts/ingress-nginx-4.11.2.tgz",
		"/charts/ingress-nginx-4.11.2.tgz", "nested-chart-bytes")
	defer upstream.Close()
	r, _ := setupProxy(t, "helm-h3-proxy", upstream.URL)

	entry := onlyChartURL(t, r, "helm-h3-proxy")
	reference, joined := helm3Resolutions(t, "/repository/helm-h3-proxy", entry)
	assert.Equal(t, "/repository/helm-h3-proxy/charts/ingress-nginx-4.11.2.tgz", reference)
	assert.Equal(t, reference, joined, "helm repo add + dependency build must fetch the same file")

	req := httptest.NewRequest(http.MethodGet, joined, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "nested-chart-bytes", w.Body.String())
}

// A repository-relative member entry resolves against the group URL as is.
func TestHelm_MergeGroupIndex_KeepsRepoRelativeURLs(t *testing.T) {
	h := helm.New(formats.Deps{})
	member := []byte(`
apiVersion: v1
entries:
  widget:
    - name: widget
      version: 1.2.3
      urls:
        - charts/widget-1.2.3.tgz
`)
	body, _, err := h.MergeGroupIndex("helm", "/index.yaml", []formats.GroupIndexPart{
		{Member: "helm-remote", Body: member},
	})
	require.NoError(t, err)

	var doc struct {
		Entries map[string][]struct {
			URLs []string `yaml:"urls"`
		} `yaml:"entries"`
	}
	require.NoError(t, yaml.Unmarshal(body, &doc))
	require.Len(t, doc.Entries["widget"], 1)
	entry := doc.Entries["widget"][0].URLs[0]
	assert.Equal(t, "charts/widget-1.2.3.tgz", entry)

	reference, joined := helm3Resolutions(t, "/repository/helm", entry)
	assert.Equal(t, "/repository/helm/charts/widget-1.2.3.tgz", reference)
	assert.Equal(t, reference, joined)
}

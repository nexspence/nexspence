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

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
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

// A repository-relative member entry resolves against the group URL as is,
// under both Helm 3 strategies.
func TestHelm_GroupChartURL_SameUnderBothHelm3Resolutions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  widget:\n    - name: widget\n      version: 1.2.3\n      urls:\n        - charts/widget-1.2.3.tgz\n"))
	}))
	t.Cleanup(upstream.Close)

	proxy := &domain.Repository{ID: "helm-remote", Name: "helm-remote", Format: "helm", Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": upstream.URL}}
	grp := &domain.Repository{ID: "repo-helm", Name: "helm", Format: "helm", Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": []interface{}{"helm-remote"}}}
	repos := testutil.NewRepoRepo(proxy, grp)
	d := formats.Deps{
		Repos:      repos,
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
	}
	h := helm.New(d)
	t.Cleanup(h.Close)
	g := group.New(d, map[string]formats.FormatHandler{"helm": h})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		if c.Param("repoName") == "helm" {
			g.ServeHTTP(c)
			return
		}
		h.ServeHTTP(c)
	})

	entry := onlyChartURL(t, r, "helm")
	assert.Equal(t, "charts/widget-1.2.3.tgz", entry)
	reference, joined := helm3Resolutions(t, "/repository/helm", entry)
	assert.Equal(t, "/repository/helm/charts/widget-1.2.3.tgz", reference)
	assert.Equal(t, reference, joined)
}

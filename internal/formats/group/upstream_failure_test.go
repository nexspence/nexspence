package group_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
	"github.com/nexspence-oss/nexspence/internal/formats/maven"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A group of two mirrors, one of which refuses the request, must still serve
// what the other one holds: a member that could not answer must not decide
// what the group serves (#847).

// refusingUpstream answers every request with the given status.
func refusingUpstream(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("refused"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// mavenProxyMember is a maven proxy member pointing at an upstream.
func mavenProxyMember(name, remote string) *domain.Repository {
	return &domain.Repository{
		ID: name, Name: name, Format: "maven2", Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": remote},
	}
}

// mavenGroupOf builds a maven group whose members are the given repositories.
func mavenGroupOf(t *testing.T, groupName string, members ...*domain.Repository) *gin.Engine {
	t.Helper()
	names := make([]any, 0, len(members))
	for _, m := range members {
		names = append(names, m.Name)
	}
	g := &domain.Repository{
		ID: "grp-" + groupName, Name: groupName, Format: "maven2",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": names},
	}
	repoRepo := testutil.NewRepoRepo(append(members, g)...)
	d := formats.Deps{
		Repos: repoRepo, Blobs: testutil.NewBlobStoreRepo(), Components: testutil.NewComponentRepo(),
		Assets: testutil.NewAssetRepo(), BlobStore: testutil.NewBlobStore(),
		BaseURL: "http://localhost:8080", RoutingRules: testutil.NewRoutingRuleRepo(),
	}
	mavenH := maven.New(d)
	groupH := group.New(d, map[string]formats.FormatHandler{"maven2": mavenH})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := repoRepo.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		mavenH.ServeHTTP(c)
	})
	return r
}

func TestGroup_UpstreamRefusalDoesNotDecideWhatTheGroupServes(t *testing.T) {
	refusing := refusingUpstream(t, http.StatusUnauthorized)
	srv, _ := countingUpstream(t, "PUBLIC")
	r := mavenGroupOf(t, "grp",
		mavenProxyMember("broken", refusing.URL),
		mavenProxyMember("healthy", srv.URL),
	)

	w := doReq(r, http.MethodGet, "/repository/grp/com/acme/lib/1.0/lib-1.0.jar", "")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "PUBLIC", w.Body.String())
	assert.Equal(t, "healthy", w.Header().Get("X-Nexspence-Source"))
}

func TestGroup_UpstreamNotImplementedDoesNotDecideWhatTheGroupServes(t *testing.T) {
	notImpl := refusingUpstream(t, http.StatusNotImplemented)
	srv, _ := countingUpstream(t, "PUBLIC")
	r := mavenGroupOf(t, "grp",
		mavenProxyMember("broken", notImpl.URL),
		mavenProxyMember("healthy", srv.URL),
	)

	w := doReq(r, http.MethodGet, "/repository/grp/com/acme/lib/1.0/lib-1.0.jar", "")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "PUBLIC", w.Body.String())
}

func TestGroup_UpstreamFailureIsReportedWhenNoMemberCanServe(t *testing.T) {
	refusing := refusingUpstream(t, http.StatusUnauthorized)
	notImpl := refusingUpstream(t, http.StatusNotImplemented)
	r := mavenGroupOf(t, "grp",
		mavenProxyMember("broken", refusing.URL),
		mavenProxyMember("absent", notImpl.URL),
	)

	w := doReq(r, http.MethodGet, "/repository/grp/com/acme/lib/1.0/lib-1.0.jar", "")
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), "broken")
	assert.Contains(t, w.Body.String(), "401")
}

// A mirror that answers 404 is a miss the group understands. A mirror that
// refuses is a member that could not answer — and the fact that it refused is
// what the group reports when nothing else could serve the path.
func TestGroup_UpstreamNotFoundIsStillAPlainMiss(t *testing.T) {
	absent := refusingUpstream(t, http.StatusNotFound)
	r := mavenGroupOf(t, "grp", mavenProxyMember("absent", absent.URL))

	w := doReq(r, http.MethodGet, "/repository/grp/com/acme/lib/1.0/lib-1.0.jar", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.NotContains(t, w.Body.String(), "upstream")
}

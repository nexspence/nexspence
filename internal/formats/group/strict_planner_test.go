package group_test

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A format that is strict AND plans its index fetches is the contract for two
// branches of the group layer that no format in the tree reaches any more: apt
// was the only planner and the only format with source variants, and it merges
// around a member that could not answer since the fail-open change (#848). The
// rules those branches encode are the ones a future strict planner would rely
// on, so they are exercised here instead of being left to rot.

// strictFmt is a fake format handler: a member serves "/meta" (the metadata a
// planner reads) and "/index", and the merger concatenates the parts.
type strictFmt struct {
	deps formats.Deps
}

func (f *strictFmt) Name() string { return "strictfmt" }

func (f *strictFmt) ServeHTTP(c *gin.Context) {
	repo, _ := f.deps.Repos.Get(c.Request.Context(), c.Param("repoName"))
	p := path.Clean("/" + strings.TrimPrefix(c.Param("path"), "/"))
	if repo == nil {
		c.Status(http.StatusNotFound)
		return
	}
	switch p {
	case "/meta":
		c.String(http.StatusOK, "metadata of "+repo.Name)
	case "/index":
		code := http.StatusNotFound
		if v, ok := repo.FormatConfig["index_status"].(int); ok {
			code = v
		}
		if v, ok := repo.FormatConfig["upstream_status"].(int); ok {
			// A proxy that maps an upstream error to its own miss keeps the
			// upstream's status on the context, so the group can tell an
			// upstream outage from an index that is simply absent.
			c.Set(formats.UpstreamFailureKey, v)
		}
		c.Status(code)
	case "/index.gz":
		body, _ := repo.FormatConfig["gz_body"].(string)
		if body == "" {
			c.Status(http.StatusNotFound)
			return
		}
		c.String(http.StatusOK, body)
	default:
		c.Status(http.StatusNotFound)
	}
}

func (f *strictFmt) GroupIndexSourcePath(p string) (string, bool) {
	if p == "/index" {
		return p, true
	}
	return "", false
}

func (f *strictFmt) MergeGroupIndex(_, _ string, parts []formats.GroupIndexPart) ([]byte, string, error) {
	var sb strings.Builder
	for _, p := range parts {
		fmt.Fprintf(&sb, "%s=%s;", p.Member, p.Body)
	}
	return []byte(sb.String()), "text/merged", nil
}

// GroupIndexMemberFailureIsFatal implements formats.GroupIndexStrictMerger: a
// member that could not answer fails the whole group.
func (f *strictFmt) GroupIndexMemberFailureIsFatal(string, int) bool { return true }

// GroupIndexDiscoveryPath implements formats.GroupIndexPlanner: the group asks
// the members for metadata before it asks them for the index.
func (f *strictFmt) GroupIndexDiscoveryPath(source string) (string, bool) {
	if source == "/index" {
		return "/meta", true
	}
	return "", false
}

func (f *strictFmt) GroupIndexMemberPlan(metadata []formats.GroupIndexPart) formats.GroupIndexMemberPlan {
	present := map[string]bool{}
	for _, m := range metadata {
		present[m.Member] = true
	}
	return func(member, source string) ([]string, bool, error) {
		if !present[member] {
			// A member the group could not read the metadata of publishes
			// nothing it has announced.
			return nil, true, nil
		}
		return f.GroupIndexMemberPaths(source), true, nil
	}
}

// GroupIndexMemberPaths implements formats.GroupIndexSourceVariants: a proxy
// member may publish the index in another encoding.
func (f *strictFmt) GroupIndexMemberPaths(source string) []string {
	return []string{source, source + ".gz"}
}

// DecodeGroupIndexMember implements formats.GroupIndexSourceVariants.
func (f *strictFmt) DecodeGroupIndexMember(p string, body []byte) ([]byte, error) {
	if strings.HasSuffix(p, ".gz") {
		return nil, errors.New("not a gzip stream")
	}
	return body, nil
}

func strictGroupEngine(t *testing.T, groupName string, members ...*domain.Repository) *gin.Engine {
	t.Helper()
	names := make([]any, 0, len(members))
	for _, m := range members {
		names = append(names, m.Name)
	}
	g := &domain.Repository{
		ID: "grp-" + groupName, Name: groupName, Format: "strictfmt",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": names},
	}
	repos := testutil.NewRepoRepo(append(members, g)...)
	d := formats.Deps{
		Repos: repos, Blobs: testutil.NewBlobStoreRepo(), Components: testutil.NewComponentRepo(),
		Assets: testutil.NewAssetRepo(), BlobStore: testutil.NewBlobStore(),
		BaseURL: "http://localhost:8080",
	}
	h := &strictFmt{deps: d}
	groupH := group.New(d, map[string]formats.FormatHandler{"strictfmt": h})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := repos.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		h.ServeHTTP(c)
	})
	return r
}

// A proxy that maps its upstream's failure to its own miss must not look like
// an absent index to a format that plans its fetches: the group says what the
// upstream answered instead of claiming the index does not exist.
func TestGroupMerge_StrictPlannerReportsAMaskedUpstreamFailure(t *testing.T) {
	member := &domain.Repository{
		ID: "sp1", Name: "sp1", Format: "strictfmt", Type: domain.TypeProxy, Online: true,
		FormatConfig: map[string]any{
			"index_status": http.StatusNotFound, "upstream_status": http.StatusServiceUnavailable,
		},
	}
	r := strictGroupEngine(t, "spg1", member)

	w := get(r, "/repository/spg1/index")
	assert.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "503", "the answer must name the upstream's status")
}

// A member whose index body the group cannot use is a member that could not
// serve: a strict format fails the group rather than merging around it.
func TestGroupMerge_StrictFormatFailsOnAnUndecodableMemberIndex(t *testing.T) {
	member := &domain.Repository{
		ID: "sp2", Name: "sp2", Format: "strictfmt", Type: domain.TypeProxy, Online: true,
		FormatConfig: map[string]any{"gz_body": "not a gzip stream"},
	}
	r := strictGroupEngine(t, "spg2", member)

	w := get(r, "/repository/spg2/index")
	assert.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "invalid or truncated member index",
		"the group must say that the member's index could not be read")
}

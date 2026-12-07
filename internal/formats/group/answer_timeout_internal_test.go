package group

// A member whose upstream never answers must not hold the group: the group
// gives up on it, asks the next member, and — when nothing else can serve the
// path — says what happened instead of claiming the artifact does not exist
// (#847).

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// memberHandler answers for the members of a group: the ones named in silent
// never answer at all, the others serve a body.
type memberHandler struct{ silent map[string]bool }

func (h *memberHandler) Name() string { return "raw" }

func (h *memberHandler) ServeHTTP(c *gin.Context) {
	if h.silent[c.Param("repoName")] {
		<-c.Request.Context().Done()
		return
	}
	c.Data(http.StatusOK, "text/plain", []byte("SERVED"))
}

// GroupIndexSourcePath makes the handler a merger, so the index path of the
// group layer can be exercised here too. A path that is not an index keeps
// the artifact fan-out the other tests in this file cover.
func (h *memberHandler) GroupIndexSourcePath(p string) (string, bool) {
	if p == "/index" {
		return p, true
	}
	return "", false
}

func (h *memberHandler) MergeGroupIndex(_, _ string, parts []formats.GroupIndexPart) ([]byte, string, error) {
	var merged []byte
	for _, part := range parts {
		merged = append(merged, part.Body...)
	}
	return merged, "text/plain", nil
}

func groupWithMembers(t *testing.T, groupName string, silent map[string]bool, members ...string) *gin.Engine {
	t.Helper()
	names := make([]any, 0, len(members))
	repos := make([]*domain.Repository, 0, len(members)+1)
	for _, m := range members {
		names = append(names, m)
		repos = append(repos, &domain.Repository{
			ID: m, Name: m, Format: "raw", Type: domain.TypeProxy, Online: true,
		})
	}
	g := &domain.Repository{
		ID: "grp-" + groupName, Name: groupName, Format: "raw",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": names},
	}
	repos = append(repos, g)

	d := formats.Deps{
		Repos: testutil.NewRepoRepo(repos...), RoutingRules: testutil.NewRoutingRuleRepo(),
	}
	handler := &memberHandler{silent: silent}
	groupH := New(d, map[string]formats.FormatHandler{"raw": handler})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := d.Repos.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		handler.ServeHTTP(c)
	})
	return r
}

func shortAnswerTimeout(t *testing.T) {
	t.Helper()
	orig := memberAnswerTimeout
	memberAnswerTimeout = 50 * time.Millisecond
	t.Cleanup(func() { memberAnswerTimeout = orig })
}

func TestGroup_MemberThatNeverAnswersDoesNotHoldTheGroup(t *testing.T) {
	shortAnswerTimeout(t)
	r := groupWithMembers(t, "grp", map[string]bool{"silent": true}, "silent", "healthy")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/repository/grp/file.txt", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "SERVED", w.Body.String())
	assert.Equal(t, "healthy", w.Header().Get("X-Nexspence-Source"))
}

func TestGroup_MemberThatNeverAnswersIsReportedWhenNothingElseServes(t *testing.T) {
	shortAnswerTimeout(t)
	r := groupWithMembers(t, "grp", map[string]bool{"silent": true}, "silent")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/repository/grp/file.txt", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), "silent")
	assert.Contains(t, w.Body.String(), "did not answer")
}

// The index path answers the same way: a member that never answers is a
// member that could not serve, and a group with no other member to serve the
// index must say what happened instead of claiming the index does not exist.
func TestGroup_IndexMemberThatNeverAnswersIsReportedWhenNothingElseServes(t *testing.T) {
	shortAnswerTimeout(t)
	r := groupWithMembers(t, "grp", map[string]bool{"silent": true}, "silent")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/repository/grp/index", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), "silent")
	assert.Contains(t, w.Body.String(), "did not answer")
}

// A member that never answers does not decide what the group serves, index
// or artifact.
func TestGroup_IndexMemberThatNeverAnswersDoesNotHoldTheGroup(t *testing.T) {
	shortAnswerTimeout(t)
	r := groupWithMembers(t, "grp", map[string]bool{"silent": true}, "silent", "healthy")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/repository/grp/index", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "SERVED", w.Body.String())
}

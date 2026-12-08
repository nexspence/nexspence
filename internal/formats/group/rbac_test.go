package group_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
	"github.com/nexspence-oss/nexspence/internal/formats/raw"
	"github.com/nexspence-oss/nexspence/internal/repository"
	"github.com/nexspence-oss/nexspence/internal/service"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// rbacStub is the repository.RBACRepo the real RBACService is driven on top of,
// handing back one fixed privilege set per call — same shape as the postgres
// RBACRepo for a user holding those grants.
type rbacStub struct {
	privs []repository.PrivilegeWithSelector
}

func (s rbacStub) GetUserPrivilegesWithSelectors(context.Context, string) ([]repository.PrivilegeWithSelector, error) {
	return s.privs, nil
}

// rbacService builds the real service the group handler consults: real
// selector evaluation, real admin bypass, real anonymous gate.
func rbacService(privs ...repository.PrivilegeWithSelector) formats.RBACChecker {
	return service.NewRBACService(rbacStub{privs: privs}, nil, zap.NewNop().Sugar(), true)
}

func memberWritePriv(repoName string) repository.PrivilegeWithSelector {
	return repository.PrivilegeWithSelector{
		Actions:    []string{"write"},
		Expression: `repository == "` + repoName + `"`,
	}
}

func groupWritePriv(groupName string) repository.PrivilegeWithSelector {
	return repository.PrivilegeWithSelector{
		Actions:    []string{"write"},
		Expression: `repository == "` + groupName + `"`,
	}
}

// buildEngineWithRBAC is buildEngine with a privilege checker wired in and a
// principal set on every request — the stand-in for the auth + RBAC middleware
// chain, which is what the protocol route puts in front of the group handler.
func buildEngineWithRBAC(rbac formats.RBACChecker, userID string, roles []string, repos ...*domain.Repository) *gin.Engine {
	repoRepo := testutil.NewRepoRepo(repos...)
	d := formats.Deps{
		Repos:      repoRepo,
		Blobs:      testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(),
		Assets:     testutil.NewAssetRepo(),
		BlobStore:  testutil.NewBlobStore(),
		BaseURL:    "http://localhost:8080",
		RBAC:       rbac,
	}

	rawH := raw.New(d)
	registry := map[string]formats.FormatHandler{"raw": rawH}
	groupH := group.New(d, registry)

	r := gin.New()
	if userID != "" {
		r.Use(func(c *gin.Context) {
			c.Set("userID", userID)
			c.Set("roles", roles)
			c.Next()
		})
	}
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repoName := c.Param("repoName")
		repo, _ := repoRepo.Get(c.Request.Context(), repoName)
		if repo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		if repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
		} else {
			rawH.ServeHTTP(c)
		}
	})
	return r
}

// groupStorage holds the authored group and the member state between requests.
func TestGroup_Write_DeniesWithoutMemberWrite(t *testing.T) {
	m1 := testutil.SimpleRepo("m-write", "raw")
	grp := makeGroupRepo("grp-write", "m-write")
	r := buildEngineWithRBAC(rbacService(groupWritePriv("grp-write")), "u1", nil, m1, grp)

	code := put(r, "grp-write", "/uploaded.txt", "via group")
	assert.Equal(t, http.StatusForbidden, code)

	// Nothing may have been stored in the member.
	req := httptest.NewRequest(http.MethodGet, "/repository/m-write/uploaded.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestGroup_Write_AllowsWithMemberWrite(t *testing.T) {
	m1 := testutil.SimpleRepo("m-allow", "raw")
	grp := makeGroupRepo("grp-allow", "m-allow")
	r := buildEngineWithRBAC(rbacService(memberWritePriv("m-allow")), "u1", nil, m1, grp)

	code := put(r, "grp-allow", "/uploaded.txt", "via group")
	assert.Equal(t, http.StatusCreated, code)

	req := httptest.NewRequest(http.MethodGet, "/repository/m-allow/uploaded.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "via group", w.Body.String())
}

// The check runs against the TARGET member, not the first member: a user with
// write on wm1 but not on the configured writable member wm2 is refused.
func TestGroup_Write_ChecksTargetWritableMember(t *testing.T) {
	wm1 := testutil.SimpleRepo("wm1", "raw")
	wm2 := testutil.SimpleRepo("wm2", "raw")
	grp := &domain.Repository{
		ID: "repo-grp-wm-rbac", Name: "grp-wm-rbac", Format: "raw",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{
			"member_names":    []interface{}{"wm1", "wm2"},
			"writable_member": "wm2",
		},
	}
	r := buildEngineWithRBAC(rbacService(memberWritePriv("wm1")), "u1", nil, wm1, wm2, grp)

	code := put(r, "grp-wm-rbac", "/targeted.txt", "to m2")
	assert.Equal(t, http.StatusForbidden, code)

	req := httptest.NewRequest(http.MethodGet, "/repository/wm2/targeted.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// The same configuration with the write privilege on the writable member is
// served.
func TestGroup_Write_WritableMemberGranted(t *testing.T) {
	wg1 := testutil.SimpleRepo("wg1", "raw")
	wg2 := testutil.SimpleRepo("wg2", "raw")
	grp := &domain.Repository{
		ID: "repo-grp-wg", Name: "grp-wg", Format: "raw",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{
			"member_names":    []interface{}{"wg1", "wg2"},
			"writable_member": "wg2",
		},
	}
	r := buildEngineWithRBAC(rbacService(memberWritePriv("wg2")), "u1", nil, wg1, wg2, grp)

	code := put(r, "grp-wg", "/targeted.txt", "to m2")
	assert.Equal(t, http.StatusCreated, code)

	req := httptest.NewRequest(http.MethodGet, "/repository/wg2/targeted.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

// nx-admin bypasses the privilege check entirely, as everywhere else.
func TestGroup_Write_AdminBypass(t *testing.T) {
	m1 := testutil.SimpleRepo("m-admin", "raw")
	grp := makeGroupRepo("grp-admin", "m-admin")
	r := buildEngineWithRBAC(rbacService(), "u1", []string{"nx-admin"}, m1, grp)

	code := put(r, "grp-admin", "/admin.txt", "via admin")
	assert.Equal(t, http.StatusCreated, code)
}

// An anonymous caller must not be able to write through a group — even on a
// group that is meant to be anonymously readable.
//
// The engine here carries no RBACMiddleware, so the request reaches the gate
// and the gate answers 403. In production the middleware refuses an
// unauthenticated write first, with 401; either way the upload never happens.
func TestGroup_Write_AnonymousDenied(t *testing.T) {
	m1 := testutil.SimpleRepo("m-anon", "raw")
	grp := &domain.Repository{
		ID: "repo-grp-anon", Name: "grp-anon", Format: "raw",
		Type: domain.TypeGroup, Online: true, AllowAnonymous: true,
		FormatConfig: map[string]any{
			"member_names": []interface{}{"m-anon"},
		},
	}
	r := buildEngineWithRBAC(rbacService(), "", nil, m1, grp)

	code := put(r, "grp-anon", "/anon-write.txt", "nope")
	assert.Equal(t, http.StatusForbidden, code)
	req := httptest.NewRequest(http.MethodGet, "/repository/m-anon/anon-write.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// Anonymous read semantics are unchanged: an unauthenticated caller reads
// member content through a group that allows anonymous access.
func TestGroup_Read_AnonymousReadUnchanged(t *testing.T) {
	m1 := testutil.SimpleRepo("m-anon-read", "raw")
	grp := &domain.Repository{
		ID: "repo-grp-anon-read", Name: "grp-anon-read", Format: "raw",
		Type: domain.TypeGroup, Online: true, AllowAnonymous: true,
		FormatConfig: map[string]any{
			"member_names": []interface{}{"m-anon-read"},
		},
	}
	r := buildEngineWithRBAC(rbacService(), "", nil, m1, grp)

	// Seed the member directly (hosted raw handlers do not gate reads).
	code := put(r, "m-anon-read", "/public.txt", "public content")
	require.Equal(t, http.StatusCreated, code)

	req := httptest.NewRequest(http.MethodGet, "/repository/grp-anon-read/public.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "public content", w.Body.String())
}

// A group read still works for an authenticated caller, unchanged by the write
// check added to the write path: group privileges + member content are served.
func TestGroup_Read_UnchangedWithRBAC(t *testing.T) {
	m1 := testutil.SimpleRepo("m-read-rbac", "raw")
	grp := makeGroupRepo("grp-read-rbac", "m-read-rbac")
	r := buildEngineWithRBAC(rbacService(groupWritePriv("grp-read-rbac")), "u1", nil, m1, grp)

	code := put(r, "m-read-rbac", "/ok.txt", "read me")
	assert.Equal(t, http.StatusCreated, code)

	req := httptest.NewRequest(http.MethodGet, "/repository/grp-read-rbac/ok.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "read me", w.Body.String())
}

func groupReadPriv(groupName string) repository.PrivilegeWithSelector {
	return repository.PrivilegeWithSelector{
		Actions:    []string{"read"},
		Expression: `repository == "` + groupName + `"`,
	}
}

// A group-level read grant with member-write absent grants reads of the group
// (unchanged Nexus-3-compatible group-read), even though the caller cannot write.
func TestGroup_Read_GroupGrantUnchanged_WhenNoMemberWrite(t *testing.T) {
	m1 := testutil.SimpleRepo("m-mixed", "raw")
	grp := makeGroupRepo("grp-mixed", "m-mixed")
	r := buildEngineWithRBAC(rbacService(groupReadPriv("grp-mixed")), "u1", nil, m1, grp)

	// Seed the member directly — the group write path would be denied.
	req := httptest.NewRequest(http.MethodPut, "/repository/m-mixed/file.txt", strings.NewReader("s"))
	req.ContentLength = 1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusCreated, w.Code)

	// Group-read path never touches the write check: content serves fine.
	req = httptest.NewRequest(http.MethodGet, "/repository/grp-mixed/file.txt", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "s", w.Body.String())
}

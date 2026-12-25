package handlers

import (
	"fmt"
	"net/http"
	pathpkg "path"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/repository"
	"github.com/nexspence-oss/nexspence/internal/service"
)

// RBACMiddleware enforces repository access control on artifact endpoints.
// Must run after OptionalAuth (which sets "userID" and "roles" in context).
func RBACMiddleware(rbacSvc *service.RBACService, repoRepo repository.RepositoryRepo) gin.HandlerFunc {
	return func(c *gin.Context) {
		repoName := c.Param("repoName")

		// /v2/repository/:repoName/*dockerpath uses param name "dockerpath", not "path".
		path, _ := c.Params.Get("path")
		if path == "" {
			path, _ = c.Params.Get("dockerpath")
		}
		if path == "" {
			path = "/"
		}

		// The selector is judged against this path, but the format handlers
		// clean it before resolving it: /team-a/../team-b/x would pass a
		// /team-a/ selector and serve /team-b/x (GHSA-jcgv-hchv-g397). Every
		// spelling Clean would rewrite — "..", "." and empty segments, and
		// any of them percent-encoded — is refused outright rather than
		// normalized, as the group handler does: the routing rule and the
		// proxy upstream behind this check read those spellings differently.
		if _, err := formats.CanonicalPath(path); err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		action := methodToAction(c.Request.Method)

		// An API token created with scopes promised a restricted session; the
		// privilege check below judges the user, so without this the token
		// silently carried the account's full power (#292). Scopes cap the
		// action on top of — never instead of — the privilege check.
		if !scopesAllow(c, action) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "token scope does not permit this action"})
			return
		}

		userID, _ := c.Get("userID")
		roles, _ := c.Get("roles")
		userIDStr, _ := userID.(string)
		rolesSlice, _ := roles.([]string)

		repo, err := repoRepo.Get(c.Request.Context(), repoName)
		if err != nil || repo == nil {
			denyAccess(c, userIDStr, repoName)
			return
		}

		ok, err := rbacSvc.CanAccessRepo(c.Request.Context(), userIDStr, rolesSlice, repo, path, action)
		if repo.Format == domain.FormatNPM && pathpkg.Clean(path) == "/-/v1/search" && action == "read" {
			// Search lists packages rather than reading an artifact named
			// /-/v1/search. The handler applies selectors to each result before
			// computing totals and paging, including results merged by a group.
			ok = len(rbacSvc.FilterRepos(c.Request.Context(), userIDStr, rolesSlice, []domain.Repository{*repo})) > 0
		}
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "access check failed"})
			return
		}
		if !ok {
			if repo.Format == domain.FormatPub {
				challengePub(c, userIDStr)
				return
			}
			denyAccess(c, userIDStr, repoName)
			return
		}
		c.Next()
	}
}

// challengePub is denyAccess in the shape `dart pub` acts on: it shows the
// Bearer challenge's message, and forgets its token on a 401 but not a 403.
func challengePub(c *gin.Context, userIDStr string) {
	status, message := http.StatusForbidden, "You do not have access to this repository"
	if userIDStr == "" {
		status, message = http.StatusUnauthorized,
			"Authentication required: add a Nexspence API token with `dart pub token add <repository URL>`"
	}
	c.Header("WWW-Authenticate", fmt.Sprintf(`Bearer realm="pub", message=%q`, message))
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": http.StatusText(status), "message": message}})
}

// denyAccess returns 401 for unauthenticated requests (so Docker/clients can retry with
// credentials) and 403 for authenticated users who lack permission. For Docker /v2/
// paths, the 401 body is shaped as an OCI Distribution Spec error array so the Docker
// CLI prints the specific repo-level message instead of its generic "pull access denied".
func denyAccess(c *gin.Context, userIDStr, repoName string) {
	if userIDStr == "" {
		if strings.HasPrefix(c.Request.URL.Path, "/v2/") {
			// The Bearer challenge, not Basic: containerd, BuildKit, and oras
			// discover auth from the resource 401 itself (they never ping /v2/),
			// so this header is their only signpost to the token endpoint. See
			// dockerChallenge for why Basic must not ride along.
			dockerChallenge(c)
			c.Header("Docker-Distribution-API-Version", "registry/2.0")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"errors": []gin.H{{
					"code":    "UNAUTHORIZED",
					"message": fmt.Sprintf("authentication required for repository '%s'", repoName),
					"detail":  "this repository does not allow anonymous access",
				}},
			})
			return
		}
		c.Header("WWW-Authenticate", `Basic realm="Nexspence"`)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "access denied"})
}

func methodToAction(method string) string {
	switch method {
	case http.MethodPut, http.MethodPost, http.MethodPatch:
		return "write"
	case http.MethodDelete:
		return "delete"
	default:
		return "read"
	}
}

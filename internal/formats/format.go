// Package formats defines the FormatHandler interface and shared types.
// Each artifact format (maven2, npm, docker, etc.) lives in a sub-package
// and implements FormatHandler.
package formats

import (
	"github.com/gin-gonic/gin"
)

// FormatHandler is implemented by each artifact format package.
//
// ServeHTTP receives full control over the request so that complex protocols
// (Docker blobs/manifests, npm metadata, GOPROXY) can do their own
// method/path dispatch. Before calling ServeHTTP the outer router sets:
//
//	c.Param("repoName") — the repository name
//	c.Param("path")     — the artifact path (may be empty for protocol root)
type FormatHandler interface {
	// Name returns the repository format string, e.g. "maven2", "npm", "docker".
	Name() string
	// ServeHTTP handles all HTTP requests for this format.
	ServeHTTP(c *gin.Context)
}

// GroupMemberKey is set on the gin context of a request a group repository is
// fanning out to one of its members. A group walks its members until one answers
// something other than 404, so a member handler may need to report an upstream
// "not mine" — a Helm remote answering 403 for a chart it does not host, say — as
// a miss during fan-out, while the same answer to a request addressed straight at
// the member must reach the client unchanged.
const GroupMemberKey = "nexspence.group_member"

// GroupRepoKey is set alongside GroupMemberKey to the name of the group doing
// the fan-out, so a member handler can apply a policy the group itself carries
// to whatever member answers — the docker/oci pull gate (#641) does.
const GroupRepoKey = "nexspence.group_repo"

// UpstreamFailureKey is set on the gin context of a group member's request
// when the member could not answer because its upstream failed — a mirror that
// refused the request or answered with an error. Such an answer is a miss
// during the fan-out (the group asks the next member), but the fact itself is
// kept: when no member can serve, the group reports what broke instead of
// claiming the artifact does not exist (#847).
const UpstreamFailureKey = "nexspence.upstream_failure"

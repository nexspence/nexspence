// Package group implements the "group" repository type.
//
// A group repository aggregates multiple hosted/proxy repositories under one URL.
// GET/HEAD are delegated to each member's format handler, hosted members before
// proxy members and otherwise in member order; the first non-404 response is
// returned.
//
// PUT/POST/PATCH are forwarded to the first hosted member (or the member named
// by formatConfig["writable_member"] if set). Groups with no hosted members
// return 405.
package group

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
)

// Handler implements the group repository type.
type Handler struct {
	deps           formats.Deps
	formatRegistry map[string]formats.FormatHandler
}

// New creates a group handler. formatRegistry is the same map used in the router.
func New(deps formats.Deps, formatRegistry map[string]formats.FormatHandler) *Handler {
	return &Handler{deps: deps, formatRegistry: formatRegistry}
}

// Name returns the format identifier.
func (h *Handler) Name() string { return "group" }

func (h *Handler) ServeHTTP(c *gin.Context) {
	// A routing rule — the only path-level policy a group has, since RBAC grants
	// a repository rather than a path inside it — is matched against the path as
	// requested, while the member that finally serves it normalizes the path
	// first. A path that names the same artifact a second way ("..", "//", ".",
	// or any of them percent-encoded) would therefore be checked as one string
	// and served as another. Refused rather than quietly rewritten, so no
	// legitimate path changes meaning on the way through.
	if _, err := formats.CanonicalPath(c.Param("path")); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	switch c.Request.Method {
	case http.MethodGet, http.MethodHead:
		h.serveGet(c)
	case http.MethodPut, http.MethodPost, http.MethodPatch:
		h.serveWrite(c)
	default:
		c.JSON(http.StatusMethodNotAllowed, gin.H{
			"error": "group repository is read-only — publish to a member hosted repository",
		})
	}
}

// memberAnswerTimeout bounds how long a group waits for a member to answer.
//
// It covers the member's ANSWER, not the transfer that follows it: a member
// that streams an artifact answers as soon as its first byte arrives, so the
// bound never cuts a slow-but-working download off. A member whose upstream
// never answers is abandoned instead, and the group moves on to the next one —
// a mirror that hangs must not hold the whole group (#847).
var memberAnswerTimeout = 15 * time.Second

// memberWriter reports the member's status the moment the member writes it.
//
// The group needs that moment: a member that has not answered yet must not
// hold the request, while a member that has answered may still be streaming an
// artifact of any size. The recorder behind it collects the member's answer.
type memberWriter struct {
	http.ResponseWriter
	once   sync.Once
	status chan int
}

func newMemberWriter(rec *httptest.ResponseRecorder) *memberWriter {
	return &memberWriter{ResponseWriter: rec, status: make(chan int, 1)}
}

func (w *memberWriter) WriteHeader(code int) {
	w.once.Do(func() { w.status <- code })
	w.ResponseWriter.WriteHeader(code)
}

func (w *memberWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { w.status <- http.StatusOK })
	return w.ResponseWriter.Write(b)
}

// Flush keeps the writer a http.Flusher, as gin's writer expects of the one
// it wraps.
func (w *memberWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// memberCall is a group member being asked for a path.
type memberCall struct {
	sub    *gin.Context
	rec    *httptest.ResponseRecorder
	status chan int      // the member's status, the moment it writes it
	done   chan struct{} // closed when the member's handler returned
	cancel context.CancelFunc
}

// memberFault is a member that could not answer the group.
type memberFault struct {
	member string
	reason string
}

// upstreamFailureOf reports the upstream status that broke a member, if the
// member failed because of its upstream rather than on its own account.
func upstreamFailureOf(call *memberCall) (int, bool) {
	v, ok := call.sub.Get(formats.UpstreamFailureKey)
	if !ok {
		return 0, false
	}
	status, ok := v.(int)
	return status, ok
}

// serveGroupLocal answers the resources a group owns itself: its own signing
// key, its own detached signature, and the encodings it does not publish.
//
// They must not be forwarded to a member: a member's key signs that member's
// index, not the group's union, and an encoding the group does not publish
// must be a real miss rather than a 200 carrying incorrectly encoded bytes.
//
// It reports whether the request was answered here.
func (h *Handler) serveGroupLocal(c *gin.Context, repoDef *domain.Repository,
	rule *domain.RoutingRule, filePath string,
) bool {
	local, ok := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexLocalReader)
	if !ok {
		return false
	}
	if !formats.RuleAllows(rule, filePath) {
		c.Status(http.StatusNotFound)
		return true
	}
	return local.ServeGroupIndexLocal(c, repoDef, filePath)
}

func (h *Handler) serveGet(c *gin.Context) {
	repoName := c.Param("repoName")
	filePath := c.Param("path")
	ctx := c.Request.Context()

	repoDef, err := h.deps.Repos.Get(ctx, repoName)
	if err != nil || repoDef == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "group repository not found: " + repoName})
		return
	}

	members := domain.GroupMemberNames(repoDef)
	if len(members) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "group repository has no members configured"})
		return
	}

	var rule *domain.RoutingRule
	if repoDef.RoutingRuleID != nil && h.deps.RoutingRules != nil {
		// Fails closed: a rule that cannot be loaded is not a group without a
		// rule (routing_rule_id is ON DELETE SET NULL, so this is a failing
		// database, not a deleted rule).
		rule, err = h.deps.RoutingRules.Get(ctx, *repoDef.RoutingRuleID)
		if err != nil || rule == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "routing rule check failed"})
			return
		}
	}

	if h.serveGroupLocal(c, repoDef, rule, filePath) {
		return
	}

	// Index documents are merged across ALL members (member order = priority)
	// instead of first-non-404: a single member's index would hide the others,
	// and formats whose "not found" is an empty 200 would shadow every member
	// behind them (#99).
	if h.serveIndex(c, repoDef, members, rule, filePath) {
		return
	}

	var fault *memberFault
	for _, memberRepo := range h.eligibleMembers(ctx, members, repoDef) {
		memberName := memberRepo.Name
		if !formats.RuleAllows(rule, filePath) {
			continue
		}
		// The member's own rule (a proxy's): a path it refuses is a miss here,
		// so a later hosted member still serves it and the upstream is never
		// asked (#642).
		if !formats.ProxyRuleAllows(ctx, h.deps.RoutingRules, memberRepo, c.Request.Method, filePath) {
			continue
		}
		handler, ok := h.formatRegistry[string(memberRepo.Format)]
		if !ok {
			continue
		}

		call := h.startMember(ctx, c, memberName, filePath, c.Request.URL.RawQuery, handler)
		if !h.awaitAnswer(call) {
			// The member did not answer: it cannot serve the path, and the
			// group must not hold the request for it (#847).
			if fault == nil {
				fault = &memberFault{member: memberName, reason: "it did not answer in time"}
			}
			continue
		}
		<-call.done

		rec := call.rec
		code := rec.Code
		if code == 0 {
			code = http.StatusOK
		}
		if code == http.StatusNotFound {
			// A miss. If the member's upstream is what failed, that is worth
			// keeping: it is why the group has nothing to serve.
			if status, ok := upstreamFailureOf(call); ok && fault == nil {
				fault = &memberFault{member: memberName, reason: fmt.Sprintf("its upstream answered %d", status)}
			}
			continue
		}
		// A member that failed mid-stream leaves a short body under the
		// Content-Length it announced. Relaying that would tell the client to
		// wait for bytes that will never arrive, so the group's answer is a
		// failure of its own instead.
		if truncatedMemberResponse(c, rec) {
			h.memberFailed(c, repoName, memberName)
			return
		}

		for k, vals := range rec.Header() {
			for _, v := range vals {
				c.Writer.Header().Add(k, v)
			}
		}
		c.Writer.Header().Set("X-Nexspence-Source", memberName)
		c.Status(code)
		if c.Request.Method != http.MethodHead && rec.Body.Len() > 0 {
			_, _ = io.Copy(c.Writer, rec.Body)
		}
		return
	}

	// Nothing served the path. If a member could not answer, that is the
	// reason — and it is a different fact from "the artifact does not exist".
	if fault != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error": fmt.Sprintf("group %q: no member could serve %q — member %q could not answer: %s",
				repoName, filePath, fault.member, fault.reason),
		})
		return
	}

	c.JSON(http.StatusNotFound, gin.H{
		"error": fmt.Sprintf("artifact not found in any member of group %q", repoName),
	})
}

// serveIndex answers filePath when it is an index document the format merges
// across members, or builds for the group itself, and reports whether it did.
func (h *Handler) serveIndex(c *gin.Context, repoDef *domain.Repository, members []string,
	rule *domain.RoutingRule, filePath string,
) bool {
	format := h.formatRegistry[string(repoDef.Format)]
	if server, ok := format.(formats.GroupIndexServer); ok {
		source, isIndex := server.GroupIndexServed(filePath)
		if !isIndex {
			return false
		}
		server.ServeGroupIndex(c, repoDef, h.indexMembers(c.Request.Context(), members, repoDef, rule, source), filePath)
		return true
	}
	merger, ok := format.(formats.GroupIndexMerger)
	if !ok {
		return false
	}
	source, isIndex := merger.GroupIndexSourcePath(filePath)
	if !isIndex {
		return false
	}
	if validator, ok := merger.(formats.GroupIndexRequestValidator); ok {
		if err := validator.ValidateGroupIndexRequest(c, filePath); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return true
		}
	}
	h.serveMergedIndex(c, repoDef, members, rule, merger, source, filePath)
	return true
}

// truncatedMemberResponse reports whether a member's answer promises more
// bytes than it delivered: a 2xx response whose Content-Length is larger than
// the body the member actually wrote.
//
// The member runs against a recorder, not a network stream, so a failure after
// the headers were written cannot close a connection — it leaves a short body
// behind. Relayed as it is, the client would wait for bytes that never come.
func truncatedMemberResponse(c *gin.Context, rec *httptest.ResponseRecorder) bool {
	if c.Request.Method == http.MethodHead {
		// A HEAD response carries no body by design; its Content-Length
		// describes the artifact, not the answer.
		return false
	}
	if rec.Code < 200 || rec.Code > 299 {
		return false
	}
	length := rec.Header().Get("Content-Length")
	if length == "" {
		return false
	}
	n, err := strconv.Atoi(length)
	if err != nil {
		return false
	}
	return rec.Body.Len() < n
}

// memberFailed answers a group request whose member could not deliver the
// artifact. The partial body is dropped: it is shorter than the length the
// member announced, and relaying it would leave the client waiting.
func (h *Handler) memberFailed(c *gin.Context, groupName, memberName string) {
	c.Writer.Header().Del("Content-Length")
	c.JSON(http.StatusBadGateway, gin.H{
		"error": fmt.Sprintf("group %q: member %q could not deliver the artifact", groupName, memberName),
	})
}

// eligibleMembers resolves the members eligible for fan-out, hosted members
// first and proxy members after them, each kind in member_names order. A path a
// hosted member can serve is then answered before any proxy carries the name
// to its upstream (#642) — the order Nexus documents and Artifactory enforces.
func (h *Handler) eligibleMembers(ctx context.Context, members []string, groupDef *domain.Repository) []*domain.Repository {
	var hosted, rest []*domain.Repository
	for _, memberName := range members {
		memberRepo := h.eligibleMember(ctx, memberName, groupDef)
		switch {
		case memberRepo == nil:
		case memberRepo.Type == domain.TypeHosted:
			hosted = append(hosted, memberRepo)
		default:
			rest = append(rest, memberRepo)
		}
	}
	return append(hosted, rest...)
}

// indexMembers resolves the members a merge of the index at source would ask:
// the eligible members whose routing rules, the group's and their own, let the
// index through.
func (h *Handler) indexMembers(ctx context.Context, members []string, groupDef *domain.Repository,
	rule *domain.RoutingRule, source string,
) []*domain.Repository {
	if !formats.RuleAllows(rule, source) {
		return nil
	}
	var out []*domain.Repository
	for _, memberRepo := range h.eligibleMembers(ctx, members, groupDef) {
		if !formats.ProxyRuleAllows(ctx, h.deps.RoutingRules, memberRepo, http.MethodGet, source) {
			continue
		}
		out = append(out, memberRepo)
	}
	return out
}

// eligibleMember resolves a member repo eligible for fan-out: online,
// not a nested group, and format-matched to the group. Returns nil otherwise.
func (h *Handler) eligibleMember(ctx context.Context, memberName string, groupDef *domain.Repository) *domain.Repository {
	memberRepo, err := h.deps.Repos.Get(ctx, memberName)
	if err != nil || memberRepo == nil || !memberRepo.Online {
		return nil
	}
	if memberRepo.Type == domain.TypeGroup {
		return nil
	}
	if string(memberRepo.Format) != string(groupDef.Format) {
		return nil
	}
	return memberRepo
}

// startMember asks a member for a path and returns the call in flight.
//
// The member runs on its own goroutine so that the group can tell "answered"
// from "still working": a member that never answers is abandoned instead of
// holding the request (see memberAnswerTimeout).
func (h *Handler) startMember(ctx context.Context, c *gin.Context, memberName, filePath, rawQuery string,
	handler formats.FormatHandler,
) *memberCall {
	rec := httptest.NewRecorder()
	writer := newMemberWriter(rec)
	sub, _ := gin.CreateTestContext(writer)
	// The member's own context, so a member that never answers can be
	// abandoned without taking the client's request down with it.
	mctx, cancel := context.WithCancel(ctx)
	sub.Request = c.Request.Clone(mctx)
	// Clone deep-copies the URL, so the client's own request is untouched.
	sub.Request.URL.RawQuery = rawQuery
	sub.Params = gin.Params{
		{Key: "repoName", Value: memberName},
		{Key: "path", Value: filePath},
	}
	sub.Set(formats.GroupMemberKey, true)
	sub.Set(formats.GroupRepoKey, c.Param("repoName"))
	copyPrincipal(c, sub)
	call := &memberCall{
		sub:    sub,
		rec:    rec,
		status: writer.status,
		done:   make(chan struct{}),
		cancel: cancel,
	}
	go func() {
		defer close(call.done)
		defer cancel()
		handler.ServeHTTP(sub)
		sub.Writer.WriteHeaderNow() // flush buffered status to rec.Code
	}()
	return call
}

// awaitAnswer waits for the member to answer and reports whether it did.
//
// A member that answered may still be streaming its body — that takes as long
// as the artifact takes and is not the group's business to bound. A member
// that did not answer is abandoned: its upstream fetch goes on in the
// background and warms the member's cache for the next request.
func (h *Handler) awaitAnswer(call *memberCall) bool {
	timer := time.NewTimer(memberAnswerTimeout)
	defer timer.Stop()
	select {
	case <-call.status:
		// The member has answered; the bound no longer applies to its body.
		return true
	case <-call.done:
		return true
	case <-timer.C:
		call.cancel()
		return false
	}
}

// principalKeys are the gin context keys the auth middleware leaves the
// authenticated principal in.
var principalKeys = []string{
	"username",
	"userID",
	"roles",
	"claims",
	"tokenScopes",
	"apiTokenID",
	"apiTokenExpiresAt",
}

// copyPrincipal carries the authenticated principal from the group's context
// onto the member's. A member handler reads the principal straight out of the
// context — Conan's credential handshake does — and the member's context starts
// empty, so without this a member sees an anonymous caller even though the
// client presented credentials to the group, and the member's own checks run
// against nobody.
//
// The copy is verbatim: the group is a facade, not a privilege escalation, so
// the member sees the same caller the client presented to the group — same
// username, same roles, same claims — and nothing more. A request that reached
// the group without a principal carries none of these keys, so it stays
// anonymous on the way in.
func copyPrincipal(from, to *gin.Context) {
	for _, key := range principalKeys {
		if v, ok := from.Get(key); ok {
			to.Set(key, v)
		}
	}
}

// serveMergedIndex fans an index request out to every eligible member on the
// merger's source path, collects the 2xx bodies (member order preserved,
// failing members skipped so the group survives a down upstream), and serves
// the merged document. A merge failure degrades to the first member body —
// never a 500 for a merge bug.
//
// A format implementing formats.GroupIndexStrictMerger inverts both defaults for
// the failures it calls fatal: the member's own response is relayed instead of
// being merged around, and a merge that fails is reported as one. See that
// interface for why an index nobody may read as short needs it.
func (h *Handler) serveMergedIndex(c *gin.Context, repoDef *domain.Repository, members []string,
	rule *domain.RoutingRule, merger formats.GroupIndexMerger, source, requestPath string,
) {
	strict, isStrict := merger.(formats.GroupIndexStrictMerger)
	pager, isPager := merger.(formats.GroupIndexPaginator)

	// A paginated index is asked of members without the client's paging
	// arguments: a member that truncated its own contribution would put the
	// entries past its cut out of reach of every later page.
	memberQuery := c.Request.URL.RawQuery
	if isPager {
		memberQuery = pager.GroupIndexMemberQuery(source, memberQuery)
	}

	var plan formats.GroupIndexMemberPlan
	var discoveryFault *memberFault
	if planner, ok := merger.(formats.GroupIndexPlanner); ok {
		if discovery, isIndex := planner.GroupIndexDiscoveryPath(source); isIndex && formats.RuleAllows(rule, discovery) {
			var proxies []string
			for _, member := range h.eligibleMembers(c.Request.Context(), members, repoDef) {
				if member.Type == domain.TypeProxy &&
					formats.ProxyRuleAllows(c.Request.Context(), h.deps.RoutingRules, member, http.MethodGet, discovery) {
					proxies = append(proxies, member.Name)
				}
			}
			if len(proxies) > 0 {
				metadata, _, failure, fault := h.collectIndexParts(c, repoDef, proxies, rule, strict, discovery, "")
				if failure != nil {
					h.relayMemberFailure(c, failure.member, failure.rec)
					return
				}
				discoveryFault = fault
				plan = h.indexMemberPlan(c, repoDef, rule, planner, discovery, metadata)
			}
		}
	}
	parts, contributing, failure, fault := h.collectIndexParts(c, repoDef, members, rule, strict, source, memberQuery, plan)
	if failure != nil {
		// Relayed verbatim: the member's handler already phrased the failure in
		// its own protocol's error shape, and re-wrapping it would cost the
		// client the reason.
		h.relayMemberFailure(c, failure.member, failure.rec)
		return
	}

	if len(parts) == 0 {
		if fault == nil {
			fault = discoveryFault
		}
		if fault != nil {
			// A member that could not answer is a different fact from "the
			// index does not exist": the group must not answer 404 for an
			// index it could not check.
			c.JSON(http.StatusBadGateway, gin.H{
				"error": fmt.Sprintf("group %q: no member could serve %q — member %q could not answer: %s",
					repoDef.Name, requestPath, fault.member, fault.reason),
			})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("index not found in any member of group %q", repoDef.Name),
		})
		return
	}

	c.Writer.Header().Set("X-Nexspence-Source", strings.Join(contributing, ","))
	body, contentType, err := h.mergeIndexParts(c, repoDef, members, rule, merger, strict, requestPath, parts)
	if err == nil && isPager {
		// Paged after the merge, so the page and the cursor that walks it are
		// both cut out of the order the client is being served.
		body, err = pager.PageGroupIndex(c, requestPath, body)
	}
	if err != nil {
		fatal := isStrict
		if policy, ok := merger.(formats.GroupIndexMergeFailurePolicy); ok {
			fatal = policy.GroupIndexMergeFailureIsFatal(requestPath)
		}
		if fatal {
			// A member's document that could not be merged is a member whose
			// contribution is missing from the result, which is the same fact a
			// fatal member failure reports.
			c.JSON(http.StatusBadGateway, gin.H{
				"error": fmt.Sprintf("members of group %q could not be merged into one index, so the answer "+
					"would be incomplete: %v", repoDef.Name, err),
			})
			return
		}
		// Degrade to the first member's document rather than failing the group.
		c.Data(http.StatusOK, "application/octet-stream", parts[0].Body)
		return
	}
	c.Data(http.StatusOK, contentType, body)
}

// silentMember is the answer of a member that never answered at all: nothing
// to relay but the fact that it did not.
func silentMember() *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rec.Code = http.StatusBadGateway
	rec.Body = bytes.NewBufferString(`{"error":"member did not answer in time"}`)
	return rec
}

// memberFailure is a member answer the merger calls fatal — the member could not
// be consulted, so the group must not present a result merged around it.
type memberFailure struct {
	member string
	rec    *httptest.ResponseRecorder
}

// collectIndexParts fans source out to every eligible member and returns their
// 2xx bodies in eligibleMembers order (hosted first; that order = priority). A member that failed is
// skipped so one down upstream cannot take the group with it, unless the merger
// calls that failure fatal — then it comes back for the caller to relay.
//
// A member that could not answer and whose failure the merger does not call
// fatal leaves a fault behind: the fact that it could not be consulted is what
// separates an index nobody has from an index nobody could be asked about, and
// only the second may be reported when no member served.
func (h *Handler) collectIndexParts(c *gin.Context, repoDef *domain.Repository, members []string,
	rule *domain.RoutingRule, strict formats.GroupIndexStrictMerger, source, memberQuery string,
	plans ...formats.GroupIndexMemberPlan,
) ([]formats.GroupIndexPart, []string, *memberFailure, *memberFault) {
	ctx := c.Request.Context()
	claimer, _ := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexNameClaimer)
	variants, _ := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexSourceVariants)

	var parts []formats.GroupIndexPart
	var contributing []string
	var fault *memberFault
	claimed := false
	for _, memberRepo := range h.eligibleMembers(ctx, members, repoDef) {
		memberName := memberRepo.Name
		if !formats.RuleAllows(rule, source) {
			continue
		}
		// A package a hosted member publishes is answered by the hosted
		// members alone: hosted members come first, so by the first proxy the
		// claim is settled (#642).
		if claimed && memberRepo.Type != domain.TypeHosted {
			continue
		}
		// A proxy member whose rule refuses the index contributes nothing,
		// rather than carrying the name to its upstream (#642).
		if !formats.ProxyRuleAllows(ctx, h.deps.RoutingRules, memberRepo, http.MethodGet, source) {
			continue
		}
		handler, ok := h.formatRegistry[string(memberRepo.Format)]
		if !ok {
			continue
		}

		candidates := []string{source}
		normalize := variants != nil && memberRepo.Type == domain.TypeProxy
		if normalize {
			candidates = variants.GroupIndexMemberPaths(source)
		}
		if normalize && len(plans) > 0 && plans[0] != nil {
			paths, known, err := plans[0](memberName, source)
			if err != nil {
				rec := silentMember()
				rec.Body = bytes.NewBufferString(`{"error":"unsupported member index encoding"}`)
				return nil, nil, &memberFailure{member: memberName, rec: rec}, nil
			}
			if known {
				candidates = paths
			}
		}
		body, found, failure, skipped := h.askMemberForIndex(c, repoDef, memberRepo, handler, source, memberQuery, candidates, normalize, strict, rule)
		if failure != nil {
			return nil, nil, failure, nil
		}
		if !found {
			if skipped != nil && fault == nil {
				fault = skipped
			}
			// A real 404 on every candidate is an absent index even when the
			// shared Release advertises it (e.g. architecture-split mirrors).
			// Non-404 upstream failures were handled above, not as absence.
			continue
		}
		parts = append(parts, formats.GroupIndexPart{Member: memberName, Body: body})
		contributing = append(contributing, memberName)
		if claimer != nil && memberRepo.Type == domain.TypeHosted && claimer.GroupIndexClaimsName(source, body) {
			claimed = true
		}
	}
	return parts, contributing, nil, fault
}

// askMemberForIndex asks one member for the index at the given candidates and
// returns the member's plain body.
//
// The candidates are the encodings the index may arrive in: a proxy member
// whose upstream publishes only a compressed index answers 404 for the plain
// path, so the next candidate is tried. Only absence permits the next try —
// an authorization failure or a broken upstream must not trigger another
// request, and it is reported as the failure it is.
//
// A nil body with a nil failure means the member has no such index: every
// candidate answered 404. A non-nil failure is one the merger calls fatal, so
// the group must not present a result merged around it. A non-nil fault is a
// member that could not answer where the merger does not call that fatal: it
// contributes nothing, and it is what the fan-out reports when no member
// served.
func (h *Handler) askMemberForIndex(c *gin.Context, repoDef *domain.Repository,
	memberRepo *domain.Repository, handler formats.FormatHandler, source, memberQuery string,
	candidates []string, normalize bool, strict formats.GroupIndexStrictMerger,
	rule *domain.RoutingRule,
) ([]byte, bool, *memberFailure, *memberFault) {
	ctx := c.Request.Context()
	memberName := memberRepo.Name
	variants, _ := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexSourceVariants)

	for _, candidate := range candidates {
		if !formats.RuleAllows(rule, candidate) ||
			!formats.ProxyRuleAllows(ctx, h.deps.RoutingRules, memberRepo, http.MethodGet, candidate) {
			continue
		}
		call := h.startMember(ctx, c, memberName, candidate, memberQuery, handler)
		if !h.awaitAnswer(call) {
			if strict != nil && strict.GroupIndexMemberFailureIsFatal(source, http.StatusBadGateway) {
				return nil, false, &memberFailure{member: memberName, rec: silentMember()}, nil
			}
			return nil, false, nil, &memberFault{member: memberName, reason: "it did not answer in time"}
		}
		<-call.done

		rec := call.rec
		code := rec.Code
		if code == 0 {
			code = http.StatusOK
		}
		status := code
		if upstreamStatus, ok := upstreamFailureOf(call); ok {
			status = upstreamStatus
		}
		// Only absence permits trying another encoding. An authorization
		// failure or a broken upstream must not trigger another request.
		if status == http.StatusNotFound && normalize {
			continue
		}
		if status < 200 || status > 299 {
			if strict != nil && strict.GroupIndexMemberFailureIsFatal(source, status) {
				// A proxy may represent an upstream error as a local 404.
				// Planned indexes must report failure, not an absent path.
				if _, planned := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexPlanner); planned && status != code {
					rec = silentMember()
					rec.Body = bytes.NewBufferString(fmt.Sprintf(`{"error":"upstream index request failed (HTTP %d)"}`, status))
				}
				return nil, false, &memberFailure{member: memberName, rec: rec}, nil
			}
			if status == http.StatusNotFound {
				// A member's own 404 is an absent index, not a member that
				// could not answer: it contributes nothing and blames
				// nothing. (A member that relayed an upstream failure as its
				// own miss answers under the upstream's status, which is not
				// a 404 — that is the case below.)
				return nil, false, nil, nil
			}
			// The merger calls this failure survivable, so the member
			// contributes nothing — but it could not be consulted, and that is
			// what the group reports if no member serves the index.
			return nil, false, nil, indexMemberFault(memberName, status, code)
		}
		body := rec.Body.Bytes()
		if normalize {
			var err error
			if truncatedMemberResponse(c, rec) {
				err = fmt.Errorf("truncated index response")
			} else {
				body, err = variants.DecodeGroupIndexMember(candidate, body)
			}
			if err != nil {
				if strict != nil && strict.GroupIndexMemberFailureIsFatal(source, http.StatusBadGateway) {
					failure := httptest.NewRecorder()
					failure.Code = http.StatusBadGateway
					failure.Body = bytes.NewBufferString(`{"error":"invalid or truncated member index"}`)
					return nil, false, &memberFailure{member: memberName, rec: failure}, nil
				}
				// A body the group cannot use is a member that could not
				// serve: the merger's policy decides whether that is fatal.
				return nil, false, nil, &memberFault{member: memberName, reason: "its index could not be decoded"}
			}
		}
		// found is true even for an empty body: an index with no packages is a
		// real index, and the group's Release must vouch for it.
		return body, true, nil, nil
	}
	return nil, false, nil, nil
}

// indexMemberFault describes a member that could not answer the index. A
// member that relayed its upstream's failure as its own miss did not break on
// its own account — the upstream is what failed.
func indexMemberFault(member string, status, answered int) *memberFault {
	if status != answered {
		return &memberFault{member: member, reason: fmt.Sprintf("its upstream answered %d", status)}
	}
	return &memberFault{member: member, reason: fmt.Sprintf("it answered %d", status)}
}

// mergeIndexParts merges the collected member bodies. A format whose document
// describes other index documents (apt Release, yum repomd.xml) is additionally
// handed a fetcher for the group's own merged bodies at those paths, so the
// checksums it writes describe what the group actually serves.
func (h *Handler) mergeIndexParts(c *gin.Context, repoDef *domain.Repository, members []string,
	rule *domain.RoutingRule, merger formats.GroupIndexMerger, strict formats.GroupIndexStrictMerger,
	requestPath string, parts []formats.GroupIndexPart,
) ([]byte, string, error) {
	dependent, ok := merger.(formats.GroupIndexDependentMerger)
	if !ok {
		return merger.MergeGroupIndex(repoDef.Name, requestPath, parts)
	}
	var plan formats.GroupIndexMemberPlan
	if planner, ok := merger.(formats.GroupIndexPlanner); ok {
		source, _ := merger.GroupIndexSourcePath(requestPath)
		if _, isIndex := planner.GroupIndexDiscoveryPath(source); !isIndex {
			plan = h.indexMemberPlan(c, repoDef, rule, planner, source, parts)
		}
	}
	return dependent.MergeGroupIndexWithFetch(repoDef.Name, requestPath, parts,
		h.subIndexFetcher(c, repoDef, members, rule, merger, strict, plan))
}

// indexMemberPlan preserves routing-rule semantics: a member whose discovery
// path is forbidden is unknown, not proof that it publishes no index.
func (h *Handler) indexMemberPlan(c *gin.Context, repoDef *domain.Repository,
	rule *domain.RoutingRule, planner formats.GroupIndexPlanner, discovery string,
	metadata []formats.GroupIndexPart,
) formats.GroupIndexMemberPlan {
	plan := planner.GroupIndexMemberPlan(metadata)
	present := make(map[string]bool, len(metadata))
	for _, part := range metadata {
		present[part.Member] = true
	}
	paths := []string{discovery}
	if variants, ok := h.formatRegistry[string(repoDef.Format)].(formats.GroupIndexSourceVariants); ok {
		paths = variants.GroupIndexMemberPaths(discovery)
	}
	unknown := map[string]bool{}
	ctx := c.Request.Context()
	for _, repo := range h.eligibleMembers(ctx, domain.GroupMemberNames(repoDef), repoDef) {
		if repo.Type != domain.TypeProxy || present[repo.Name] {
			continue
		}
		for _, candidate := range paths {
			if !formats.RuleAllows(rule, candidate) ||
				!formats.ProxyRuleAllows(ctx, h.deps.RoutingRules, repo, http.MethodGet, candidate) {
				unknown[repo.Name] = true
				break
			}
		}
	}
	return func(member, source string) ([]string, bool, error) {
		if unknown[member] {
			return nil, false, nil
		}
		return plan(member, source)
	}
}

// subIndexFetcher returns the group's own merged body at another index path.
// Member responses are collected once per source path and reused, so a document
// covering both the plain and the gzipped flavor of an index costs one fan-out.
func (h *Handler) subIndexFetcher(c *gin.Context, repoDef *domain.Repository, members []string,
	rule *domain.RoutingRule, merger formats.GroupIndexMerger, strict formats.GroupIndexStrictMerger,
	plan formats.GroupIndexMemberPlan,
) formats.GroupIndexFetcher {
	cache := map[string][]formats.GroupIndexPart{}
	return func(p string) ([]byte, error) {
		// The path a merger asks for is built from its members' documents, which
		// for a proxy member is whatever the upstream serves. It gets the same
		// answer a client would: a traversal segment is not a path here either.
		if _, err := formats.CanonicalPath(p); err != nil {
			return nil, fmt.Errorf("index path %q: %w", p, err)
		}
		source, ok := merger.GroupIndexSourcePath(p)
		if !ok {
			source = p
		}
		parts, cached := cache[source]
		if !cached {
			var failure *memberFailure
			var fault *memberFault
			parts, _, failure, fault = h.collectIndexParts(c, repoDef, members, rule, strict, source, "", plan)
			if failure != nil {
				return nil, fmt.Errorf("%w: member %q could not serve %q (HTTP %d)", formats.ErrGroupIndexIncomplete, failure.member, source, failure.rec.Code)
			}
			if len(parts) == 0 && fault != nil {
				// A path a member could not answer is a degraded path, not an
				// absent one: the group must not describe an index it could
				// not produce as one it does not have.
				return nil, fmt.Errorf("%w: member %q could not answer %q (%s)",
					formats.ErrGroupIndexIncomplete, fault.member, source, fault.reason)
			}
			cache[source] = parts
		}
		if len(parts) == 0 {
			return nil, fmt.Errorf("index %q not found in any member of group %q", p, repoDef.Name)
		}
		// Merged without a fetcher of its own: a sub-index describes artifacts,
		// not other indexes, and letting one reach back through the group layer
		// would be a cycle waiting to happen.
		body, _, err := merger.MergeGroupIndex(repoDef.Name, p, parts)
		return body, err
	}
}

// relayMemberFailure passes a member's failed response through unchanged, so the
// client reads the reason in the format's own error shape.
func (h *Handler) relayMemberFailure(c *gin.Context, memberName string, rec *httptest.ResponseRecorder) {
	for k, vals := range rec.Header() {
		for _, v := range vals {
			c.Writer.Header().Add(k, v)
		}
	}
	c.Writer.Header().Set("X-Nexspence-Source", memberName)
	c.Status(rec.Code)
	if c.Request.Method != http.MethodHead && rec.Body.Len() > 0 {
		_, _ = io.Copy(c.Writer, rec.Body)
	}
}

func (h *Handler) serveWrite(c *gin.Context) {
	repoName := c.Param("repoName")
	filePath := c.Param("path")
	ctx := c.Request.Context()

	repoDef, err := h.deps.Repos.Get(ctx, repoName)
	if err != nil || repoDef == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "group repository not found: " + repoName})
		return
	}

	// Resolve writable member: explicit config wins, then first TypeHosted member.
	targetName := domain.GroupWritableMember(repoDef)
	if targetName == "" {
		for _, memberName := range domain.GroupMemberNames(repoDef) {
			memberRepo, err := h.deps.Repos.Get(ctx, memberName)
			if err != nil || memberRepo == nil || !memberRepo.Online {
				continue
			}
			if memberRepo.Type == domain.TypeHosted && string(memberRepo.Format) == string(repoDef.Format) {
				targetName = memberName
				break
			}
		}
	}

	if targetName == "" {
		c.JSON(http.StatusMethodNotAllowed, gin.H{
			"error": "group repository has no hosted member — publish directly to a hosted repository",
		})
		return
	}

	targetRepo, err := h.deps.Repos.Get(ctx, targetName)
	if err != nil || targetRepo == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "writable member not found: " + targetName})
		return
	}
	if targetRepo.Type != domain.TypeHosted || !targetRepo.Online || string(targetRepo.Format) != string(repoDef.Format) {
		c.JSON(http.StatusConflict, gin.H{"error": "writable_member is not an online hosted repository matching group format"})
		return
	}

	handler, ok := h.formatRegistry[string(targetRepo.Format)]
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "no handler for format: " + string(targetRepo.Format)})
		return
	}

	// The middleware authorized the group, but a group grant does not imply a
	// member grant: the writable member is a different repository, and the
	// caller's privileges are checked against it before anything is forwarded.
	// A failed check is a denial — never a silent forward. An anonymous caller
	// never reaches this gate: the middleware refuses the write first (401),
	// so the 403 below is what an authenticated caller without member-write
	// sees.
	if h.deps.RBAC != nil {
		userID, _ := c.Get("userID")
		roles, _ := c.Get("roles")
		uid, _ := userID.(string)
		roleList, _ := roles.([]string)
		ok, err := h.deps.RBAC.CanAccessRepo(ctx, uid, roleList, targetRepo, filePath, "write")
		if err != nil || !ok {
			c.JSON(http.StatusForbidden, gin.H{"error": "access denied"})
			return
		}
	}

	rec := httptest.NewRecorder()
	sub, _ := gin.CreateTestContext(rec)
	sub.Request = c.Request.Clone(ctx)
	sub.Params = gin.Params{
		{Key: "repoName", Value: targetName},
		{Key: "path", Value: filePath},
	}
	copyPrincipal(c, sub)

	handler.ServeHTTP(sub)
	sub.Writer.WriteHeaderNow() // flush buffered status to rec.Code

	code := rec.Code
	if code == 0 {
		code = http.StatusOK
	}
	for k, vals := range rec.Header() {
		for _, v := range vals {
			c.Writer.Header().Add(k, v)
		}
	}
	c.Status(code)
	if rec.Body.Len() > 0 {
		_, _ = io.Copy(c.Writer, rec.Body)
	}
}

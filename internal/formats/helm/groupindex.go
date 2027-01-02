package helm

// A group's index is built in the background, not per request. Merging the
// catalogs of every proxy member on each request meant downloading and
// re-serializing tens of megabytes of upstream indexes for every client that
// asked, and a member whose upstream hung held the request for it.
//
// So, as Artifactory does for a virtual Helm repository, the proxy members'
// part of the group index is kept ready: built when the group is first asked
// for, then rebuilt in the background while the group is in use, as often as
// the most frequently refreshed of its proxy members is refreshed (each
// proxy's metadata_max_age, see indexcache.go). A request writes out the copy
// at hand; only the first request for a group waits for the first build.
// Rebuilding refreshes the proxy members' stored upstream indexes in parallel,
// and a member whose upstream fails keeps contributing its stored copy.
//
// Hosted members are not part of the built copy: their catalogs come from the
// database on every request, as they always did, so an uploaded chart shows in
// the group at once on every node. They come first, as hosted members always
// do in a group, so a hosted chart version shadows a proxied one of the same
// name and version.
//
// Chart URLs need no rewriting for the group: a member lists them relative to
// its own repository (links.go), so they resolve against the group URL as they
// are, and the group's download fan-out finds the member that has the chart.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/repository"
)

var _ formats.GroupIndexServer = (*Handler)(nil)

const (
	// groupIndexIdle is how long a group's index keeps being rebuilt after
	// the last request for it. Clients such as Argo CD ask for an index far
	// less often than its members are refreshed, so the copy must outlive the
	// gaps between them.
	groupIndexIdle = 24 * time.Hour

	// groupIndexFetches bounds how many proxy members' upstream indexes one
	// build fetches at a time. Each parsed upstream index costs memory in
	// proportion to its size, and a few public repositories run to tens of
	// megabytes: parsing one 30 MB index peaks around 420 MB of live heap, so
	// four of them at a time come near 1.7 GB — more than a 3 GiB pod can
	// hold together with the rest of the server. Two at a time keeps the
	// peak near 900 MB and the build only a little slower.
	groupIndexFetches = 2
)

var (
	errMemberTimedOut     = errors.New("it did not answer in time")
	errGroupBuildTimedOut = errors.New("the group index is still being built")
)

// groupBuildWait bounds how long a request waits for a group build, the way
// the group bounds how long it waits for a member to answer.
var groupBuildWait = 15 * time.Second

// memberLookupTimeout bounds reading a group's members again before a
// background rebuild, so a database that hangs does not stop the rebuilds.
const memberLookupTimeout = 10 * time.Second

// groupBuildSlack is how much longer than groupBuildWait a request waits, so
// a bounded build that is just finishing is not cut off.
const groupBuildSlack = 5 * time.Second

// groupProxyPart is the proxy members' part of a group index: chart versions
// by chart name, first member wins per name and version.
type groupProxyPart struct {
	charts  chartList
	sources []string // proxy members that contributed, in priority order
	// fault is the first proxy member that contributed nothing: its upstream
	// index could not be fetched and it had no stored copy, or it did not
	// answer in time.
	fault *groupIndexFault
}

type groupIndexFault struct {
	member string
	err    error
}

// groupIndex is one group's built index.
type groupIndex struct {
	mu sync.Mutex
	// group is the group as of the last request; proxies and key its proxy
	// members, and interval the shortest metadata_max_age among them: how
	// often the part is rebuilt.
	group    *domain.Repository
	proxies  []*domain.Repository
	key      string
	interval time.Duration
	// part was built from the members partKey describes, at builtAt.
	part    *groupProxyPart
	partKey string
	builtAt time.Time
	// flight is non-nil while a build runs and is closed when it is done.
	flight   chan struct{}
	lastUsed time.Time
}

type groupIndexes struct {
	mu        sync.Mutex
	groups    map[string]*groupIndex
	scheduled bool
	stop      chan struct{}
	stopOnce  sync.Once
}

func newGroupIndexes() *groupIndexes {
	return &groupIndexes{groups: map[string]*groupIndex{}, stop: make(chan struct{})}
}

func (gs *groupIndexes) get(groupID string) *groupIndex {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	g, ok := gs.groups[groupID]
	if !ok {
		// Used as of now, so the rebuild loop does not take it for idle
		// before the request that created it has had its say.
		g = &groupIndex{lastUsed: time.Now()}
		gs.groups[groupID] = g
	}
	return g
}

// Close stops rebuilding group indexes in the background.
func (h *Handler) Close() {
	h.groups.stopOnce.Do(func() { close(h.groups.stop) })
}

// GroupIndexServed implements formats.GroupIndexServer.
func (h *Handler) GroupIndexServed(p string) (string, bool) {
	if normPath(p) == "/index.yaml" {
		return "/index.yaml", true
	}
	return "", false
}

// ServeGroupIndex implements formats.GroupIndexServer.
func (h *Handler) ServeGroupIndex(c *gin.Context, group *domain.Repository, members []*domain.Repository, _ string) {
	ctx := c.Request.Context()
	var hosted, proxies []*domain.Repository
	for _, m := range members {
		if m.Type == domain.TypeProxy {
			proxies = append(proxies, m)
		} else {
			hosted = append(hosted, m)
		}
	}

	var charts chartList
	var sources []string
	var fault *groupIndexFault
	for _, m := range hosted {
		list, err := h.hostedCharts(ctx, m.Name)
		if err != nil {
			if fault == nil {
				fault = &groupIndexFault{member: m.Name, err: err}
			}
			continue
		}
		for _, chart := range list {
			charts.add(chart)
		}
		sources = append(sources, m.Name)
	}

	// A group of hosted members only has nothing to build.
	part := &groupProxyPart{}
	if len(proxies) > 0 {
		var err error
		part, err = h.groupProxyPart(ctx, h.groups.get(group.ID), group, proxies)
		switch {
		case errors.Is(err, errGroupBuildTimedOut) && len(charts.byName) > 0:
			// The proxy members could not be asked in time; the hosted ones
			// still answer, as a group leaves out a member that does not (#847).
			// An empty hosted answer would read as an empty group, so it is
			// not served on its own.
			part = &groupProxyPart{}
		case err != nil:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
	}
	if fault == nil {
		fault = part.fault
	}
	sources = append(sources, part.sources...)

	if len(sources) == 0 {
		if fault != nil {
			c.JSON(http.StatusBadGateway, gin.H{
				"error": fmt.Sprintf("group %q: no member could serve %q — member %q could not answer: %v",
					group.Name, "/index.yaml", fault.member, fault.err),
			})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("index not found in any member of group %q", group.Name),
		})
		return
	}

	now := time.Now()
	c.Header("X-Nexspence-Source", strings.Join(sources, ","))
	c.Header("Content-Type", "application/yaml")
	if c.Request.Method == http.MethodHead {
		n, _ := writeChartIndex(io.Discard, &charts, &part.charts, now)
		c.Header("Content-Length", fmt.Sprintf("%d", n))
		c.Status(http.StatusOK)
		return
	}
	c.Status(http.StatusOK)
	_, _ = writeChartIndex(c.Writer, &charts, &part.charts, now)
}

// groupProxyPart returns the group's built proxy part, building it first when
// there is none yet or the group's proxy members changed since. An expired
// part is answered at once and rebuilt in the background.
//
// The wait is bounded a little past groupBuildWait, the bound of a build
// somebody waits for: a build already running in the background when the
// members changed is not waited out. Past the bound the part of the previous
// members answers until the new one is built.
func (h *Handler) groupProxyPart(ctx context.Context, g *groupIndex, group *domain.Repository,
	proxies []*domain.Repository,
) (*groupProxyPart, error) {
	key, interval := groupProxyKey(proxies), h.groupInterval(proxies)
	g.mu.Lock()
	g.group, g.proxies, g.key, g.interval, g.lastUsed = group, proxies, key, interval, time.Now()
	deadline := time.NewTimer(groupBuildWait + groupBuildSlack)
	defer deadline.Stop()
	// The part must match the members as last seen — by this request or by a
	// later one with a newer view of the group.
	for g.part == nil || g.partKey != g.key {
		done := h.startGroupBuildLocked(g, true)
		g.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			g.mu.Lock()
			part := g.part
			g.mu.Unlock()
			if part == nil {
				return nil, errGroupBuildTimedOut
			}
			return part, nil
		}
		g.mu.Lock()
	}
	part := g.part
	if time.Since(g.builtAt) >= g.interval {
		h.startGroupBuildLocked(g, false)
	}
	g.mu.Unlock()
	h.scheduleGroupRebuilds()
	return part, nil
}

// groupInterval is how often a part built from proxies is rebuilt: the
// shortest freshness window among them.
//
// A member that is never revalidated (metadata_max_age 0) does not shorten
// it: it says its stored index stays as it is, so the group has no reason to
// rebuild because of it. Counting it as a zero would also leave the group
// with no interval at all, and the rebuild loop would then wake every ten
// milliseconds for the life of the process.
func (h *Handler) groupInterval(proxies []*domain.Repository) time.Duration {
	interval := anyAge
	for _, p := range proxies {
		if age := h.indexMaxAge(p); age > 0 {
			interval = min(interval, age)
		}
	}
	return interval
}

// groupProxyKey identifies the proxy members a part is built from.
func groupProxyKey(proxies []*domain.Repository) string {
	var b strings.Builder
	for _, p := range proxies {
		remote, _ := repoproxy.RemoteURL(p)
		b.WriteString(p.ID)
		b.WriteByte(0)
		b.WriteString(remote)
		b.WriteByte(1)
	}
	return b.String()
}

// startGroupBuildLocked starts building the group's proxy part from its
// current members unless a build is already running, and returns a channel
// closed when that build is done. g.mu must be held.
//
// A build somebody waits for — the group's first, or the first after its
// members changed — takes the members' stored indexes as they are, however
// old, so a restarted node answers at once even while an upstream hangs; only
// a member with nothing stored yet is fetched. Such a part counts as expired,
// so the background rebuild that brings it up to date follows right away.
//
// A background rebuild may run long after the request that last saw the
// group, so it reads the group and its proxy members again: a member taken
// offline, deleted or pointed at another remote_url since is not fetched with
// the settings it had then. Which members belong to the group is still the
// last request's view, routing rules included; the next request brings it up
// to date.
func (h *Handler) startGroupBuildLocked(g *groupIndex, fromStore bool) <-chan struct{} {
	if g.flight != nil {
		return g.flight
	}
	done := make(chan struct{})
	g.flight = done
	group, proxies, key, interval := g.group, g.proxies, g.key, g.interval
	go func() {
		// A panic in the build must not take the process down: this goroutine
		// has no recovery middleware above it, and the requests waiting for
		// the build still owe them an outcome. The group is left without a
		// part, so the next request builds it again.
		closed := false
		defer func() {
			if r := recover(); r != nil {
				g.mu.Lock()
				if !closed {
					g.flight = nil
					g.lastUsed = time.Time{}
					close(done)
				}
				g.mu.Unlock()
			}
		}()
		wait := time.Duration(0)
		if fromStore {
			wait = groupBuildWait
		} else {
			var gone bool
			if proxies, gone = h.currentProxies(group, proxies); gone {
				g.mu.Lock()
				defer g.mu.Unlock()
				// The group was deleted: let the rebuild loop forget it.
				g.lastUsed = time.Time{}
				g.flight = nil
				closed = true
				close(done)
				return
			}
		}
		part := h.buildGroupProxyPart(proxies, fromStore, interval/4, wait)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.part, g.partKey = part, key
		g.builtAt = time.Now()
		if fromStore {
			g.builtAt = time.Time{}
		}
		g.flight = nil
		closed = true
		close(done)
	}()
	return done
}

// currentProxies reads group and its proxy members again, keeping the members
// that still are online Helm proxies. gone reports that the group itself no
// longer exists. A lookup that fails for another reason keeps what the last
// request saw: a database hiccup is not a deleted repository.
func (h *Handler) currentProxies(group *domain.Repository, proxies []*domain.Repository) (current []*domain.Repository, gone bool) {
	ctx, cancel := context.WithTimeout(context.Background(), memberLookupTimeout)
	defer cancel()
	g, err := h.deps.Repos.Get(ctx, group.Name)
	switch {
	case err != nil && !errors.Is(err, repository.ErrNotFound):
		return proxies, false
	case g == nil || g.ID != group.ID:
		return nil, true
	}
	for _, p := range proxies {
		fresh, err := h.deps.Repos.Get(ctx, p.Name)
		if err != nil && !errors.Is(err, repository.ErrNotFound) {
			current = append(current, p)
			continue
		}
		if fresh != nil && fresh.ID == p.ID && fresh.Online && fresh.Type == domain.TypeProxy && fresh.Format == p.Format {
			current = append(current, fresh)
		}
	}
	return current, false
}

// anyAge accepts a stored index of any age.
const anyAge = time.Duration(1<<63 - 1)

// buildGroupProxyPart merges the proxy members' catalogs, refreshing the
// stored upstream indexes that are due — or, fromStore, taking them as they
// are. The build is not tied to any request: it fills the copy every later
// request is answered from.
//
// A member is refreshed once its copy is older than its freshness window less
// early, a quarter of the group's interval. Without that slack a copy another
// node confirmed just after this build would be a moment short of due at the
// next one, and the group would lag up to two windows behind upstream.
//
// wait, when positive, bounds how long the build waits for its members: one
// that has not answered by then is left out of this part, as a group leaves
// out a member that does not answer in time (#847). Its refresh goes on, and
// the next build picks it up.
func (h *Handler) buildGroupProxyPart(proxies []*domain.Repository, fromStore bool, early, wait time.Duration) *groupProxyPart {
	type result struct {
		i    int
		snap *indexSnapshot
		err  error
	}
	results := make(chan result, len(proxies))
	sem := make(chan struct{}, groupIndexFetches)
	for i, repo := range proxies {
		go func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			remoteBase, err := repoproxy.RemoteURL(repo)
			if err != nil {
				results <- result{i: i, err: err}
				return
			}
			maxAge := h.indexMaxAge(repo) - early
			if fromStore {
				maxAge = anyAge
			}
			snap, err := h.cachedSnapshot(context.Background(), repo, remoteBase, maxAge)
			results <- result{i: i, snap: snap, err: err}
		}()
	}

	snaps := make([]*indexSnapshot, len(proxies))
	errs := make([]error, len(proxies))
	for i := range errs {
		errs[i] = errMemberTimedOut
	}
	var deadline <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
collect:
	for range proxies {
		select {
		case r := <-results:
			snaps[r.i], errs[r.i] = r.snap, r.err
		case <-deadline:
			break collect
		}
	}

	part := &groupProxyPart{}
	for i, repo := range proxies {
		snap, err := snaps[i], errs[i]
		if snap == nil {
			if part.fault == nil && err != nil {
				part.fault = &groupIndexFault{member: repo.Name, err: err}
			}
			continue
		}
		part.sources = append(part.sources, repo.Name)
		for _, entry := range snap.index.entries {
			for _, chart := range entry.charts {
				if chart.isChart {
					part.charts.add(chart)
				}
			}
		}
	}
	return part
}

// scheduleGroupRebuilds starts the background rebuild loop unless it runs.
func (h *Handler) scheduleGroupRebuilds() {
	gs := h.groups
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if gs.scheduled {
		return
	}
	gs.scheduled = true
	go h.rebuildGroups()
}

// rebuildGroups rebuilds every group index in use once it is older than its
// interval, checking a few times per shortest interval, and stops when no
// group has been asked for in groupIndexIdle.
func (h *Handler) rebuildGroups() {
	next := 10 * time.Millisecond
	for {
		t := time.NewTimer(next)
		select {
		case <-h.groups.stop:
			t.Stop()
			return
		case <-t.C:
		}
		shortest, left := h.rebuildDueGroups()
		if !left {
			return
		}
		next = max(shortest/4, 10*time.Millisecond)
	}
}

// rebuildDueGroups starts the rebuilds that are due and forgets the groups
// nobody asks for any more. It reports the shortest interval among the groups
// left, and whether any is.
func (h *Handler) rebuildDueGroups() (time.Duration, bool) {
	gs := h.groups
	gs.mu.Lock()
	defer gs.mu.Unlock()
	shortest := anyAge
	for id, g := range gs.groups {
		g.mu.Lock()
		switch {
		case time.Since(g.lastUsed) > groupIndexIdle:
			delete(gs.groups, id)
		case g.interval <= 0:
			// A group whose interval is not known yet — it was registered by
			// a request that has not worked out its members' freshness — has
			// nothing to rebuild, and must not shorten the wait: a zero here
			// would make the loop wake every ten milliseconds for the life of
			// the process.
		default:
			shortest = min(shortest, g.interval)
			if g.part != nil && time.Since(g.builtAt) >= g.interval {
				h.startGroupBuildLocked(g, false)
			}
		}
		g.mu.Unlock()
	}
	if len(gs.groups) == 0 {
		gs.scheduled = false
		return 0, false
	}
	return shortest, true
}

// chartList collects chart versions by chart name; the first one added wins
// per name and version.
type chartList struct {
	byName map[string][]encodedChart
	seen   map[string]bool
}

func (l *chartList) add(c encodedChart) {
	if l.byName == nil {
		l.byName = map[string][]encodedChart{}
		l.seen = map[string]bool{}
	}
	key := c.name + "@" + c.version
	if l.seen[key] {
		return
	}
	l.seen[key] = true
	l.byName[c.name] = append(l.byName[c.name], c)
}

func (l *chartList) has(name, version string) bool {
	return l.seen[name+"@"+version]
}

// writeChartIndex writes an index of first's chart versions followed by the
// versions of second that first does not have. second may be nil.
func writeChartIndex(w io.Writer, first, second *chartList, generated time.Time) (int64, error) {
	names := make([]string, 0, len(first.byName))
	for name := range first.byName {
		names = append(names, name)
	}
	if second != nil {
		for name := range second.byName {
			if _, dup := first.byName[name]; !dup {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)

	iw := newIndexWriter(w)
	iw.str(`{"apiVersion":"v1","entries":{`)
	for i, name := range names {
		if i > 0 {
			iw.str(",")
		}
		iw.key(name)
		iw.str("[")
		n := 0
		for _, c := range first.byName[name] {
			if n > 0 {
				iw.str(",")
			}
			iw.bytes(c.raw)
			n++
		}
		if second != nil {
			for _, c := range second.byName[name] {
				if first.has(c.name, c.version) {
					continue
				}
				if n > 0 {
					iw.str(",")
				}
				iw.bytes(c.raw)
				n++
			}
		}
		iw.str("]")
	}
	iw.str(`},"generated":`)
	iw.value(generated.UTC().Format(time.RFC3339))
	iw.str("}\n")
	return iw.finish()
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

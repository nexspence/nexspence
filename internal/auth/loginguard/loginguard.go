// Package loginguard throttles password guessing per account.
//
// It deliberately keys on the username rather than the client address: the
// rate limiter already buckets by IP, and an IP is only as trustworthy as the
// proxy configuration behind it. An attacker rotating addresses still spends
// the same budget against one account.
package loginguard

import (
	"context"
	"strings"
	"sync"
	"time"
)

// entryTTL is how long a quiet account keeps its failure count. Long enough
// that a slow drip of guesses still accumulates, short enough that a user who
// mistyped a password this morning is not penalized tonight.
const entryTTL = 30 * time.Minute

// storeTimeout bounds the writes, which outlive the request that caused them.
const storeTimeout = 5 * time.Second

// detach keeps a client that hangs up from stopping its own failure being
// counted, or a clear being made.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
}

// Policy describes how quickly failures escalate.
type Policy struct {
	// Threshold is how many failures are tolerated before delays begin, so a
	// human fumbling a password is never affected.
	Threshold int
	// BaseDelay is the first penalty; each further failure doubles it.
	BaseDelay time.Duration
	// MaxDelay caps the penalty.
	MaxDelay time.Duration
}

// DefaultPolicy is what the server uses unless configured otherwise: five free
// attempts, then 1s doubling up to 15 minutes.
func DefaultPolicy() Policy {
	return Policy{Threshold: 5, BaseDelay: time.Second, MaxDelay: 15 * time.Minute}
}

type state struct {
	failures     int
	blockedUntil time.Time
	lastSeen     time.Time
	// unshared marks a count the store did not accept: only this node has it.
	unshared bool
}

// Store persists failure state across nodes. Load returns ok=false only when the
// store could not answer; a key it does not hold is ok with zero failures, so
// that a count cleared on one node is cleared for all of them.
type Store interface {
	Load(ctx context.Context, key string) (failures int, blockedUntil time.Time, ok bool)
	Save(ctx context.Context, key string, failures int, blockedUntil time.Time, ttl time.Duration) error
	Delete(ctx context.Context, key string)
}

// Guard tracks consecutive login failures per account. A nil *Guard is a valid
// no-op guard, which is what the server uses when the feature is off.
type Guard struct {
	policy Policy
	store  Store // nil = single-node, in-process only

	mu      sync.Mutex
	entries map[string]*state

	now func() time.Time
}

// New builds a Guard. store may be nil for single-node deployments; when set
// (Redis), the count is shared so an attacker cannot spread attempts across
// nodes to multiply the allowance.
func New(store Store, policy Policy) *Guard {
	return &Guard{
		policy:  policy,
		store:   store,
		entries: make(map[string]*state),
		now:     time.Now,
	}
}

// RetryAfter reports how long the caller must wait before another attempt on
// this account is worth making. Zero means "go ahead".
func (g *Guard) RetryAfter(ctx context.Context, username string) time.Duration {
	if g == nil {
		return 0
	}
	key := normalize(username)
	now := g.now()

	_, blockedUntil := g.load(ctx, key)
	if blockedUntil.After(now) {
		return blockedUntil.Sub(now)
	}
	return 0
}

// RecordFailure counts one failed attempt and extends the penalty window.
func (g *Guard) RecordFailure(ctx context.Context, username string) {
	if g == nil {
		return
	}
	key := normalize(username)
	now := g.now()
	ctx, cancel := detach(ctx)
	defer cancel()

	failures, _ := g.load(ctx, key)
	failures++
	blockedUntil := now.Add(g.penalty(failures))

	// Counted here before the store is asked, so that attempts arriving while a
	// slow store is being written to already see it.
	entry := &state{failures: failures, blockedUntil: blockedUntil, lastSeen: now, unshared: g.store != nil}
	g.mu.Lock()
	g.sweep(now)
	g.entries[key] = entry
	g.mu.Unlock()

	if g.store != nil && g.store.Save(ctx, key, failures, blockedUntil, entryTTL) == nil {
		g.mu.Lock()
		entry.unshared = false
		g.mu.Unlock()
	}
}

// RecordSuccess clears the account's history — the credentials were right, so
// whatever came before was noise rather than an attack in progress.
func (g *Guard) RecordSuccess(ctx context.Context, username string) {
	if g == nil {
		return
	}
	key := normalize(username)

	g.mu.Lock()
	delete(g.entries, key)
	g.mu.Unlock()

	if g.store != nil {
		ctx, cancel := detach(ctx)
		defer cancel()
		g.store.Delete(ctx, key)
	}
}

// penalty returns the wait imposed after the given number of failures.
func (g *Guard) penalty(failures int) time.Duration {
	over := failures - g.policy.Threshold
	if over <= 0 {
		return 0
	}
	d := g.policy.BaseDelay
	for range over - 1 {
		d *= 2
		if d >= g.policy.MaxDelay {
			return g.policy.MaxDelay
		}
	}
	if d > g.policy.MaxDelay {
		return g.policy.MaxDelay
	}
	return d
}

// load reads the shared store first so that HA nodes agree. The in-process map
// answers when there is no store or it cannot be read. A count the store never
// received is added on top of what the store says. Otherwise a key the store
// does not hold has been cleared, possibly on another node, and a local copy of
// it is stale.
func (g *Guard) load(ctx context.Context, key string) (int, time.Time) {
	var (
		failures     int
		blockedUntil time.Time
		answered     bool
	)
	if g.store != nil {
		failures, blockedUntil, answered = g.store.Load(ctx, key)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[key]
	switch {
	case !ok || answered && !e.unshared:
		return failures, blockedUntil
	case !answered:
		return e.failures, e.blockedUntil
	}
	if e.blockedUntil.After(blockedUntil) {
		blockedUntil = e.blockedUntil
	}
	return max(failures, e.failures), blockedUntil
}

// sweep drops entries nobody has touched for entryTTL. Callers hold g.mu.
func (g *Guard) sweep(now time.Time) {
	cutoff := now.Add(-entryTTL)
	for k, e := range g.entries {
		if e.lastSeen.Before(cutoff) {
			delete(g.entries, k)
		}
	}
}

// size reports how many accounts are being tracked in process. Test hook.
func (g *Guard) size() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.entries)
}

func normalize(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

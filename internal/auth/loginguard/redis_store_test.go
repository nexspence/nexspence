package loginguard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKV stands in for redisclient.Client.
type fakeKV struct {
	data   map[string]string
	ttls   map[string]time.Duration
	getErr error
	setErr error
}

func newFakeKV() *fakeKV {
	return &fakeKV{data: map[string]string{}, ttls: map[string]time.Duration{}}
}

func (f *fakeKV) Get(_ context.Context, key string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	v, ok := f.data[key]
	if !ok {
		return "", redis.Nil
	}
	return v, nil
}

func (f *fakeKV) Set(_ context.Context, key, value string, ttl time.Duration) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.data[key] = value
	f.ttls[key] = ttl
	return nil
}

func (f *fakeKV) Del(_ context.Context, key string) error {
	delete(f.data, key)
	return nil
}

func TestRedisStore_RoundTrip(t *testing.T) {
	kv := newFakeKV()
	s := NewRedisStore(kv)
	ctx := context.Background()
	until := time.Unix(1_700_000_123, 0)

	s.Save(ctx, "alice", 7, until, 30*time.Minute)

	failures, blockedUntil, ok := s.Load(ctx, "alice")
	require.True(t, ok)
	assert.Equal(t, 7, failures)
	assert.True(t, blockedUntil.Equal(until), "got %v want %v", blockedUntil, until)
	assert.Equal(t, 30*time.Minute, kv.ttls[redisKey("alice")])
}

func TestRedisStore_MissingKey(t *testing.T) {
	s := NewRedisStore(newFakeKV())
	failures, _, ok := s.Load(context.Background(), "nobody")
	assert.True(t, ok, "a missing key is an answer, not a failure to answer")
	assert.Zero(t, failures)
}

// Redis being unreachable must not lock everyone out, nor blow up the login
// path — the guard falls back to its in-process count.
func TestRedisStore_ErrorIsNotFatal(t *testing.T) {
	kv := newFakeKV()
	kv.getErr = errors.New("connection refused")
	kv.setErr = errors.New("connection refused")
	s := NewRedisStore(kv)
	ctx := context.Background()

	s.Save(ctx, "alice", 3, time.Now(), time.Minute) // must not panic
	_, _, ok := s.Load(ctx, "alice")
	assert.False(t, ok)
}

func TestRedisStore_CorruptValueIgnored(t *testing.T) {
	kv := newFakeKV()
	kv.data[redisKey("alice")] = "garbage"
	s := NewRedisStore(kv)

	_, _, ok := s.Load(context.Background(), "alice")
	assert.False(t, ok, "an unparsable value must read as absent, not as zero failures")
}

func TestRedisStore_Delete(t *testing.T) {
	kv := newFakeKV()
	s := NewRedisStore(kv)
	ctx := context.Background()

	s.Save(ctx, "alice", 4, time.Now().Add(time.Minute), time.Minute)
	s.Delete(ctx, "alice")

	failures, _, ok := s.Load(ctx, "alice")
	assert.True(t, ok)
	assert.Zero(t, failures)
}

// The shared store is what stops an attacker spreading guesses across HA nodes
// to multiply the allowance.
func TestGuard_SharedStoreCountsAcrossNodes(t *testing.T) {
	kv := newFakeKV()
	ctx := context.Background()
	policy := Policy{Threshold: 3, BaseDelay: time.Second, MaxDelay: time.Minute}

	nodeA := New(NewRedisStore(kv), policy)
	nodeB := New(NewRedisStore(kv), policy)

	for range 2 {
		nodeA.RecordFailure(ctx, "alice")
	}
	require.Zero(t, nodeB.RetryAfter(ctx, "alice"))

	nodeB.RecordFailure(ctx, "alice")
	nodeB.RecordFailure(ctx, "alice")

	assert.Positive(t, nodeA.RetryAfter(ctx, "alice"),
		"the fourth failure was on another node, but the budget is shared")
}

// Clearing an account on one node, as a successful login or a password reset
// does, must not leave another node refusing it from its own copy of the count.
func TestGuard_ClearingOnOneNodeClearsTheOthers(t *testing.T) {
	kv := newFakeKV()
	ctx := context.Background()
	policy := Policy{Threshold: 1, BaseDelay: time.Minute, MaxDelay: time.Hour}
	nodeA := New(NewRedisStore(kv), policy)
	nodeB := New(NewRedisStore(kv), policy)

	nodeA.RecordFailure(ctx, "alice")
	nodeA.RecordFailure(ctx, "alice")
	require.Positive(t, nodeA.RetryAfter(ctx, "alice"))

	nodeB.RecordSuccess(ctx, "alice")

	assert.Zero(t, nodeA.RetryAfter(ctx, "alice"))
}

// A Redis that can be read but not written (full, or a read-only replica) has no
// key for an account, which must not switch the throttle off.
func TestGuard_UnwritableStoreStillThrottles(t *testing.T) {
	kv := newFakeKV()
	kv.setErr = errors.New("OOM command not allowed")
	ctx := context.Background()
	g := New(NewRedisStore(kv), Policy{Threshold: 1, BaseDelay: time.Minute, MaxDelay: time.Hour})

	g.RecordFailure(ctx, "alice")
	g.RecordFailure(ctx, "alice")

	assert.Positive(t, g.RetryAfter(ctx, "alice"))
}

// The count must keep rising when Redis still holds an older one that it no
// longer lets us overwrite.
func TestGuard_UnwritableStoreKeepsCounting(t *testing.T) {
	kv := newFakeKV()
	ctx := context.Background()
	g := New(NewRedisStore(kv), Policy{Threshold: 2, BaseDelay: time.Minute, MaxDelay: time.Hour})

	g.RecordFailure(ctx, "alice")
	kv.setErr = errors.New("OOM command not allowed")
	g.RecordFailure(ctx, "alice")
	g.RecordFailure(ctx, "alice")

	assert.Positive(t, g.RetryAfter(ctx, "alice"))
}

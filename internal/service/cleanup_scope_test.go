package service_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/service"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// staleSpy records what each staleness scan was limited to.
type staleSpy struct {
	*testutil.AssetRepo
	repoNames [][]string
	prefixes  []string
}

func (s *staleSpy) ListStale(_ context.Context, _ string, repoNames []string, _, _ int, pathPrefix, _ string, _, _ int) ([]domain.Asset, error) {
	s.repoNames = append(s.repoNames, repoNames)
	s.prefixes = append(s.prefixes, pathPrefix)
	return nil, nil
}

func scopedService(scope domain.CleanupScope, spy *staleSpy, repos ...*domain.Repository) *service.CleanupService {
	policies := testutil.NewCleanupPolicyRepo(&domain.CleanupPolicy{
		ID: "p", Name: "p", Enabled: true, Format: "*", Criteria: map[string]any{}, Scope: scope,
	})
	return service.NewCleanupService(policies, testutil.NewRepoRepo(repos...), spy,
		testutil.NewBlobStoreRepo(), testutil.NewBlobStore(), nopLog())
}

func TestCleanupScope_RunAndPreviewUseTheSameTargets(t *testing.T) {
	// "attached" holds the policy too: a scope that names repositories wins.
	attached := &domain.Repository{ID: "r3", Name: "attached", CleanupPolicyIDs: []string{"p"}}
	spy := &staleSpy{AssetRepo: testutil.NewAssetRepo()}
	svc := scopedService(domain.CleanupScope{RepositoryNames: []string{"one", "two"}, PathPrefix: "/releases/"}, spy, attached)

	_, err := svc.RunPolicyResult(context.Background(), "p")
	require.NoError(t, err)
	_, err = svc.PreviewPolicy(context.Background(), "p")
	require.NoError(t, err)

	assert.Equal(t, [][]string{{"one", "two"}, {"one", "two"}}, spy.repoNames)
	assert.Equal(t, []string{"/releases/", "/releases/"}, spy.prefixes)
}

// An empty repository list means "no filter" to ListStale, so a preview of a
// policy with no target must not scan at all.
func TestCleanupScope_PreviewWithoutTargetsScansNothing(t *testing.T) {
	spy := &staleSpy{AssetRepo: testutil.NewAssetRepo()}
	svc := scopedService(domain.CleanupScope{}, spy)

	res, err := svc.PreviewPolicy(context.Background(), "p")
	require.NoError(t, err)

	assert.Empty(t, spy.repoNames)
	assert.Zero(t, res.TotalCount)
	assert.NotNil(t, res.Assets)
}

// A path prefix without targets narrows the attached repositories: ignoring it
// would delete from all of them.
func TestCleanupScope_PathPrefixNarrowsAttachedRepositories(t *testing.T) {
	attached := &domain.Repository{ID: "r1", Name: "attached", CleanupPolicyIDs: []string{"p"}}
	spy := &staleSpy{AssetRepo: testutil.NewAssetRepo()}
	svc := scopedService(domain.CleanupScope{PathPrefix: "/tmp/"}, spy, attached)

	_, err := svc.RunPolicyResult(context.Background(), "p")
	require.NoError(t, err)
	_, err = svc.PreviewPolicy(context.Background(), "p")
	require.NoError(t, err)

	assert.Equal(t, [][]string{{"attached"}, {"attached"}}, spy.repoNames)
	assert.Equal(t, []string{"/tmp/", "/tmp/"}, spy.prefixes)
}

// Criteria and scope can each carry a path prefix; neither may widen the other.
func TestCleanupScope_BothPathPrefixesApply(t *testing.T) {
	cases := []struct {
		name, criteria, scope string
		want                  []string
	}{
		{"narrower criteria", "/releases/old/", "/releases/", []string{"/releases/old/"}},
		{"narrower scope", "/releases/", "/releases/old/", []string{"/releases/old/"}},
		{"disjoint", "/releases/", "/tmp/", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policies := testutil.NewCleanupPolicyRepo(&domain.CleanupPolicy{
				ID: "p", Name: "p", Enabled: true, Format: "*",
				Criteria: map[string]any{"pathPrefix": tc.criteria},
				Scope:    domain.CleanupScope{RepositoryName: "one", PathPrefix: tc.scope},
			})
			spy := &staleSpy{AssetRepo: testutil.NewAssetRepo()}
			svc := service.NewCleanupService(policies, testutil.NewRepoRepo(), spy,
				testutil.NewBlobStoreRepo(), testutil.NewBlobStore(), nopLog())

			res, err := svc.RunPolicyResult(context.Background(), "p")
			require.NoError(t, err)

			assert.Equal(t, tc.want, spy.prefixes)
			assert.Equal(t, tc.want == nil, res.Skipped)
			if res.Skipped {
				assert.Contains(t, res.SkippedReason, "do not overlap")
			}
		})
	}
}

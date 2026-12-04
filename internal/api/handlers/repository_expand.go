package handlers

import (
	"context"
	"errors"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/repository"
)

// expandGroupMemberRepoNames returns member repository names when name refers to a group
// repository; otherwise a single-element slice with the original name.
// Group repos do not store components — metadata lives on members.
// It also returns the group repository when name refers to one (nil otherwise),
// so callers can scope privilege checks to the group as a whole.
func expandGroupMemberRepoNames(ctx context.Context, repos repository.RepositoryRepo, name string) ([]string, *domain.Repository, error) {
	if name == "" {
		return nil, nil, nil
	}
	rep, err := repos.Get(ctx, name)
	if errors.Is(err, repository.ErrNotFound) {
		return []string{name}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if rep.Type != domain.TypeGroup {
		return []string{name}, nil, nil
	}
	return domain.GroupMemberNames(rep), rep, nil
}

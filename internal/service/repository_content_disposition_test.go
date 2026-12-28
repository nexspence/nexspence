package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/service"
)

func TestRepositoryService_ContentDisposition(t *testing.T) {
	for _, tc := range []struct {
		name     string
		format   domain.RepoFormat
		repoType domain.RepoType
		value    any
		wantErr  bool
	}{
		{"inline hosted raw", domain.FormatRaw, domain.TypeHosted, "inline", false},
		{"attachment hosted raw", domain.FormatRaw, domain.TypeHosted, "attachment", false},
		{"null is unset", domain.FormatRaw, domain.TypeHosted, nil, false},
		{"unknown value", domain.FormatRaw, domain.TypeHosted, "INLINE", true},
		{"not a string", domain.FormatRaw, domain.TypeHosted, true, true},
		{"other format", domain.FormatNPM, domain.TypeHosted, "inline", true},
		{"group", domain.FormatRaw, domain.TypeGroup, "inline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := map[string]any{domain.ContentDispositionKey: tc.value}
			err := newRepoService().Create(ctx, &domain.Repository{
				Name: "r", Format: tc.format, Type: tc.repoType, FormatConfig: cfg,
			})
			if got := errors.Is(err, service.ErrInvalidInput); got != tc.wantErr {
				t.Fatalf("Create = %v, wantErr %v", err, tc.wantErr)
			}

			if tc.repoType == domain.TypeGroup {
				return
			}
			svc := newRepoService()
			if err := svc.Create(ctx, &domain.Repository{Name: "r", Format: tc.format, Type: tc.repoType}); err != nil {
				t.Fatal(err)
			}
			_, err = svc.Update(ctx, "r", &domain.Repository{Online: true, FormatConfig: cfg})
			if got := errors.Is(err, service.ErrInvalidInput); got != tc.wantErr {
				t.Fatalf("Update = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

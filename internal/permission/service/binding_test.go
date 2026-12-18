package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// stubComponentBindingStore records what BindingService.Create persisted so a
// test can assert that a rejected group path never reached the store (the
// hub's platform-binding tests use the same "不碰 repo" assertion).
type stubComponentBindingStore struct {
	created []*models.ComponentRoleBinding
	deleted []uuid.UUID
}

func (s *stubComponentBindingStore) Create(b *models.ComponentRoleBinding) error {
	s.created = append(s.created, b)
	return nil
}

func (s *stubComponentBindingStore) Delete(id uuid.UUID) error {
	s.deleted = append(s.deleted, id)
	return nil
}

func (s *stubComponentBindingStore) ListByComponentID(uuid.UUID) ([]models.ComponentRoleBinding, error) {
	return nil, nil
}

func (s *stubComponentBindingStore) ListMatching(uuid.UUID, string, []string) ([]models.ComponentRoleBinding, error) {
	return nil, nil
}

func newBindingServiceForTest(store ComponentBindingStore) *BindingService {
	return NewBindingService(store, nil, nil, nil, nil, nil)
}

// TestBindingCreate_GroupResolvesKCIDOrFailClosed mirrors
// TestPlatformBindingCreate_GroupResolvesKCIDOrFailClosed for the component
// grant path. #55 made group resolution fail-closed at write time; this test
// pins that BindingService.Create itself honours it: the KC group id is
// written before the row is persisted, and a missing resolver / unreachable
// Keycloak / unknown group all reject the write with zero rows stored.
func TestBindingCreate_GroupResolvesKCIDOrFailClosed(t *testing.T) {
	base := func() *models.ComponentRoleBinding {
		return &models.ComponentRoleBinding{
			SubjectType: SubjectTypeGroup, SubjectID: "/team-a", ComponentID: uuid.New(),
		}
	}

	t.Run("resolved id is written before the row is stored", func(t *testing.T) {
		store := &stubComponentBindingStore{}
		svc := newBindingServiceForTest(store)
		resolver := &stubGroupResolver{ids: map[string]string{"/team-a": "kc-team-a"}}
		svc.SetGroupIDResolver(resolver)

		in := base()
		if err := svc.Create(context.Background(), in); err != nil {
			t.Fatalf("应通过，实际 %v", err)
		}
		if len(resolver.calls) != 1 || resolver.calls[0] != "/team-a" {
			t.Fatalf("resolver 调用 = %v，期望恰好一次 /team-a", resolver.calls)
		}
		if in.SubjectKCID != "kc-team-a" {
			t.Fatalf("subject_kc_id = %q，期望 kc-team-a", in.SubjectKCID)
		}
		if len(store.created) != 1 || store.created[0] != in {
			t.Fatalf("应写入 1 行且为同一对象，实际 %d 行", len(store.created))
		}
		if store.created[0].SubjectKCID != "kc-team-a" {
			t.Fatalf("落库行的 subject_kc_id = %q，期望 kc-team-a（须先解析再写）", store.created[0].SubjectKCID)
		}
	})

	cases := []struct {
		name     string
		resolver GroupIDResolver
		wantCode string
	}{
		{"resolver not configured", nil, "ERR.10503040"},
		{"identity provider unreachable", &stubGroupResolver{err: errors.New("connection refused")}, "ERR.10502041"},
		{"group does not exist", &stubGroupResolver{}, "ERR.10404042"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubComponentBindingStore{}
			svc := newBindingServiceForTest(store)
			svc.SetGroupIDResolver(tc.resolver)

			in := base()
			if got := errCode(t, svc.Create(context.Background(), in)); got != tc.wantCode {
				t.Fatalf("错误码 = %s，期望 %s", got, tc.wantCode)
			}
			if len(store.created) != 0 || in.SubjectKCID != "" {
				t.Fatalf("fail-closed 被破坏：写库 %d 行，subject_kc_id=%q", len(store.created), in.SubjectKCID)
			}
		})
	}
}

// TestBindingCreate_UserSubjectSkipsResolver: a user grant is keyed on the
// Keycloak `sub` directly; the group resolver must not be consulted and the
// subject_kc_id column must stay empty for user rows.
func TestBindingCreate_UserSubjectSkipsResolver(t *testing.T) {
	store := &stubComponentBindingStore{}
	svc := newBindingServiceForTest(store)
	// A resolver that would fail if called: any call proves the branch is wrong.
	resolver := &stubGroupResolver{err: errors.New("must not be called")}
	svc.SetGroupIDResolver(resolver)

	in := &models.ComponentRoleBinding{
		SubjectType: SubjectTypeUser, SubjectID: "sub-1", ComponentID: uuid.New(),
	}
	if err := svc.Create(context.Background(), in); err != nil {
		t.Fatalf("用户授权应通过，实际 %v", err)
	}
	if len(resolver.calls) != 0 {
		t.Fatalf("用户主体不应调用组 resolver，实际调用了 %v", resolver.calls)
	}
	if in.SubjectKCID != "" {
		t.Fatalf("用户行 subject_kc_id 应为空，实际 %q", in.SubjectKCID)
	}
	if len(store.created) != 1 {
		t.Fatalf("应写入 1 行，实际 %d", len(store.created))
	}
}

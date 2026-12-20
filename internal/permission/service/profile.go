package service

import (
	"context"
	"errors"
	"strings"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
)

// ProfileDirectory is the narrow Keycloak capability /me/profile needs: write
// the caller's own firstName / lastName / email. Extracted as an interface so
// handler tests inject fakes without a live Keycloak.
type ProfileDirectory interface {
	UpdateUserProfile(ctx context.Context, id string, in keycloak.UserPatch) error
}

// ProfileService serves PUT /me/profile: an authenticated user edits their own
// display name and email. The subject is always the token `sub` — the body
// carries no user id, so there is no way to edit someone else.
//
// The identity source of truth is Keycloak (hub stores no user table), so the
// write is delegated to the Keycloak Admin API on the caller's behalf.
type ProfileService struct {
	dir ProfileDirectory
}

func NewProfileService(dir ProfileDirectory) *ProfileService { return &ProfileService{dir: dir} }

// ProfileUpdateInput is the PUT /me/profile body.
type ProfileUpdateInput struct {
	// Name is the display name; hub splits it into Keycloak firstName / lastName.
	Name string `json:"name"`
	// Email becomes the login email; Keycloak enforces realm-wide uniqueness.
	Email string `json:"email"`
}

// Update validates, splits the display name, and writes through to Keycloak.
// Validation happens here rather than in the handler so the rules are unit-
// testable without gin.
func (s *ProfileService) Update(subject string, in ProfileUpdateInput) error {
	name := strings.TrimSpace(in.Name)
	email := strings.TrimSpace(in.Email)
	if subject == "" {
		return common.DomainErrorWithReasons(common.KindAuth, 400, 20,
			"missing subject", "令牌缺少 sub，无法确定要修改哪个用户")
	}
	if name == "" {
		return common.DomainErrorWithReasons(common.KindAuth, 400, 21,
			"name required", "姓名不能为空")
	}
	if email == "" || !strings.Contains(email, "@") || strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@") {
		return common.DomainErrorWithReasons(common.KindAuth, 400, 22,
			"invalid email", "邮箱格式不正确")
	}
	first, last := splitDisplayName(name)
	err := s.dir.UpdateUserProfile(context.Background(), subject, keycloak.UserPatch{
		Email:     &email,
		FirstName: &first,
		LastName:  &last,
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, keycloak.ErrNotFound):
		// sub 来自已验证令牌却在 KC 里找不到：身份源与令牌不一致，不是用户能修的。
		return common.DomainErrorWithReasons(common.KindAuth, 404, 23,
			"user not found in identity provider", "身份源中找不到该用户，请联系平台管理员")
	case errors.Is(err, keycloak.ErrConflict):
		return common.DomainErrorWithReasons(common.KindAuth, 409, 24,
			"email already in use", "该邮箱已被其他用户使用")
	default:
		// KC 不可达 / 5xx：是上游故障，不是客户端错误。
		return common.DomainErrorWithReasons(common.KindAuth, 502, 25,
			"identity provider unreachable", "身份源暂时不可用，请稍后重试")
	}
}

// splitDisplayName maps a single display-name string onto Keycloak's
// firstName / lastName pair. Keycloak's token endpoint rejects grants for users
// missing either field, so lastName must never be empty: a single-word name
// becomes firstName = lastName = word. The last whitespace-separated token is
// the family name (fits "张 三" / "Ada Lovelace" alike); everything before it
// is the given name.
func splitDisplayName(name string) (first, last string) {
	parts := strings.Fields(name)
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return parts[0], parts[0]
	default:
		return strings.Join(parts[:len(parts)-1], " "), parts[len(parts)-1]
	}
}

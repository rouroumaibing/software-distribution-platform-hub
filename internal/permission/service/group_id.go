package service

// Group binding identity (安全加固 B4 根治). A group binding is keyed on the
// Keycloak group id (subject_kc_id); subject_id keeps the human-readable path
// for display only. Resolution happens when the binding is created, so the row
// is id-keyed from its first moment: there is no path-matching window in which
// a same-name group recreated in Keycloak could inherit the grant, and a path
// that does not resolve is rejected instead of being stored as a half-named
// row.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// GroupIDResolver is the narrow KC capability binding creation needs: resolve
// a full group path to the current KC group id.
type GroupIDResolver interface {
	GetGroupByName(ctx context.Context, path string) (string, error)
}

// resolveGroupKCID resolves the KC group id for a group-path subject and
// writes it into kcID. It fails closed: no resolver wired, a path Keycloak
// does not know, or an unreachable Keycloak all reject the write rather than
// storing a path-keyed row.
func resolveGroupKCID(ctx context.Context, r GroupIDResolver, kcID *string, path string) error {
	if r == nil {
		return common.DomainError(common.KindPermission, http.StatusServiceUnavailable, 40,
			"group resolver not configured: cannot create a group binding")
	}
	id, err := r.GetGroupByName(ctx, path)
	if err != nil {
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusBadGateway, 41,
			"cannot resolve group in identity provider",
			fmt.Sprintf("group %q: %v", path, err))
	}
	if id == "" {
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusNotFound, 42,
			"group not found in identity provider",
			fmt.Sprintf("group %q does not exist", path))
	}
	*kcID = id
	return nil
}

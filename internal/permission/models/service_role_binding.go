package models

import (
	"time"

	"github.com/google/uuid"
)

// ServiceRoleBinding grants the admin role to a subject on a service group or
// a service (shared/features/service-group.md §2.3). One table carries both
// levels: the two grants are identical in subject / role / expiry shape, so a
// second table would only duplicate the columns.
//
// Subject and expiry semantics mirror ComponentRoleBinding exactly:
//   - SubjectType/SubjectID : `user` (Keycloak sub) | `group` (display path).
//   - SubjectKCID           : KC group id — the only key a group grant
//     matches on; written at creation so a recreated same-name group never
//     inherits the grant.
//   - ExpiresAt             : NULL = permanent; an expired row is filtered in
//     ListMatching and is never a permission source.
//
// OrgID is denormalized at write time (service_groups.org_id) so per-org
// queries do not join; it follows the group when the group changes org
// (§3.5 cascade).
type ServiceRoleBinding struct {
	ID           uuid.UUID  `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	ResourceType string     `gorm:"size:16;not null;index:idx_srb_scope;uniqueIndex:idx_srb_unique" json:"resourceType"` // service_group | service
	ResourceID   uuid.UUID  `gorm:"type:uuid;not null;index:idx_srb_scope;uniqueIndex:idx_srb_unique" json:"resourceId"`
	OrgID        *uuid.UUID `gorm:"type:uuid;index" json:"orgId,omitempty"`
	SubjectType  string     `gorm:"size:16;not null;uniqueIndex:idx_srb_unique" json:"subjectType"`
	SubjectID    string     `gorm:"size:256;not null;index;uniqueIndex:idx_srb_unique" json:"subjectId"`
	SubjectKCID  string     `gorm:"size:64;index" json:"-"`
	Role         string     `gorm:"size:16;not null;default:admin" json:"role"`
	GrantedBy    *string    `gorm:"size:128" json:"grantedBy,omitempty"`
	GrantedAt    time.Time  `gorm:"not null;default:now()" json:"grantedAt"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
}

func (ServiceRoleBinding) TableName() string { return "service_role_bindings" }

// Service binding resource types.
const (
	ServiceBindingGroup   = "service_group"
	ServiceBindingService = "service"
)

// Service binding role: first release has admin only.
const ServiceBindingRoleAdmin = "admin"

// GetID exposes the primary key to common.EchoCreated.
func (b ServiceRoleBinding) GetID() uuid.UUID { return b.ID }

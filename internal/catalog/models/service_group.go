package models

import (
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// ServiceGroup is the root node of the service tree and an independent
// resource (shared/features/service-group.md §2.1). It belongs to exactly one
// Org via OrgID; one Org may own many groups. Orgs are the isolation boundary,
// groups are where services (and shared variable groups) live.
//
// No soft delete: the search JOIN on this table does not filter deleted_at
// (the column does not exist), matching the former service_trees contract.
type ServiceGroup struct {
	common.BaseNoSoftDelete
	OrgID       uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_service_groups_org_name,priority:1" json:"orgId"`
	Name        string    `gorm:"size:128;not null;uniqueIndex:idx_service_groups_org_name,priority:2" json:"name"`
	Description string    `gorm:"size:512" json:"description,omitempty"`
}

func (ServiceGroup) TableName() string { return "service_groups" }

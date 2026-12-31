package common

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Base is embedded by tables that support soft delete: orgs, services,
// components, pipelines, credentials, pipeline_stages and
// pipeline_task_templates. Deleting a row here should never cascade-delete
// run history, so these use GORM's soft delete instead of a hard DELETE.
//
// (`users` is intentionally absent: hub persists no identities at all —
// subjects come from token claims, per ACCOUNT-PERMISSION-MODEL D3.)
//
// 软删表若带唯一约束，必须写成 `where deleted_at is null` 的 partial unique
// index（pipelines / pipeline_stages / pipeline_task_templates 同此手法）：
// 一条不含 deleted_at 的 unique 会让已删行把名字永久占住，重建同名直接 500。
type Base struct {
	ID        uuid.UUID      `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
	DeletedAt gorm.DeletedAt `gorm:"index" json:"-"`
}

// GetID lets generic handlers read the primary key off any model that embeds
// Base, without reflection. RegisterCRUD uses it to re-read the persisted row
// after a write.
func (b Base) GetID() uuid.UUID { return b.ID }

// BaseNoSoftDelete is embedded by tables without soft delete: service_groups,
// environments, environment_groups, pipeline_task_templates, and every run
// history table. These are hard-deleted, so a table here that can be
// orphaned by a soft-deleted parent has no self-marking column — its queries
// must join the parent and filter on the parent's deleted_at.
type BaseNoSoftDelete struct {
	ID        uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// GetID mirrors Base.GetID for models that embed BaseNoSoftDelete.
func (b BaseNoSoftDelete) GetID() uuid.UUID { return b.ID }

package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
)

// ComponentRepository embeds the generic CRUD repository and adds
// component-specific queries.
type ComponentRepository struct {
	*common.Repository[models.Component]
}

func NewComponentRepository(db *gorm.DB) *ComponentRepository {
	return &ComponentRepository{common.NewRepository[models.Component](db)}
}

// FindByServiceID lists every component under a given service.
func (r *ComponentRepository) FindByServiceID(serviceID uuid.UUID, p common.Pagination) ([]models.Component, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Where("service_id = ?", serviceID)
	})
}

// ComponentListItem is the denormalized row shape of the global component
// list: the component's own identity plus the service / org names the
// console renders as its breadcrumb. Joined in one query so the caller does
// not need a per-row service-tree lookup.
type ComponentListItem struct {
	ID          uuid.UUID `json:"id"`
	Key         string    `json:"key"`
	Name        string    `json:"name"`
	ServiceID   uuid.UUID `json:"serviceId"`
	ServiceName string    `json:"serviceName"`
	OrgID       uuid.UUID `json:"orgId"`
	OrgName     string    `json:"orgName"`
}

// ComponentListOpts carries the optional filters of the global component
// list. A nil uuid means "no filter on this dimension".
type ComponentListOpts struct {
	OrgID     *uuid.UUID
	ServiceID *uuid.UUID
}

// FindAll lists components across every service with their service / org
// names, optionally narrowed to one org or one service. Ordered by org name,
// service name, component name so the console breadcrumb reads naturally.
func (r *ComponentRepository) FindAll(opts ComponentListOpts, p common.Pagination) ([]ComponentListItem, int64, error) {
	var items []ComponentListItem
	var total int64
	q := r.DB.Table("components c").
		Select("c.id, c.key, c.name, c.service_id, s.name AS service_name, st.org_id, o.name AS org_name").
		Joins("JOIN services s ON s.id = c.service_id").
		Joins("JOIN service_trees st ON st.id = s.service_tree_id").
		Joins("JOIN orgs o ON o.id = st.org_id")
	if opts.OrgID != nil {
		q = q.Where("st.org_id = ?", *opts.OrgID)
	}
	if opts.ServiceID != nil {
		q = q.Where("c.service_id = ?", *opts.ServiceID)
	}
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := q.Order("o.name, s.name, c.name").Offset(p.Offset()).Limit(p.Limit()).Scan(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetOrgID resolves the org a component belongs to via
// component → service → service_tree. Used to denormalize org_id onto
// RBAC rows (DATA-MODEL §7).
//
// G-10：用 database/sql 的 Row().Scan 而非 GORM 的 Raw().Scan(&uuid.UUID)。
// GORM 对非 struct/基本类型的 dest 走自己的反射扫描路径，把 uuid.UUID
// （[16]byte 数组）按 uint8 元素处理，postgres uuid 列恒报
// "Scan error ... unsupported Scan, storing driver.Value type <nil> into
// *uint8"（每次触发审批 seed 都会命中 → pipeline_approvals 恒 0 行，
// 通知/审计/超时三链路全断）。database/sql 的 Row().Scan 则可正确落值：
// uuid.UUID 实现了 sql.Scanner，驱动返回的 string/[]byte 都能正确落进 [16]byte。
func (r *ComponentRepository) GetOrgID(componentID uuid.UUID) (uuid.UUID, error) {
	var orgID uuid.UUID
	row := r.DB.Raw(`
		SELECT st.org_id FROM components c
		JOIN services s ON s.id = c.service_id
		JOIN service_trees st ON st.id = s.service_tree_id
		WHERE c.id = ?`, componentID).Row()
	if err := row.Scan(&orgID); err != nil {
		return uuid.Nil, err
	}
	return orgID, nil
}

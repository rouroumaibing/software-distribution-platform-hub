package main

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	artifactmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/cascade"
	catalogmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	compmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	envmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	orgmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// pgCascadeDB opens RUN_REPO_TEST_DSN and migrates the ownership chain the
// §3.5 cascade rewrites. Cleanup hard-deletes ONLY the rows this suite seeded
// (by id, Unscoped). Never a table-wide DELETE: the DSN may point at a
// database that holds real data.
func pgCascadeDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("RUN_REPO_TEST_DSN")
	if dsn == "" {
		t.Skip("RUN_REPO_TEST_DSN not set — Postgres-backed cascade semantics test skipped")
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	if err := gdb.AutoMigrate(
		&orgmodels.Org{}, &catalogmodels.ServiceGroup{}, &catalogmodels.Service{},
		&compmodels.Component{}, &compmodels.ComponentEnvConfig{}, &compmodels.ComponentChartValues{},
		&envmodels.Environment{}, &pipelinemodels.Pipeline{}, &pipelinemodels.PipelineStage{},
		&pipelinemodels.PipelineTaskTemplate{}, &artifactmodels.Artifact{},
		&runmodels.PipelineRun{}, &runmodels.PipelineApproval{},
		&permmodels.ComponentRoleBinding{}, &permmodels.ServiceRoleBinding{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return gdb
}

type cascadeSeed struct {
	orgIDs       []uuid.UUID
	groupIDs     []uuid.UUID
	serviceIDs   []uuid.UUID
	componentIDs []uuid.UUID
	pipelineIDs  []uuid.UUID
	runIDs       []uuid.UUID
	approvalIDs  []uuid.UUID
	srbIDs       []uuid.UUID
	crbIDs       []uuid.UUID
}

func (s *cascadeSeed) cleanup(gdb *gorm.DB) {
	gdb.Unscoped().Where("id IN ?", s.approvalIDs).Delete(&runmodels.PipelineApproval{})
	gdb.Unscoped().Where("id IN ?", s.runIDs).Delete(&runmodels.PipelineRun{})
	gdb.Unscoped().Where("id IN ?", s.pipelineIDs).Delete(&pipelinemodels.Pipeline{})
	gdb.Unscoped().Where("id IN ?", s.crbIDs).Delete(&permmodels.ComponentRoleBinding{})
	gdb.Unscoped().Where("id IN ?", s.srbIDs).Delete(&permmodels.ServiceRoleBinding{})
	gdb.Unscoped().Where("id IN ?", s.componentIDs).Delete(&compmodels.Component{})
	gdb.Unscoped().Where("id IN ?", s.serviceIDs).Delete(&catalogmodels.Service{})
	gdb.Unscoped().Where("id IN ?", s.groupIDs).Delete(&catalogmodels.ServiceGroup{})
	gdb.Unscoped().Where("id IN ?", s.orgIDs).Delete(&orgmodels.Org{})
}

// seedCascadeTree builds org → group → service → component → pipeline. Rows
// in the denormalized tables are stamped with the group's ORIGINAL org; the
// tests then move the group to the other org and assert every stamped column
// followed it.
func seedCascadeTree(t *testing.T, gdb *gorm.DB) (*cascadeSeed, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	seed := &cascadeSeed{}
	orgA, orgB := uuid.New(), uuid.New()
	for _, o := range []uuid.UUID{orgA, orgB} {
		tag := o.String()[:8]
		if err := gdb.Create(&orgmodels.Org{Base: common.Base{ID: o}, Name: "org-" + tag, Slug: "slug-" + tag}).Error; err != nil {
			t.Fatalf("seed org: %v", err)
		}
	}
	seed.orgIDs = []uuid.UUID{orgA, orgB}
	group := &catalogmodels.ServiceGroup{BaseNoSoftDelete: common.BaseNoSoftDelete{ID: uuid.New()}, OrgID: orgA, Name: "g-" + uuid.NewString()[:8]}
	if err := gdb.Create(group).Error; err != nil {
		t.Fatalf("seed group: %v", err)
	}
	seed.groupIDs = []uuid.UUID{group.ID}
	svc := &catalogmodels.Service{Base: common.Base{ID: uuid.New()}, ServiceGroupID: group.ID, Key: "k-" + uuid.NewString()[:8], Name: "s-" + uuid.NewString()[:8]}
	if err := gdb.Create(svc).Error; err != nil {
		t.Fatalf("seed service: %v", err)
	}
	seed.serviceIDs = []uuid.UUID{svc.ID}
	comp := &compmodels.Component{Base: common.Base{ID: uuid.New()}, ServiceID: svc.ID, Key: "k-" + uuid.NewString()[:8], Name: "c-" + uuid.NewString()[:8], RepoURL: "https://example.invalid/repo.git"}
	if err := gdb.Create(comp).Error; err != nil {
		t.Fatalf("seed component: %v", err)
	}
	seed.componentIDs = []uuid.UUID{comp.ID}
	pl := &pipelinemodels.Pipeline{Base: common.Base{ID: uuid.New()}, ComponentID: comp.ID, Name: "p-" + uuid.NewString()[:8]}
	if err := gdb.Create(pl).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	seed.pipelineIDs = []uuid.UUID{pl.ID}
	return seed, group.ID, svc.ID, comp.ID
}

// Moving a service group to another org must rewrite the denormalized org_id
// on all four tables that stamped it at write time, and must leave rows that
// belong to a different group untouched.
func TestCascadeOrgChange_RewritesAllFourTables(t *testing.T) {
	gdb := pgCascadeDB(t)
	seed, groupID, svcID, compID := seedCascadeTree(t, gdb)
	t.Cleanup(func() { seed.cleanup(gdb) })
	orgA, orgB := seed.orgIDs[0], seed.orgIDs[1]

	// A second group under orgB: its rows must NOT be touched by the cascade.
	otherGroup := &catalogmodels.ServiceGroup{BaseNoSoftDelete: common.BaseNoSoftDelete{ID: uuid.New()}, OrgID: orgB, Name: "g-" + uuid.NewString()[:8]}
	if err := gdb.Create(otherGroup).Error; err != nil {
		t.Fatal(err)
	}
	seed.groupIDs = append(seed.groupIDs, otherGroup.ID)
	otherSvc := &catalogmodels.Service{Base: common.Base{ID: uuid.New()}, ServiceGroupID: otherGroup.ID, Key: "k-" + uuid.NewString()[:8], Name: "s-" + uuid.NewString()[:8]}
	if err := gdb.Create(otherSvc).Error; err != nil {
		t.Fatal(err)
	}
	seed.serviceIDs = append(seed.serviceIDs, otherSvc.ID)

	run := &runmodels.PipelineRun{ID: uuid.New(), PipelineID: seed.pipelineIDs[0], EnvironmentID: uuid.New(), OrgID: &orgA, CRName: "cr-" + uuid.NewString()[:8], CRNamespace: "default"}
	if err := gdb.Create(run).Error; err != nil {
		t.Fatal(err)
	}
	seed.runIDs = append(seed.runIDs, run.ID)
	approval := &runmodels.PipelineApproval{ID: uuid.New(), OrgID: orgA, RunID: run.ID, ComponentID: compID, Status: "Pending", RequestedBy: "t", RequestedBySub: "t"}
	if err := gdb.Create(approval).Error; err != nil {
		t.Fatal(err)
	}
	seed.approvalIDs = append(seed.approvalIDs, approval.ID)
	crb := &permmodels.ComponentRoleBinding{ID: uuid.New(), ComponentID: compID, OrgID: &orgA, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	if err := gdb.Create(crb).Error; err != nil {
		t.Fatal(err)
	}
	seed.crbIDs = append(seed.crbIDs, crb.ID)
	srbGroup := &permmodels.ServiceRoleBinding{ID: uuid.New(), ResourceType: permmodels.ServiceBindingGroup, ResourceID: groupID, OrgID: &orgA, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	if err := gdb.Create(srbGroup).Error; err != nil {
		t.Fatal(err)
	}
	seed.srbIDs = append(seed.srbIDs, srbGroup.ID)
	srbSvc := &permmodels.ServiceRoleBinding{ID: uuid.New(), ResourceType: permmodels.ServiceBindingService, ResourceID: svcID, OrgID: &orgA, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	if err := gdb.Create(srbSvc).Error; err != nil {
		t.Fatal(err)
	}
	seed.srbIDs = append(seed.srbIDs, srbSvc.ID)
	// Belongs to the other group → must keep orgB.
	srbOther := &permmodels.ServiceRoleBinding{ID: uuid.New(), ResourceType: permmodels.ServiceBindingGroup, ResourceID: otherGroup.ID, OrgID: &orgB, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	if err := gdb.Create(srbOther).Error; err != nil {
		t.Fatal(err)
	}
	seed.srbIDs = append(seed.srbIDs, srbOther.ID)

	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return cascadeOrgChange(gdb)(tx, groupID, orgB)
	}); err != nil {
		t.Fatalf("cascade: %v", err)
	}

	assertOrg := func(table string, id uuid.UUID, want uuid.UUID) {
		t.Helper()
		var got uuid.UUID
		row := gdb.Raw("SELECT org_id FROM "+table+" WHERE id = ?", id).Row()
		if err := row.Scan(&got); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s org_id = %s, want %s", table, got, want)
		}
	}
	assertOrg("pipeline_runs", run.ID, orgB)
	assertOrg("pipeline_approvals", approval.ID, orgB)
	assertOrg("component_role_bindings", crb.ID, orgB)
	assertOrg("service_role_bindings", srbGroup.ID, orgB)
	assertOrg("service_role_bindings", srbSvc.ID, orgB)
	assertOrg("service_role_bindings", srbOther.ID, orgB)
}

// Deleting a service must hard-delete its service-level admin grants in the
// same transaction, and must leave grants on OTHER services untouched.
func TestDeleteServiceSubtree_ClearsServiceBindings(t *testing.T) {
	gdb := pgCascadeDB(t)
	seed, _, svcID, compID := seedCascadeTree(t, gdb)
	t.Cleanup(func() { seed.cleanup(gdb) })
	orgA := seed.orgIDs[0]
	otherSvcID := uuid.New()
	other := &catalogmodels.Service{Base: common.Base{ID: otherSvcID}, ServiceGroupID: seed.groupIDs[0], Key: "k-" + uuid.NewString()[:8], Name: "s-" + uuid.NewString()[:8]}
	if err := gdb.Create(other).Error; err != nil {
		t.Fatal(err)
	}
	seed.serviceIDs = append(seed.serviceIDs, otherSvcID)
	mine := &permmodels.ServiceRoleBinding{ID: uuid.New(), ResourceType: permmodels.ServiceBindingService, ResourceID: svcID, OrgID: &orgA, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	theirs := &permmodels.ServiceRoleBinding{ID: uuid.New(), ResourceType: permmodels.ServiceBindingService, ResourceID: otherSvcID, OrgID: &orgA, SubjectType: "user", SubjectID: "u-" + uuid.NewString()[:8]}
	for _, b := range []*permmodels.ServiceRoleBinding{mine, theirs} {
		if err := gdb.Create(b).Error; err != nil {
			t.Fatal(err)
		}
		seed.srbIDs = append(seed.srbIDs, b.ID)
	}
	if err := cascade.NewDeleter(gdb).DeleteServiceSubtree(svcID, nil); err != nil {
		t.Fatalf("DeleteServiceSubtree: %v", err)
	}
	var mineLeft int64
	gdb.Model(&permmodels.ServiceRoleBinding{}).Where("id = ?", mine.ID).Count(&mineLeft)
	if mineLeft != 0 {
		t.Fatalf("service-level grant on the deleted service must be removed, %d left", mineLeft)
	}
	var theirsLeft int64
	gdb.Model(&permmodels.ServiceRoleBinding{}).Where("id = ?", theirs.ID).Count(&theirsLeft)
	if theirsLeft != 1 {
		t.Fatalf("grant on a sibling service must survive, found %d", theirsLeft)
	}
	var compLeft int64
	gdb.Unscoped().Model(&compmodels.Component{}).Where("id = ?", compID).Count(&compLeft)
	if compLeft != 1 {
		t.Fatalf("component row must be soft-deleted (kept with deleted_at), hard-removed rows: %d", 1-compLeft)
	}
	var compLive int64
	gdb.Model(&compmodels.Component{}).Where("id = ?", compID).Count(&compLive)
	if compLive != 0 {
		t.Fatal("component must be soft-deleted (invisible to live queries)")
	}
}

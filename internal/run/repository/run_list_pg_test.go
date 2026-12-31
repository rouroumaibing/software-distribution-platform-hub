package repository

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	catalogmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	compmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	orgmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// pgRunListDB opens RUN_REPO_TEST_DSN and migrates the ownership chain the
// Run Center JOIN walks. Cleanup hard-deletes ONLY the rows this test seeded
// (by id, Unscoped — every table here is soft-delete and a soft delete keeps
// the unique slug slot occupied). Never a table-wide DELETE: the DSN may point
// at a database that holds real data.
func pgRunListDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("RUN_REPO_TEST_DSN")
	if dsn == "" {
		t.Skip("RUN_REPO_TEST_DSN not set — Postgres-backed repository semantics test skipped")
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	if err := gdb.AutoMigrate(
		&orgmodels.Org{}, &catalogmodels.ServiceGroup{}, &catalogmodels.Service{},
		&compmodels.Component{}, &pipelinemodels.Pipeline{},
		&runmodels.PipelineRun{}, &runmodels.PipelineApproval{},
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

type runListSeed struct {
	runIDs       []uuid.UUID
	pipelineIDs  []uuid.UUID
	componentIDs []uuid.UUID
	serviceIDs   []uuid.UUID
	groupIDs     []uuid.UUID
	orgIDs       []uuid.UUID
}

func (s *runListSeed) cleanup(gdb *gorm.DB) {
	gdb.Unscoped().Where("id IN ?", s.runIDs).Delete(&runmodels.PipelineRun{})
	gdb.Unscoped().Where("id IN ?", s.pipelineIDs).Delete(&pipelinemodels.Pipeline{})
	gdb.Unscoped().Where("id IN ?", s.componentIDs).Delete(&compmodels.Component{})
	gdb.Unscoped().Where("id IN ?", s.serviceIDs).Delete(&catalogmodels.Service{})
	gdb.Unscoped().Where("id IN ?", s.groupIDs).Delete(&catalogmodels.ServiceGroup{})
	gdb.Unscoped().Where("id IN ?", s.orgIDs).Delete(&orgmodels.Org{})
}

// seedOwnershipChain creates org → tree → service → component → pipeline
// with the given suffix and returns the ids.
func seedOwnershipChain(t *testing.T, gdb *gorm.DB, seed *runListSeed, suffix string) (orgID, svcID, compID, plID uuid.UUID) {
	t.Helper()
	orgID, groupID, svcID, compID, plID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	mustInsert(t, gdb, &orgmodels.Org{Base: common.Base{ID: orgID}, Slug: "org-" + suffix, Name: "Org " + suffix})
	mustInsert(t, gdb, &catalogmodels.ServiceGroup{BaseNoSoftDelete: common.BaseNoSoftDelete{ID: groupID}, OrgID: orgID, Name: "group-" + suffix})
	mustInsert(t, gdb, &catalogmodels.Service{Base: common.Base{ID: svcID}, ServiceGroupID: groupID, Key: "svc-" + suffix, Name: "svc-" + suffix})
	mustInsert(t, gdb, &compmodels.Component{Base: common.Base{ID: compID}, ServiceID: svcID, Key: "comp-" + suffix, Name: "comp-" + suffix})
	mustInsert(t, gdb, &pipelinemodels.Pipeline{Base: common.Base{ID: plID}, ComponentID: compID, Name: "pl-" + suffix})
	seed.orgIDs = append(seed.orgIDs, orgID)
	seed.groupIDs = append(seed.groupIDs, groupID)
	seed.serviceIDs = append(seed.serviceIDs, svcID)
	seed.componentIDs = append(seed.componentIDs, compID)
	seed.pipelineIDs = append(seed.pipelineIDs, plID)
	return
}

func mustInsert(t *testing.T, gdb *gorm.DB, v any) {
	t.Helper()
	if err := gdb.Create(v).Error; err != nil {
		t.Fatalf("seed %T: %v", v, err)
	}
}

func seedRun(t *testing.T, gdb *gorm.DB, seed *runListSeed, plID, compOrgID uuid.UUID, phase runnerapi.PipelineRunPhase, createdAt time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustInsert(t, gdb, &runmodels.PipelineRun{
		ID: id, PipelineID: plID, EnvironmentID: uuid.New(), OrgID: &compOrgID,
		CRName: "cr-" + id.String()[:8], CRNamespace: "default",
		Phase: phase, PipelineVersion: 1,
		CreatedAt: createdAt,
	})
	seed.runIDs = append(seed.runIDs, id)
	return id
}

// The Run Center row carries pipeline / component / service / org names
// resolved server-side, so the console never needs a second global lookup.
func TestFindAll_ResolvesOwnershipNames(t *testing.T) {
	gdb := pgRunListDB(t)
	seed := &runListSeed{}
	t.Cleanup(func() { seed.cleanup(gdb) })
	repo := NewPipelineRunRepository(gdb)

	orgA, svcA, compA, plA := seedOwnershipChain(t, gdb, seed, "a")
	orgB, _, compB, plB := seedOwnershipChain(t, gdb, seed, "b")
	now := time.Now()
	seedRun(t, gdb, seed, plA, orgA, runnerapi.PipelineRunSucceeded, now.Add(-1*time.Hour))
	seedRun(t, gdb, seed, plB, orgB, runnerapi.PipelineRunFailed, now)

	rows, total, err := repo.FindAll(common.Pagination{Page: 1, PageSize: 50}, RunFilter{})
	if err != nil {
		t.Fatalf("FindAll: %v", err)
	}
	if total < 2 {
		t.Fatalf("expected at least 2 runs, got %d", total)
	}
	byComp := map[uuid.UUID]RunListRow{}
	for _, r := range rows {
		byComp[r.ComponentID] = r
	}
	a, ok := byComp[compA]
	if !ok {
		t.Fatalf("run for component A not returned; got %d rows", len(rows))
	}
	if a.PipelineName != "pl-a" || a.ComponentName != "comp-a" || a.ComponentKey != "comp-a" ||
		a.ServiceID != svcA || a.ServiceName != "svc-a" || a.OrgName != "Org a" {
		t.Fatalf("ownership names for A wrong: %+v", a)
	}
	if a.PipelineRun.ID == uuid.Nil || a.PipelineRun.Phase != runnerapi.PipelineRunSucceeded {
		t.Fatalf("embedded PipelineRun not populated: %+v", a.PipelineRun)
	}
	if _, ok := byComp[compB]; !ok {
		t.Fatalf("run for component B not returned")
	}
}

// The facet dropdown offers exactly the components the filtered list can
// show: distinct, deduplicated across runs, and narrowed by createdAfter.
func TestFacetComponents_DistinctAndFiltered(t *testing.T) {
	gdb := pgRunListDB(t)
	seed := &runListSeed{}
	t.Cleanup(func() { seed.cleanup(gdb) })
	repo := NewPipelineRunRepository(gdb)

	orgA, _, compA, plA := seedOwnershipChain(t, gdb, seed, "fa")
	orgB, _, compB, plB := seedOwnershipChain(t, gdb, seed, "fb")
	now := time.Now()
	// A: two runs, one old, one recent → facet must list A once.
	seedRun(t, gdb, seed, plA, orgA, runnerapi.PipelineRunSucceeded, now.Add(-48*time.Hour))
	seedRun(t, gdb, seed, plA, orgA, runnerapi.PipelineRunSucceeded, now.Add(-1*time.Hour))
	// B: one old run only → excluded by createdAfter.
	seedRun(t, gdb, seed, plB, orgB, runnerapi.PipelineRunFailed, now.Add(-48*time.Hour))

	recent := now.Add(-24 * time.Hour)
	got, err := repo.FacetComponents(RunFilter{CreatedAfter: &recent})
	if err != nil {
		t.Fatalf("FacetComponents: %v", err)
	}
	var seenA, seenB int
	for _, f := range got {
		if f.ComponentID == compA {
			seenA++
			if f.ComponentName != "comp-fa" || f.ServiceName != "svc-fa" || f.OrgName != "Org fa" || f.OrgID != orgA {
				t.Fatalf("facet A fields wrong: %+v", f)
			}
		}
		if f.ComponentID == compB {
			seenB++
		}
	}
	if seenA != 1 {
		t.Fatalf("component A should appear exactly once, got %d", seenA)
	}
	if seenB != 0 {
		t.Fatalf("component B (only old runs) must be excluded by createdAfter, got %d", seenB)
	}

	// Without the time window both appear.
	all, err := repo.FacetComponents(RunFilter{})
	if err != nil {
		t.Fatalf("FacetComponents(no filter): %v", err)
	}
	var n int
	for _, f := range all {
		if f.ComponentID == compA || f.ComponentID == compB {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("without filter both components expected, got %d", n)
	}
}

// ComponentID is ignored by the facet query: the dropdown must not collapse
// to the single component currently selected in the list.
func TestFacetComponents_IgnoresComponentID(t *testing.T) {
	gdb := pgRunListDB(t)
	seed := &runListSeed{}
	t.Cleanup(func() { seed.cleanup(gdb) })
	repo := NewPipelineRunRepository(gdb)

	orgA, _, compA, plA := seedOwnershipChain(t, gdb, seed, "ia")
	orgB, _, compB, plB := seedOwnershipChain(t, gdb, seed, "ib")
	now := time.Now()
	seedRun(t, gdb, seed, plA, orgA, runnerapi.PipelineRunSucceeded, now)
	seedRun(t, gdb, seed, plB, orgB, runnerapi.PipelineRunSucceeded, now)

	got, err := repo.FacetComponents(RunFilter{ComponentID: compA})
	if err != nil {
		t.Fatalf("FacetComponents: %v", err)
	}
	ids := map[uuid.UUID]bool{}
	for _, f := range got {
		ids[f.ComponentID] = true
	}
	if !ids[compA] || !ids[compB] {
		t.Fatalf("facet must ignore ComponentID and list both; got %v", ids)
	}
	_ = fmt.Sprintf("%v", ids)
}

// A zero-row page must serialize as `"items": []`, never `"items": null`.
// GORM's Scan does not allocate the destination on zero rows, so a nil slice
// used to leak through OKPaged and crash the console's `runRows.length`
// render (Run Center went blank on a fresh install with no runs). The filter
// below matches a uuid that was never seeded, so the result set is empty.
func TestFindAll_ZeroRowsIsNonNilSlice(t *testing.T) {
	gdb := pgRunListDB(t)
	seed := &runListSeed{}
	t.Cleanup(func() { seed.cleanup(gdb) })
	repo := NewPipelineRunRepository(gdb)

	ghost := uuid.New()
	rows, total, err := repo.FindAll(common.Pagination{Page: 1, PageSize: 20}, RunFilter{ComponentID: ghost})
	if err != nil {
		t.Fatalf("FindAll: %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("expected empty page, got total=%d len=%d", total, len(rows))
	}
	if rows == nil {
		t.Fatal("FindAll returned a nil slice on zero rows; JSON would be null")
	}
	assertItemsSerializeAsEmptyArray(t, rows)
}

// Same contract for the facet dropdown (GET /runs/facets).
func TestFacetComponents_ZeroRowsIsNonNilSlice(t *testing.T) {
	gdb := pgRunListDB(t)
	seed := &runListSeed{}
	t.Cleanup(func() { seed.cleanup(gdb) })
	repo := NewPipelineRunRepository(gdb)

	ghost := uuid.New()
	rows, err := repo.FacetComponents(RunFilter{ComponentID: ghost})
	if err != nil {
		t.Fatalf("FacetComponents: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected empty facets, got %d", len(rows))
	}
	if rows == nil {
		t.Fatal("FacetComponents returned a nil slice on zero rows; JSON would be null")
	}
	assertItemsSerializeAsEmptyArray(t, rows)
}

// assertItemsSerializeAsEmptyArray wraps the slice the way common.OKPaged does
// and asserts the wire form is an empty JSON array, not null.
func assertItemsSerializeAsEmptyArray(t *testing.T, items any) {
	t.Helper()
	payload := struct {
		Items any `json:"items"`
	}{Items: items}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(b) != `{"items":[]}` {
		t.Fatalf("items must serialize as [] on zero rows, got %s", b)
	}
}

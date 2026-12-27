package repository

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	compmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	orgmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
)

// compRepoPG opens Postgres when COMPONENT_REPO_TEST_DSN is set; skipped
// otherwise so `go test ./...` stays database-free. The JOIN across
// components → services → service_trees → orgs is the point of FindAll and
// has no SQLite-equivalent check for column / table naming.
//
// The DSN must point at a scratch database: Cleanup deletes only the rows
// this test seeded (by id), but the DSN is still the operator's choice —
// never point it at a database that holds real rows.
func compRepoPG(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("COMPONENT_REPO_TEST_DSN")
	if dsn == "" {
		t.Skip("COMPONENT_REPO_TEST_DSN not set — Postgres-backed FindAll test skipped")
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	if err := gdb.AutoMigrate(&orgmodels.Org{}, &orgmodels.ServiceTree{}, &models.Service{}, &compmodels.Component{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return gdb
}

// seededRows records what a test inserted so cleanup can delete exactly that
// and nothing else.
type seededRows struct {
	orgIDs       []uuid.UUID
	treeIDs      []uuid.UUID
	serviceIDs   []uuid.UUID
	componentIDs []uuid.UUID
}

// cleanup hard-deletes exactly the seeded rows. Org / Service / Component
// are soft-delete models (common.Base.DeletedAt): a plain Delete only stamps
// deleted_at and the slug / key unique indexes keep the name occupied, so
// the next run would fail on "duplicate key" — hence Unscoped.
func (s *seededRows) cleanup(gdb *gorm.DB) {
	gdb.Unscoped().Where("id IN ?", s.componentIDs).Delete(&compmodels.Component{})
	gdb.Unscoped().Where("id IN ?", s.serviceIDs).Delete(&models.Service{})
	gdb.Where("id IN ?", s.treeIDs).Delete(&orgmodels.ServiceTree{})
	gdb.Unscoped().Where("id IN ?", s.orgIDs).Delete(&orgmodels.Org{})
}

// FindAll must return every component with its service and org names joined,
// honour both filters, and report the filtered total.
func TestComponentRepository_FindAllJoinsNamesAndFilters(t *testing.T) {
	gdb := compRepoPG(t)
	seeded := &seededRows{}
	t.Cleanup(func() { seeded.cleanup(gdb) })

	orgA := orgmodels.Org{Name: "org-a", Slug: "slug-a"}
	orgB := orgmodels.Org{Name: "org-b", Slug: "slug-b"}
	for _, o := range []*orgmodels.Org{&orgA, &orgB} {
		if err := gdb.Create(o).Error; err != nil {
			t.Fatalf("seed org %s: %v", o.Name, err)
		}
		seeded.orgIDs = append(seeded.orgIDs, o.ID)
	}
	treeA := orgmodels.ServiceTree{OrgID: orgA.ID, Name: "tree-a"}
	treeB := orgmodels.ServiceTree{OrgID: orgB.ID, Name: "tree-b"}
	for _, tr := range []*orgmodels.ServiceTree{&treeA, &treeB} {
		if err := gdb.Create(tr).Error; err != nil {
			t.Fatalf("seed tree %s: %v", tr.Name, err)
		}
		seeded.treeIDs = append(seeded.treeIDs, tr.ID)
	}
	svcA1 := models.Service{ServiceTreeID: treeA.ID, Name: "svc-a1", Key: "svc-a1"}
	svcA2 := models.Service{ServiceTreeID: treeA.ID, Name: "svc-a2", Key: "svc-a2"}
	svcB1 := models.Service{ServiceTreeID: treeB.ID, Name: "svc-b1", Key: "svc-b1"}
	for _, s := range []*models.Service{&svcA1, &svcA2, &svcB1} {
		if err := gdb.Create(s).Error; err != nil {
			t.Fatalf("seed service %s: %v", s.Name, err)
		}
		seeded.serviceIDs = append(seeded.serviceIDs, s.ID)
	}
	comps := []compmodels.Component{
		{ServiceID: svcA1.ID, Key: "c1", Name: "comp-1", RepoURL: "https://a/c1"},
		{ServiceID: svcA2.ID, Key: "c2", Name: "comp-2", RepoURL: "https://a/c2"},
		{ServiceID: svcB1.ID, Key: "c3", Name: "comp-3", RepoURL: "https://b/c3"},
	}
	for i := range comps {
		if err := gdb.Create(&comps[i]).Error; err != nil {
			t.Fatalf("seed component %s: %v", comps[i].Name, err)
		}
		seeded.componentIDs = append(seeded.componentIDs, comps[i].ID)
	}

	repo := NewComponentRepository(gdb)
	// FindAll is a global list: the assertion must be relative to whatever
	// else lives in the database, so filter by the two orgs seeded above.
	orgFilter := ComponentListOpts{OrgID: &orgA.ID}
	orgBFilter := ComponentListOpts{OrgID: &orgB.ID}
	p := common.Pagination{Page: 1, PageSize: 50}
	items, total, err := repo.FindAll(orgFilter, p)
	if err != nil {
		t.Fatalf("FindAll: %v", err)
	}
	if len(items) != 2 || total != 2 {
		t.Fatalf("orgA scope: want 2/2 got %d/%d", len(items), total)
	}
	itemsB, totalB, err := repo.FindAll(orgBFilter, p)
	if err != nil {
		t.Fatalf("FindAll orgB: %v", err)
	}
	if len(itemsB) != 1 || totalB != 1 {
		t.Fatalf("orgB scope: want 1/1 got %d/%d", len(itemsB), totalB)
	}

	byName := map[string]ComponentListItem{}
	for _, it := range append(items, itemsB...) {
		byName[it.Name] = it
	}
	if it := byName["comp-1"]; it.ServiceName != "svc-a1" || it.OrgName != "org-a" || it.OrgID != orgA.ID {
		t.Fatalf("comp-1 denormalized fields wrong: %+v", it)
	}
	if it := byName["comp-3"]; it.ServiceName != "svc-b1" || it.OrgName != "org-b" || it.OrgID != orgB.ID {
		t.Fatalf("comp-3 denormalized fields wrong: %+v", it)
	}

	items, total, err = repo.FindAll(ComponentListOpts{ServiceID: &svcA2.ID}, p)
	if err != nil {
		t.Fatalf("FindAll svcA2: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].Name != "comp-2" {
		t.Fatalf("service filter: want comp-2 got %+v (total %d)", items, total)
	}
}

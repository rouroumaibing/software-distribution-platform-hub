package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	pipelinerepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
)

// hub#99: run-scoped artifact upload must attribute the run's VERSION param
// as the artifact version — the same rule the G-2 registration callback applies —
// never the pipeline name. Both registration paths resolve through
// runsvc.RunVersionFromParams; this test pins the upload side end to end
// (run → pipeline → component + version) against a real sqlite table so the
// two hand-written column reads (PipelineIDOf / ParamsOf) are exercised, not faked.
//
// DDL is hand-written (not AutoMigrate): the models' ID columns carry the PG-only
// default gen_random_uuid(), which sqlite cannot parse.

func newArtifactSourceTestDB(t *testing.T) (*gorm.DB, *runArtifactSource) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	stmts := []string{
		`CREATE TABLE pipelines (
			id TEXT PRIMARY KEY,
			component_id TEXT NOT NULL,
			name TEXT NOT NULL,
			kind TEXT NOT NULL DEFAULT 'custom',
			description TEXT,
			created_by TEXT,
			version INTEGER NOT NULL DEFAULT 1,
			concurrency_policy TEXT NOT NULL DEFAULT 'allow',
			env_type TEXT NOT NULL DEFAULT 'kubernetes',
			params TEXT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted_at DATETIME
		)`,
		`CREATE TABLE pipeline_runs (
			id TEXT PRIMARY KEY,
			pipeline_id TEXT NOT NULL,
			params TEXT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted_at DATETIME
		)`,
	}
	for _, s := range stmts {
		if err := db.Exec(s).Error; err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	return db, &runArtifactSource{
		runs:  runrepo.NewPipelineRunRepository(db),
		pipes: pipelinerepo.NewPipelineRepository(db),
	}
}

func TestComponentOfRun_UsesRunVersionParamNotPipelineName(t *testing.T) {
	db, src := newArtifactSourceTestDB(t)
	compID, pipeID, runID := uuid.New(), uuid.New(), uuid.New()
	const pipeName = "UI-F构建流水线-not-a-version"
	mustExec(t, db, `INSERT INTO pipelines (id, component_id, name, kind) VALUES (?, ?, ?, 'build')`,
		pipeID.String(), compID.String(), pipeName)
	mustExec(t, db, `INSERT INTO pipeline_runs (id, pipeline_id, params) VALUES (?, ?, ?)`,
		runID.String(), pipeID.String(), `[{"name":"VERSION","value":"1.0.0"}]`)

	gotComp, gotVer, err := src.ComponentOfRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ComponentOfRun: %v", err)
	}
	if gotComp != compID {
		t.Fatalf("component = %s, want %s", gotComp, compID)
	}
	if gotVer != "1.0.0" {
		t.Fatalf("version = %q, want the run's VERSION param 1.0.0 (got pipeline name? %v)", gotVer, gotVer == pipeName)
	}
}

func TestComponentOfRun_FallsBackToRunScopedPseudoVersion(t *testing.T) {
	db, src := newArtifactSourceTestDB(t)
	compID, pipeID, runID := uuid.New(), uuid.New(), uuid.New()
	mustExec(t, db, `INSERT INTO pipelines (id, component_id, name) VALUES (?, ?, 'pipe')`,
		pipeID.String(), compID.String())
	mustExec(t, db, `INSERT INTO pipeline_runs (id, pipeline_id, params) VALUES (?, ?, '{}')`,
		runID.String(), pipeID.String())

	_, gotVer, err := src.ComponentOfRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ComponentOfRun: %v", err)
	}
	want := "run-" + runID.String()[:8]
	if gotVer != want {
		t.Fatalf("version = %q, want pseudo version %q", gotVer, want)
	}
}

func TestComponentOfRun_UnknownRunIsError(t *testing.T) {
	_, src := newArtifactSourceTestDB(t)
	if _, _, err := src.ComponentOfRun(context.Background(), uuid.New()); err == nil {
		t.Fatal("unknown run must be an error, got nil")
	}
}

func mustExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

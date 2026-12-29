package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	credrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/repository"
	envmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	envrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/repository"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
)

// sqlite tests do not AutoMigrate: the models' ID column carries the PG-only
// default gen_random_uuid(), which the sqlite parser rejects. DDL is written
// by hand with the columns the resolver reads (same approach as
// internal/component/service/env_config_test.go). IDs are assigned in Go
// because sqlite's randomblob default is not a UUID and the resolver parses
// credential refs with uuid.Parse.
func newResolverTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:execresolver_%s?mode=memory&cache=private", uuid.NewString())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, ddl := range []string{
		`CREATE TABLE credentials (
			id TEXT PRIMARY KEY,
			created_at DATETIME, updated_at DATETIME, deleted_at DATETIME,
			name TEXT NOT NULL, type TEXT NOT NULL, scope TEXT, scope_id TEXT, value TEXT
		)`,
		`CREATE TABLE environments (
			id TEXT PRIMARY KEY,
			created_at DATETIME, updated_at DATETIME, deleted_at DATETIME,
			component_id TEXT NOT NULL, key TEXT NOT NULL, name TEXT NOT NULL,
			type TEXT NOT NULL, namespace TEXT NOT NULL,
			access TEXT NOT NULL, group_id TEXT, access_config TEXT,
			status TEXT NOT NULL, last_test_at DATETIME, last_test_result TEXT
		)`,
		`CREATE TABLE pipeline_runs (
			id TEXT PRIMARY KEY,
			created_at DATETIME, updated_at DATETIME, deleted_at DATETIME,
			environment_id TEXT NOT NULL
		)`,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	return db
}

// seedSSHRun inserts an ssh-access environment carrying one host and the given
// environment-level secret ref, plus a run pointing at it, and returns the
// run's DispatchJob.
func seedSSHRun(t *testing.T, db *gorm.DB, secretRef string) runmodels.DispatchJob {
	t.Helper()
	env := &envmodels.Environment{
		ID: uuid.New(), ComponentID: uuid.New(), Key: "test", Name: "test",
		Type: "test", Namespace: "default", Access: "ssh",
		Status: "ready",
		AccessConfig: envmodels.EnvAccessConfig{
			SSHSecretRef: secretRef,
			SSHTargets:   []envmodels.SSHEntry{{Host: "10.0.0.1", Port: 22, User: "root"}},
		},
	}
	if err := db.Create(env).Error; err != nil {
		t.Fatalf("create environment: %v", err)
	}
	// Raw insert: a GORM Create would write every NOT NULL column of
	// PipelineRun, and the resolver only ever reads environment_id.
	runID := uuid.New()
	if err := db.Exec("INSERT INTO pipeline_runs (id, environment_id) VALUES (?, ?)", runID.String(), env.ID.String()).Error; err != nil {
		t.Fatalf("create pipeline run: %v", err)
	}
	return runmodels.DispatchJob{PipelineRunID: runID}
}

// A vm environment's connection material must land in the protocol field that
// matches the credential's declared type. Before this test the resolver wrote
// every credential into SSHKey, so a password credential produced a PEM the
// container could never parse and the environment stayed "registered but
// unusable" even though the write-time type check (console#29 / hub#113) had
// passed.
func TestResolveVMPlacesMaterialByCredentialType(t *testing.T) {
	db := newResolverTestDB(t)
	credRepo := credrepo.NewCredentialRepository(db)
	envRepo := envrepo.NewEnvironmentRepository(db)
	runs := runrepo.NewPipelineRunRepository(db)

	newCred := func(typ, value string) string {
		c := &models.Credential{ID: uuid.New(), Name: typ + "-cred", Type: typ, Value: value}
		if err := db.Create(c).Error; err != nil {
			t.Fatalf("create credential: %v", err)
		}
		return c.ID.String()
	}
	sshKey := newCred(models.CredTypeSSHKey, "-----BEGIN PRIVATE KEY-----\nKEY\n-----END PRIVATE KEY-----\n")
	sshPwd := newCred(models.CredTypeSSHPassword, "s3cret-pw")
	kube := newCred(models.CredTypeKubeconfig, "apiVersion: v1\n")

	cases := []struct {
		name       string
		credRef    string
		wantKeySub string
		wantPwd    string
		wantErrSub string
	}{
		{"ssh-key credential populates SSHKey", sshKey, "KEY", "", ""},
		{"ssh-password credential populates SSHPassword and leaves SSHKey nil", sshPwd, "", "s3cret-pw", ""},
		{"kubeconfig credential on a vm environment is rejected, not coerced", kube, "", "", `has type "kubeconfig"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := seedSSHRun(t, db, tc.credRef)
			r := &execConnResolver{credRepo: credRepo, envRepo: envRepo, runs: runs}
			env, err := r.envForRun(job.PipelineRunID)
			if err != nil {
				t.Fatalf("envForRun: %v", err)
			}
			conn, err := r.resolveVM(env, job)

			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got nil (conn=%+v)", tc.wantErrSub, conn)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error %q does not mention %q", err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(conn.SSHHosts) != 1 || conn.SSHHosts[0].Host != "10.0.0.1" {
				t.Fatalf("SSHHosts = %+v, want the environment's single host", conn.SSHHosts)
			}
			if tc.wantKeySub != "" {
				if !strings.Contains(string(conn.SSHKey), tc.wantKeySub) {
					t.Fatalf("SSHKey = %q, want it to contain %q", conn.SSHKey, tc.wantKeySub)
				}
				if conn.SSHPassword != "" {
					t.Fatalf("SSHPassword = %q, want empty for key auth", conn.SSHPassword)
				}
			}
			if tc.wantPwd != "" {
				if conn.SSHPassword != tc.wantPwd {
					t.Fatalf("SSHPassword = %q, want %q", conn.SSHPassword, tc.wantPwd)
				}
				if conn.SSHKey != nil {
					t.Fatalf("SSHKey = %q, want nil for password auth", conn.SSHKey)
				}
			}
		})
	}
}

// With no credential reference at all the resolver must fail at launch time
// rather than hand the container an empty material set.
func TestResolveVMFailsWithoutAnyCredential(t *testing.T) {
	db := newResolverTestDB(t)
	job := seedSSHRun(t, db, "")
	r := &execConnResolver{envRepo: envrepo.NewEnvironmentRepository(db), runs: runrepo.NewPipelineRunRepository(db)}
	env, err := r.envForRun(job.PipelineRunID)
	if err != nil {
		t.Fatalf("envForRun: %v", err)
	}
	_, err = r.resolveVM(env, job)
	if err == nil {
		t.Fatal("want error for vm environment without credential, got nil")
	}
	if !strings.Contains(err.Error(), "no key or password material") {
		t.Fatalf("error %q does not explain the missing material", err)
	}
}

// ResolveConn resolves the environment through the run the job belongs to;
// a job whose run has no environment row must fail before any credential is
// touched.
func TestResolveConnFailsWhenEnvironmentMissing(t *testing.T) {
	db := newResolverTestDB(t)
	runID := uuid.New()
	orphan := uuid.New()
	if err := db.Exec("INSERT INTO pipeline_runs (id, environment_id) VALUES (?, ?)", runID.String(), orphan.String()).Error; err != nil {
		t.Fatalf("seed orphan run: %v", err)
	}
	r := &execConnResolver{envRepo: envrepo.NewEnvironmentRepository(db), runs: runrepo.NewPipelineRunRepository(db)}
	_, err := r.ResolveConn(t.Context(), runmodels.DispatchJob{PipelineRunID: runID, ExecKind: runmodels.ExecKindVM})
	if err == nil {
		t.Fatal("want error for job whose environment is gone, got nil")
	}
	if !strings.Contains(err.Error(), "resolve environment") {
		t.Fatalf("error %q does not explain the missing environment", err)
	}
}

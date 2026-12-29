package service

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// fakeEnvStore is the DB-free stand-in for EnvironmentStore.
type fakeEnvStore struct {
	byID      map[uuid.UUID]*models.Environment
	created   []*models.Environment
	updated   []*models.Environment
	deleted   []uuid.UUID
	updateErr error
	deleteErr error
}

func newFakeEnvStore(envs ...*models.Environment) *fakeEnvStore {
	byID := map[uuid.UUID]*models.Environment{}
	for _, e := range envs {
		byID[e.ID] = e
	}
	return &fakeEnvStore{byID: byID}
}

func (f *fakeEnvStore) Create(e *models.Environment) error {
	f.created = append(f.created, e)
	return nil
}

func (f *fakeEnvStore) GetByID(id uuid.UUID) (*models.Environment, error) {
	if e, ok := f.byID[id]; ok {
		return e, nil
	}
	return nil, common.ErrResourceNotFound
}

func (f *fakeEnvStore) FindByComponentID(uuid.UUID, common.Pagination) ([]models.Environment, int64, error) {
	return nil, 0, nil
}

func (f *fakeEnvStore) FindAll(common.Pagination) ([]models.Environment, int64, error) {
	return nil, 0, nil
}

func (f *fakeEnvStore) Update(e *models.Environment) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.updated = append(f.updated, e)
	f.byID[e.ID] = e
	return nil
}

func (f *fakeEnvStore) Delete(id uuid.UUID) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, id)
	return nil
}

type fakeTargetLookup struct {
	target *targetmodels.Target
	err    error
	// hub#117：Create 派生目标时写入这里；GetByID 先按 id 找派生行，再回落到 target。
	created   []*targetmodels.Target
	deleted   []uuid.UUID
	deleteErr error
}

func (f *fakeTargetLookup) GetByID(id uuid.UUID) (*targetmodels.Target, error) {
	for _, t := range f.created {
		if t.ID == id {
			return t, nil
		}
	}
	return f.target, f.err
}

func (f *fakeTargetLookup) GetByName(name string) (*targetmodels.Target, error) {
	for _, t := range f.created {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, common.ErrResourceNotFound
}

func (f *fakeTargetLookup) Create(t *targetmodels.Target) error {
	f.created = append(f.created, t)
	return nil
}

func (f *fakeTargetLookup) Delete(id uuid.UUID) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	kept := f.created[:0]
	for _, t := range f.created {
		if t.ID != id {
			kept = append(kept, t)
		} else {
			f.deleted = append(f.deleted, id)
		}
	}
	f.created = kept
	return nil
}

type fakeCounter struct {
	n     int64
	err   error
	calls []uuid.UUID
}

func (f *fakeCounter) CountByEnvironment(id uuid.UUID) (int64, error) {
	f.calls = append(f.calls, id)
	return f.n, f.err
}

func testEnv() *models.Environment {
	return &models.Environment{
		ComponentID:  uuid.New(),
		Key:          "prod",
		Name:         "prod",
		TargetID:     uuid.New(),
		Namespace:    "org-comp-prod",
		Type:         models.TypeTest,
		Access:       models.EnvAccessKubeconfig,
		AccessConfig: models.EnvAccessConfig{KubeCredRef: "cred-1"},
		Status:       models.EnvStatusVerified,
	}
}

func TestTypeValidation_RejectsLooseValues(t *testing.T) {
	svc := NewEnvironmentService(newFakeEnvStore(), &fakeTargetLookup{}, nil)

	loose := testEnv()
	loose.Type = "dev"
	if err := svc.Create(loose); err == nil {
		t.Fatal("Create with a legacy loose type value must be rejected")
	}

	stored := testEnv()
	store := newFakeEnvStore(stored)
	updateSvc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)
	next := cloneEnv(stored)
	next.Type = "dev"
	if err := updateSvc.Update(stored.ID, next); err == nil {
		t.Fatal("Update with a legacy loose type value must be rejected")
	}
}

func TestAccessValidation_RejectsAgentAndUnknown(t *testing.T) {
	svc := NewEnvironmentService(newFakeEnvStore(), &fakeTargetLookup{}, nil)

	for _, bad := range []string{"agent", "", "carrier-pigeon"} {
		env := testEnv()
		env.Access = bad
		if err := svc.Create(env); err == nil {
			t.Errorf("Create with access=%q must be rejected (agent channel is retired; access is required)", bad)
		}
	}

	stored := testEnv()
	store := newFakeEnvStore(stored)
	updateSvc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)
	next := cloneEnv(stored)
	next.Access = "agent"
	if err := updateSvc.Update(stored.ID, next); err == nil {
		t.Fatal("Update back to the retired agent access must be rejected")
	}
}

// --- Delete: audit, never block (DELETE-CONTRACT §6.4 #8) ------------------

func TestDelete_CountsOverridesButNeverBlocks(t *testing.T) {
	env := testEnv()
	store := newFakeEnvStore(env)
	counter := &fakeCounter{n: 3}
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, counter)

	if err := svc.Delete(env.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(counter.calls) != 1 || counter.calls[0] != env.ID {
		t.Errorf("counter consulted %v times for %v, want exactly once for the deleted env", len(counter.calls), counter.calls)
	}
	if len(store.deleted) != 1 || store.deleted[0] != env.ID {
		t.Errorf("deleted = %v, want [%s] — residual overrides are an audit warning, not a veto", store.deleted, env.ID)
	}
}

func TestDelete_CounterFailureStillDeletes(t *testing.T) {
	// A failing count must not turn a permitted delete into an error: the
	// counter exists to *warn*, so losing it degrades the warning, not the
	// operation.
	env := testEnv()
	store := newFakeEnvStore(env)
	counter := &fakeCounter{err: errors.New("count query blew up")}
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, counter)

	if err := svc.Delete(env.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(store.deleted) != 1 {
		t.Error("the delete must still go through when the audit count fails")
	}
}

func TestDelete_NilCounterIsSafe(t *testing.T) {
	env := testEnv()
	store := newFakeEnvStore(env)
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	if err := svc.Delete(env.ID); err != nil {
		t.Fatalf("Delete with no counter: %v", err)
	}
	if len(store.deleted) != 1 {
		t.Error("an unwired counter must not stop the delete")
	}
}

func TestDelete_StoreFailureSurfaces(t *testing.T) {
	store := newFakeEnvStore(testEnv())
	store.deleteErr = errors.New("fk violation")
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, &fakeCounter{})

	if err := svc.Delete(uuid.New()); err == nil {
		t.Fatal("a store failure must surface, not be swallowed")
	}
}

// --- Create / Update: status machine (§7.12.6) -----------------------------

func TestCreate_DerivesStatusFromAccess(t *testing.T) {
	store := newFakeEnvStore()
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	configured := testEnv()
	configured.ID = uuid.New()
	configured.Status = models.EnvStatusVerified // must be overwritten
	if err := svc.Create(configured); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if configured.Status != models.EnvStatusConfiguredUnverified {
		t.Errorf("status = %q, want configured_unverified for a complete kubeconfig env", configured.Status)
	}

	incomplete := testEnv()
	incomplete.ID = uuid.New()
	incomplete.AccessConfig.KubeCredRef = ""
	if err := svc.Create(incomplete); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if incomplete.Status != models.EnvStatusUnconfigured {
		t.Errorf("status = %q, want unconfigured when the kubeconfig credential ref is missing", incomplete.Status)
	}
}

// cloneEnv copies an environment so a test can vary exactly one field while
// keeping the identity fields (id / target / namespace) the key-field
// comparison depends on. Building the "next" env with testEnv() instead
// would randomize TargetID and make *every* update look like a key change —
// which both false-failed one case and false-passed another.
func cloneEnv(e *models.Environment) *models.Environment {
	c := *e
	return &c
}

func TestUpdate_KeyFieldChangeDowngradesAndClearsTestResult(t *testing.T) {
	cases := map[string]func(*models.Environment){
		"target":       func(e *models.Environment) { e.TargetID = uuid.New() },
		"namespace":    func(e *models.Environment) { e.Namespace = "other-ns" },
		"access":       func(e *models.Environment) { e.Access = models.EnvAccessSSH },
		"kubeCredRef":  func(e *models.Environment) { e.AccessConfig.KubeCredRef = "cred-2" },
		"sshSecretRef": func(e *models.Environment) { e.AccessConfig.SSHSecretRef = "cred-2" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			stored := testEnv()
			lastTest := time.Now().Add(-time.Hour)
			stored.LastTestAt = &lastTest
			stored.LastTestResult = `{"status":"verified"}`
			store := newFakeEnvStore(stored)
			svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

			next := cloneEnv(stored)
			mutate(next)

			if err := svc.Update(stored.ID, next); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if next.Status != models.EnvStatusConfiguredUnverified {
				t.Errorf("status = %q, want configured_unverified after a key-field change", next.Status)
			}
			if next.LastTestAt != nil {
				t.Error("lastTestAt must be cleared — the previous verification no longer describes this config")
			}
			if next.LastTestResult != "" {
				t.Errorf("lastTestResult = %q, want it cleared", next.LastTestResult)
			}
		})
	}
}

func TestUpdate_NonKeyChangeKeepsVerification(t *testing.T) {
	stored := testEnv()
	lastTest := time.Now().Add(-time.Hour)
	stored.LastTestAt = &lastTest
	stored.LastTestResult = `{"status":"verified"}`
	store := newFakeEnvStore(stored)
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	next := cloneEnv(stored)
	next.Name = "renamed" // display-only

	if err := svc.Update(stored.ID, next); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if next.Status != models.EnvStatusVerified {
		t.Errorf("status = %q, want the stored verified to survive a rename", next.Status)
	}
	if next.LastTestAt == nil || next.LastTestResult == "" {
		t.Error("a display-only change must not invalidate the last test result")
	}
}

func TestUpdate_PartialPayloadKeepsServerOwnedFields(t *testing.T) {
	// Console sends only editable fields in PUT /environments/:id (no key/status/
	// componentId). A plain gorm Save of that payload would silently zero them.
	stored := testEnv()
	stored.Status = models.EnvStatusVerified
	stored.LastTestResult = `{"status":"pass"}`
	store := newFakeEnvStore(stored)
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	partial := &models.Environment{
		Name:         "renamed",
		Type:         stored.Type,
		TargetID:     stored.TargetID,
		Namespace:    stored.Namespace,
		Access:       stored.Access,
		AccessConfig: stored.AccessConfig,
	}
	if err := svc.Update(stored.ID, partial); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if partial.Key != stored.Key {
		t.Errorf("key = %q, want %q — partial PUT must not clear it", partial.Key, stored.Key)
	}
	if partial.ComponentID != stored.ComponentID {
		t.Errorf("componentId = %s, want %s", partial.ComponentID, stored.ComponentID)
	}
	if partial.Status != models.EnvStatusVerified {
		t.Errorf("status = %q, want verified to survive a display-only partial save", partial.Status)
	}
	if partial.LastTestResult != stored.LastTestResult {
		t.Errorf("lastTestResult = %q, want it preserved", partial.LastTestResult)
	}
}

func TestUpdate_UnknownIDFailsWithoutWrite(t *testing.T) {
	// An unknown id must surface as an error and never reach the store: the
	// full-struct Save would degrade into an INSERT built from the partial
	// payload, bypassing Create's status derivation.
	store := newFakeEnvStore()
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	next := testEnv()
	next.Status = models.EnvStatusVerified
	if err := svc.Update(uuid.New(), next); err == nil {
		t.Fatal("Update on unknown id must fail, not fall through to a write")
	}
	if len(store.updated) != 0 {
		t.Errorf("unknown id must not produce a store write (got %d)", len(store.updated))
	}
}

// --- connection checklist (§7.12.5) ---------------------------------------

func TestTest_TargetLookupFailureIsToleratedNot500(t *testing.T) {
	// The checklist evaluates configuration completeness only and never
	// consumes the target row, so a failed target lookup must not surface as
	// an error: the report is still produced and persisted.
	env := testEnv()
	store := newFakeEnvStore(env)
	svc := NewEnvironmentService(store, &fakeTargetLookup{err: common.ErrResourceNotFound}, nil)

	report, err := svc.Test(env.ID)
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if report.Status != models.EnvStatusVerified {
		t.Errorf("report status = %q, want verified", report.Status)
	}
	if env.LastTestResult == "" {
		t.Error("lastTestResult must be persisted even when the target lookup fails")
	}
}

func TestTest_MissingEnvironmentReturnsError(t *testing.T) {
	svc := NewEnvironmentService(newFakeEnvStore(), &fakeTargetLookup{}, nil)

	if _, err := svc.Test(uuid.New()); err == nil {
		t.Fatal("testing a non-existent environment must return an error")
	}
}

// --- pure helpers ---------------------------------------------------------

func TestDeriveStatus(t *testing.T) {
	cases := []struct {
		name string
		env  models.Environment
		want string
	}{
		{"kubeconfig with cred", models.Environment{Access: models.EnvAccessKubeconfig, AccessConfig: models.EnvAccessConfig{KubeCredRef: "c"}}, models.EnvStatusConfiguredUnverified},
		{"kubeconfig without cred", models.Environment{Access: models.EnvAccessKubeconfig}, models.EnvStatusUnconfigured},
		{"ssh complete", models.Environment{Access: models.EnvAccessSSH, AccessConfig: models.EnvAccessConfig{SSHSecretRef: "s", SSHTargets: []models.SSHEntry{{Host: "h", User: "u"}}}}, models.EnvStatusConfiguredUnverified},
		{"ssh without hosts", models.Environment{Access: models.EnvAccessSSH, AccessConfig: models.EnvAccessConfig{SSHSecretRef: "s"}}, models.EnvStatusUnconfigured},
		{"unknown access", models.Environment{Access: "carrier-pigeon"}, models.EnvStatusUnconfigured},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveStatus(&tc.env); got != tc.want {
				t.Errorf("deriveStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyFieldChangedIgnoresDisplayFields(t *testing.T) {
	base := testEnv()
	same := *base
	same.Name = "another name"
	same.Status = models.EnvStatusUnconfigured
	same.GroupID = nil
	if keyFieldChanged(base, &same) {
		t.Error("name / status / group are not key fields — renaming must not invalidate a verification")
	}

	changed := *base
	changed.Namespace = base.Namespace + "-v2"
	if !keyFieldChanged(base, &changed) {
		t.Error("a namespace change is a key change")
	}
}

// ---- hub#117：环境是对接单元，目标由 hub 派生 ----

// 没有 targetId 的环境在 Create 时由 hub 派生一条目标并回填锚点；派生名绑定环境 id，
// 接入方式 / envType / 凭据引用随环境的 access 复制，exec 路径对手工登记与派生目标一视同仁。
func TestCreate_DerivesTargetWhenOmitted(t *testing.T) {
	store := newFakeEnvStore()
	targets := &fakeTargetLookup{}
	svc := NewEnvironmentService(store, targets, nil)

	env := testEnv()
	env.ID = uuid.Nil
	env.TargetID = uuid.Nil
	env.AccessConfig = models.EnvAccessConfig{KubeCredRef: "cred-7"}
	if err := svc.Create(env); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if len(targets.created) != 1 {
		t.Fatalf("derived targets = %d, want 1", len(targets.created))
	}
	got := targets.created[0]
	if got.Name != "env-"+env.ID.String() {
		t.Errorf("derived name = %q, want env-<envID> (envID=%s)", got.Name, env.ID)
	}
	if env.TargetID == uuid.Nil || env.TargetID != got.ID {
		t.Errorf("env.TargetID = %s, want derived target id %s", env.TargetID, got.ID)
	}
	if got.EnvType != targetmodels.EnvTypeKubernetes || got.AccessMode != targetmodels.TargetAccessModeKubeconfig {
		t.Errorf("kubeconfig env must derive kubernetes/kubeconfig target, got %s/%s", got.EnvType, got.AccessMode)
	}
	if got.CredentialRef == nil || *got.CredentialRef != "cred-7" {
		t.Errorf("derived target must carry the env's kubeCredRef, got %v", got.CredentialRef)
	}
	if len(store.created) != 1 || store.created[0].TargetID != got.ID {
		t.Errorf("env persisted without the derived anchor: %+v", store.created)
	}
}

// ssh 环境派生 vm/ssh 目标，凭据引用取 sshSecretRef。
func TestCreate_DerivedTargetFollowsSSHAccess(t *testing.T) {
	targets := &fakeTargetLookup{}
	svc := NewEnvironmentService(newFakeEnvStore(), targets, nil)

	env := testEnv()
	env.ID = uuid.Nil
	env.TargetID = uuid.Nil
	env.Access = models.EnvAccessSSH
	env.AccessConfig = models.EnvAccessConfig{SSHSecretRef: "ssh-cred-3"}
	if err := svc.Create(env); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got := targets.created[0]
	if got.EnvType != targetmodels.EnvTypeVM || got.AccessMode != targetmodels.TargetAccessModeSSH {
		t.Errorf("ssh env must derive vm/ssh target, got %s/%s", got.EnvType, got.AccessMode)
	}
	if got.CredentialRef == nil || *got.CredentialRef != "ssh-cred-3" {
		t.Errorf("derived target must carry the env's sshSecretRef, got %v", got.CredentialRef)
	}
}

// 调用方显式指定目标时不派生（向后兼容：手工登记的目标仍可被选用）。
func TestCreate_KeepsExplicitTarget(t *testing.T) {
	targets := &fakeTargetLookup{}
	svc := NewEnvironmentService(newFakeEnvStore(), targets, nil)

	env := testEnv() // TargetID 已随机
	want := env.TargetID
	if err := svc.Create(env); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(targets.created) != 0 {
		t.Errorf("explicit target must not derive, got %d", len(targets.created))
	}
	if env.TargetID != want {
		t.Errorf("TargetID = %s, want %s", env.TargetID, want)
	}
}

// console 的 PUT 不再携带 targetId：缺省必须沿用已锚定的目标，且不得被当成 key 变更
// 而把已验证环境打回 configured_unverified。
func TestUpdate_OmittedTargetKeepsAnchorAndStatus(t *testing.T) {
	stored := testEnv()
	stored.Status = models.EnvStatusVerified
	stored.LastTestResult = "pass"
	store := newFakeEnvStore(stored)
	svc := NewEnvironmentService(store, &fakeTargetLookup{}, nil)

	next := cloneEnv(stored)
	next.TargetID = uuid.Nil // console PUT 形态（hub#117）
	if err := svc.Update(stored.ID, next); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := store.updated[len(store.updated)-1]
	if got.TargetID != stored.TargetID {
		t.Errorf("TargetID = %s, want kept %s", got.TargetID, stored.TargetID)
	}
	if got.Status != models.EnvStatusVerified {
		t.Errorf("omitted targetId must not be a key change; status = %s, want %s", got.Status, models.EnvStatusVerified)
	}
	if got.LastTestResult != "pass" {
		t.Errorf("omitted targetId must not clear the test result; got %q", got.LastTestResult)
	}
}

// 删环境时连带清理 hub 派生的那一行目标（名字精确匹配 env-<id>）。
func TestDelete_ReclaimsDerivedTarget(t *testing.T) {
	store := newFakeEnvStore()
	targets := &fakeTargetLookup{}
	svc := NewEnvironmentService(store, targets, nil)

	env := testEnv()
	env.ID, env.TargetID = uuid.Nil, uuid.Nil
	if err := svc.Create(env); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(targets.created) != 1 {
		t.Fatalf("precondition: derived targets = %d", len(targets.created))
	}
	if err := svc.Delete(env.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(targets.created) != 0 || len(targets.deleted) != 1 || targets.deleted[0] != env.TargetID {
		t.Errorf("derived target not reclaimed: created=%d deleted=%v", len(targets.created), targets.deleted)
	}
}

// 手工登记的目标（名字不是 env-<id>）在环境删除后必须保留——它可能被别的环境引用。
func TestDelete_KeepsHandRegisteredTarget(t *testing.T) {
	stored := testEnv() // TargetID 随机，派生名查不到
	store := newFakeEnvStore(stored)
	hand := &targetmodels.Target{BaseNoSoftDelete: common.BaseNoSoftDelete{ID: stored.TargetID}, Name: "kind-e2e-01"}
	targets := &fakeTargetLookup{target: hand}
	svc := NewEnvironmentService(store, targets, nil)

	if err := svc.Delete(stored.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(targets.deleted) != 0 {
		t.Errorf("hand-registered target must survive env delete; deleted=%v", targets.deleted)
	}
}

// 锚点清理失败不能让环境删除失败：环境已经删了，没有可回滚的东西。
func TestDelete_TargetReclaimFailureDoesNotBlock(t *testing.T) {
	stored := testEnv()
	store := newFakeEnvStore(stored)
	targets := &fakeTargetLookup{target: &targetmodels.Target{Name: derivedTargetName(stored.ID)}, deleteErr: errors.New("db down")}
	svc := NewEnvironmentService(store, targets, nil)

	if err := svc.Delete(stored.ID); err != nil {
		t.Fatalf("env delete must not fail on target reclaim error: %v", err)
	}
	if len(store.deleted) != 1 {
		t.Errorf("env was not deleted: %+v", store.deleted)
	}
}

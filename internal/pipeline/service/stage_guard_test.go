package service

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// 覆盖 backlog B-15 的父存在性校验（"关掉孤儿制造入口"）。全部用内存 fake，
// 不需要 Postgres —— 与 run 包 pipeline_run_*_test.go 同一套路。

// ---- fakes ----------------------------------------------------------------

type fakePipelineParent struct {
	live map[uuid.UUID]models.Pipeline
}

// GetByID 对已软删/不存在的 pipeline 都返回 gorm.ErrRecordNotFound，与 GORM 的
// 软删 scope 行为一致（fake 必须复制这一点，否则测不出真实语义）。
func (f *fakePipelineParent) GetByID(id uuid.UUID) (*models.Pipeline, error) {
	if p, ok := f.live[id]; ok {
		cp := p
		return &cp, nil
	}
	return nil, gorm.ErrRecordNotFound
}

type fakeStageStore struct {
	rows    map[uuid.UUID]models.PipelineStage
	created []models.PipelineStage
}

func newFakeStageStore() *fakeStageStore {
	return &fakeStageStore{rows: map[uuid.UUID]models.PipelineStage{}}
}

func (f *fakeStageStore) Create(s *models.PipelineStage) error {
	// GORM 的 `default:gen_random_uuid()` 会在插入后把主键回填到实体上；fake 必须
	// 复制这一点，否则 `Create` 之后再拿 s.ID（回滚时的重建流程就是这么用的）
	// 会一直是零值，而真实行为不是。
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	f.created = append(f.created, *s)
	f.rows[s.ID] = *s
	return nil
}

func (f *fakeStageStore) GetByID(id uuid.UUID) (*models.PipelineStage, error) {
	s, ok := f.rows[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := s
	return &cp, nil
}

func (f *fakeStageStore) Update(s *models.PipelineStage) error { f.rows[s.ID] = *s; return nil }

func (f *fakeStageStore) Delete(id uuid.UUID) error { delete(f.rows, id); return nil }

// Reorder 复制真实 repo 的两阶段语义（先全部挪到负数区，再写目标值），并在两阶段之间
// 检查活跃行的 sequence 唯一性——这是 partial unique index 在 PG 里的行为；fake 不
// 复制这一点，就无法测出「分两步写会撞索引」的缺陷。
func (f *fakeStageStore) Reorder(moves []models.StageMove) error {
	for _, m := range moves {
		row := f.rows[m.ID]
		row.Sequence = -m.Sequence
		f.rows[m.ID] = row
	}
	seen := map[int]uuid.UUID{}
	for _, m := range moves {
		row := f.rows[m.ID]
		if m.ExecutionMode != "" {
			row.ExecutionMode = m.ExecutionMode
		}
		row.Sequence = m.Sequence
		f.rows[m.ID] = row
	}
	for id, row := range f.rows {
		if row.Sequence <= 0 {
			continue
		}
		if prev, dup := seen[row.Sequence]; dup && f.rows[prev].PipelineID == row.PipelineID {
			return &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"}
		}
		seen[row.Sequence] = id
	}
	return nil
}

func (f *fakeStageStore) ListByPipelineID(pipelineID uuid.UUID) ([]models.PipelineStage, error) {
	var out []models.PipelineStage
	for _, s := range f.rows {
		if s.PipelineID == pipelineID {
			out = append(out, s)
		}
	}
	// 真实 repo 是 `order by sequence asc`；fake 复制这一点，否则 Reorder 后的断言
	// 会按 map 随机序失败，与被测逻辑无关。
	sort.Slice(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

func newGuardFixture(livePipelines ...uuid.UUID) (*StageService, *fakeStageStore) {
	parent := &fakePipelineParent{live: map[uuid.UUID]models.Pipeline{}}
	for _, id := range livePipelines {
		parent.live[id] = models.Pipeline{}
	}
	store := newFakeStageStore()
	// templates 传 nil：本组用例只测父存在性校验，不涉及软删级联。
	return NewStageService(store, parent, nil), store
}

func assertNotFound(t *testing.T, err error, wantErrorCode, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: want 404 error, got nil", what)
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("%s: want *common.APIError, got %T (%v)", what, err, err)
	}
	if ae.Code != http.StatusNotFound {
		t.Fatalf("%s: want HTTP 404, got %d (%s)", what, ae.Code, ae.ErrorCode)
	}
	if wantErrorCode != "" && ae.ErrorCode != wantErrorCode {
		t.Fatalf("%s: want %s, got %s", what, wantErrorCode, ae.ErrorCode)
	}
}

// ---- (a) stage: Create / List 必须校验父存在 ---------------------------------

func TestStageCreate_RefusesDeletedPipeline(t *testing.T) {
	svc, store := newGuardFixture() // 无活 pipeline：等价于 pipeline 已软删或不存在
	dead := uuid.New()

	err := svc.Create(&models.PipelineStage{PipelineID: dead, Name: "构建", Sequence: 1})
	assertNotFound(t, err, "ERR.08404001", "Create under deleted pipeline")
	if len(store.created) != 0 {
		t.Fatalf("stage was written despite missing parent: %+v", store.created)
	}
}

func TestStageCreate_AllowsLivePipeline(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)

	if err := svc.Create(&models.PipelineStage{PipelineID: live, Name: "构建", Sequence: 1}); err != nil {
		t.Fatalf("Create under live pipeline: unexpected error %v", err)
	}
	if len(store.created) != 1 {
		t.Fatalf("want 1 stage written, got %d", len(store.created))
	}
}

func TestStageList_RefusesDeletedPipeline(t *testing.T) {
	svc, store := newGuardFixture()
	dead := uuid.New()
	store.rows[uuid.New()] = models.PipelineStage{PipelineID: dead, Name: "遗留阶段"}

	items, err := svc.ListByPipeline(dead)
	assertNotFound(t, err, "ERR.08404001", "List stages of deleted pipeline")
	if items != nil {
		t.Fatalf("want nil items on 404, got %+v", items)
	}
}

func TestStageList_ReturnsStagesOfLivePipeline(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	store.rows[uuid.New()] = models.PipelineStage{PipelineID: live, Name: "构建", Sequence: 1}

	items, err := svc.ListByPipeline(live)
	if err != nil {
		t.Fatalf("ListByPipeline: unexpected error %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("want 1 stage, got %d", len(items))
	}
}

// ---- (a) task template: 父链 task -> stage -> pipeline 全都要在 ----------------

func TestEnsureStageExists_MissingStage(t *testing.T) {
	svc, _ := newGuardFixture(uuid.New())
	assertNotFound(t, svc.EnsureStageExists(uuid.New()), "ERR.08404002", "missing stage")
}

func TestEnsureStageExists_StageUnderDeletedPipeline(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	stageID := uuid.New()
	store.rows[stageID] = models.PipelineStage{PipelineID: live, Name: "构建", Sequence: 1}
	if err := svc.EnsureStageExists(stageID); err != nil {
		t.Fatalf("live chain: unexpected error %v", err)
	}

	// 父 pipeline 软删（从活集合里移除）后，同一个 stage 也必须拒绝。
	svc, store = newGuardFixture() // 空活集合
	store.rows[stageID] = models.PipelineStage{PipelineID: live, Name: "构建", Sequence: 1}
	assertNotFound(t, svc.EnsureStageExists(stageID), "ERR.08404001", "stage under deleted pipeline")
}

func TestTaskTemplateCreate_RefusesBeforeTouchingRepo(t *testing.T) {
	svc, _ := newGuardFixture()
	// repo 传 nil：校验必须先于任何持久化访问返回，否则这里会 panic 而不是断言失败。
	tpl := NewTaskTemplateService(nil, svc)

	// Type 填合法值：本测试只验证父链 404 优先于持久化，type 校验由
	// task_template_type_test.go 覆盖。
	err := tpl.Create(&models.PipelineTaskTemplate{StageID: uuid.New(), Name: "构建镜像", Type: runnerapi.TaskTypeBuild})
	assertNotFound(t, err, "ERR.08404002", "task template under missing stage")
}

// ---- 有意的非对称：清理通道不能被关死 ----------------------------------------

func TestStageUpdateAndDelete_StayOpenOnDeletedPipeline(t *testing.T) {
	svc, store := newGuardFixture() // 父 pipeline 已软删
	id := uuid.New()
	row := models.PipelineStage{PipelineID: uuid.New(), Name: "旧名", Sequence: 1}
	row.ID = id // ID 是内嵌 common.Base 的提升字段，不能出现在复合字面量里
	store.rows[id] = row

	if _, err := svc.Update(id, &models.PipelineStage{Name: "新名", Sequence: 2}); err != nil {
		t.Fatalf("Update should stay allowed for cleanup, got %v", err)
	}
	if err := svc.Delete(id); err != nil {
		t.Fatalf("Delete should stay allowed for cleanup, got %v", err)
	}
}

// ---- sequence 唯一性：23505 必须译成 409，不能漏成 500 ------------------------

// seqTakenStore 让 Create 返回 PG 的 23505，模拟「同 pipeline 下已有同 sequence 活跃行」。
type seqTakenStore struct{ *fakeStageStore }

func (s *seqTakenStore) Create(st *models.PipelineStage) error {
	return &pgconn.PgError{Code: "23505", Message: `duplicate key value violates unique constraint "idx_stages_pipeline_seq_active"`}
}

func TestStageCreate_DuplicateSequenceIs409(t *testing.T) {
	live := uuid.New()
	parent := &fakePipelineParent{live: map[uuid.UUID]models.Pipeline{live: {}}}
	svc := NewStageService(&seqTakenStore{newFakeStageStore()}, parent, nil)

	err := svc.Create(&models.PipelineStage{PipelineID: live, Name: "b", Sequence: 1})
	if err == nil {
		t.Fatalf("want 409 for duplicate sequence, got nil")
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	if ae.Code != http.StatusConflict {
		t.Fatalf("want HTTP 409, got %d (%s)", ae.Code, ae.ErrorCode)
	}
	if ae.ErrorCode != "ERR.08409003" {
		t.Fatalf("want ERR.08409003, got %s", ae.ErrorCode)
	}
}

// Update 不再可写 sequence：body 带 sequence 也必须被忽略（顺序只有 Reorder 一个入口）。
func TestStageUpdate_IgnoresSequenceInBody(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	id := uuid.New()
	row := models.PipelineStage{PipelineID: live, Name: "构建", Sequence: 1}
	row.ID = id
	store.rows[id] = row

	out, err := svc.Update(id, &models.PipelineStage{Name: "构建", Sequence: 99})
	if err != nil {
		t.Fatalf("Update: unexpected error %v", err)
	}
	if out.Sequence != 1 {
		t.Fatalf("sequence must not be writable via Update: want 1, got %d", out.Sequence)
	}
	if store.rows[id].Sequence != 1 {
		t.Fatalf("sequence must not be writable via Update (store): want 1, got %d", store.rows[id].Sequence)
	}
}

// ---- Reorder：顺序的唯一写入口 --------------------------------------------------

func seedStages(store *fakeStageStore, pipelineID uuid.UUID, seqs ...int) []uuid.UUID {
	ids := make([]uuid.UUID, len(seqs))
	for i, q := range seqs {
		id := uuid.New()
		row := models.PipelineStage{PipelineID: pipelineID, Name: "s" + string(rune('a'+i)), Sequence: q}
		row.ID = id
		store.rows[id] = row
		ids[i] = id
	}
	return ids
}

func TestStageReorder_SwapsAdjacentWithoutIntermediateConflict(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	ids := seedStages(store, live, 1, 2, 3)

	// 把第 3 个挪到最前：3→1, 1→2, 2→3。单行 PUT 做不到（第一写就撞 1）。
	out, err := svc.Reorder(live, []models.StageMove{
		{ID: ids[2], Sequence: 1}, {ID: ids[0], Sequence: 2}, {ID: ids[1], Sequence: 3},
	})
	if err != nil {
		t.Fatalf("Reorder: unexpected error %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("want 3 stages back, got %d", len(out))
	}
	want := []int{1, 2, 3}
	for i, st := range out {
		if st.Sequence != want[i] {
			t.Fatalf("stage %d: want sequence %d, got %d", i, want[i], st.Sequence)
		}
	}
	if out[0].ID != ids[2] || out[1].ID != ids[0] || out[2].ID != ids[1] {
		t.Fatalf("order not applied: got %s,%s,%s", out[0].ID, out[1].ID, out[2].ID)
	}
}

func TestStageReorder_RejectsIncompleteSet(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	ids := seedStages(store, live, 1, 2, 3)

	// 漏掉 ids[2]：必须 400 并点名漏掉的 stage，不能让它静默保留旧序号。
	_, err := svc.Reorder(live, []models.StageMove{{ID: ids[0], Sequence: 3}, {ID: ids[1], Sequence: 1}})
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for incomplete reorder, got %v", err)
	}
	if len(ae.Reasons) == 0 || !strings.Contains(ae.Reasons[0], "missing") {
		t.Fatalf("want a reason naming the missing stage, got %v", ae.Reasons)
	}
}

func TestStageReorder_RejectsDuplicateID(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	ids := seedStages(store, live, 1, 2)

	_, err := svc.Reorder(live, []models.StageMove{{ID: ids[0], Sequence: 1}, {ID: ids[0], Sequence: 2}})
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for duplicate id, got %v", err)
	}
}

func TestStageReorder_RejectsForeignStage(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	seedStages(store, live, 1)
	foreign := uuid.New()
	row := models.PipelineStage{PipelineID: uuid.New(), Name: "foreign", Sequence: 1}
	row.ID = foreign
	store.rows[foreign] = row

	// 完整性校验先于任何写入：当前 pipeline 有 1 个活跃 stage，请求却交了别人的 id。
	_, err := svc.Reorder(live, []models.StageMove{{ID: foreign, Sequence: 1}})
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusBadRequest {
		t.Fatalf("want 400 when a foreign stage id is submitted, got %v", err)
	}
}

func TestStageReorder_ExecutionModeRidesAlong(t *testing.T) {
	live := uuid.New()
	svc, store := newGuardFixture(live)
	ids := seedStages(store, live, 1, 2)

	if _, err := svc.Reorder(live, []models.StageMove{
		{ID: ids[0], Sequence: 1, ExecutionMode: "serial"}, {ID: ids[1], Sequence: 2},
	}); err != nil {
		t.Fatalf("Reorder: unexpected error %v", err)
	}
	if store.rows[ids[0]].ExecutionMode != "serial" {
		t.Fatalf("executionMode must ride along with reorder, got %q", store.rows[ids[0]].ExecutionMode)
	}
	if store.rows[ids[1]].ExecutionMode != "" {
		t.Fatalf("untouched stage must keep its mode, got %q", store.rows[ids[1]].ExecutionMode)
	}
}

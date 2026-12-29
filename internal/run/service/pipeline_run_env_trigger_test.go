package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// hub#117 环境触发路径：EnvironmentID(s) 直接命名环境，run 行以它为锚；
// namespace 取环境行。PR-2 后 targets 领域已退役，不存在隐式选目标。

func envTriggerFixture(t *testing.T, access, ns string) (*PipelineRunService, *EnvironmentBinding) {
	t.Helper()
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID := uuid.New()
	env := &EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: ns, Access: access}
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	svc.environmentMeta = multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{env.ID: *env}}
	return svc, env
}

func apiStatus(t *testing.T, err error) int {
	t.Helper()
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("期望 APIError，得到 %T: %v", err, err)
	}
	return ae.Code
}

func TestTriggerByEnvironment_StampsEnvironmentAndNamespace(t *testing.T) {
	// 环境路径下 run.environment_id 必须 == 入参，namespace 取环境行。
	svc, env := envTriggerFixture(t, "kubeconfig", "team-prod")
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &env.ID,
		TriggeredBy:   "tester",
	})
	if err != nil {
		t.Fatalf("trigger by environment: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("期望 1 个 run，得到 %d", len(runs))
	}
	run := runs[0]
	if run.EnvironmentID != env.ID {
		t.Fatalf("run.environment_id 应 == 入参环境，得到 %s", run.EnvironmentID)
	}
	if run.CRNamespace != "team-prod" {
		t.Fatalf("run 命名空间应取环境行 team-prod，得到 %q", run.CRNamespace)
	}
}

func TestTriggerByEnvironment_SpecNamespaceFollowsEnvironment(t *testing.T) {
	// spec.TargetNamespace（exec job_builder 据此放 task Job）必须与环境一致，
	// 否则 run.CRNamespace 与 task Job 落脚点会分叉（PR-1 遗留：曾回落 default）。
	svc, env := envTriggerFixture(t, "kubeconfig", "team-prod")
	store := svc.dispatchRepo.(*fakeDispatchStore)
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	var payload []byte
	for _, j := range store.all() {
		if j.PipelineRunID == runs[0].ID {
			payload = j.Payload
		}
	}
	if payload == nil {
		t.Fatal("期望该 run 有 1 个 dispatch job，得到 0")
	}
	var apply struct {
		Spec struct {
			TargetNamespace string `json:"targetNamespace"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(payload, &apply); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if apply.Spec.TargetNamespace != "team-prod" {
		t.Fatalf("spec.targetNamespace 应取环境 team-prod，得到 %q", apply.Spec.TargetNamespace)
	}
}

func TestTriggerByEnvironment_NotFoundIs404(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	// fake 没登记任何 env → GetEnvironment ok=false
	svc.environmentMeta = multiEnvMeta{}
	missing := uuid.New()
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &missing})
	if err == nil {
		t.Fatal("不存在的环境应报错")
	}
	if got := apiStatus(t, err); got != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", got)
	}
}

func TestTriggerByEnvironment_ComponentMismatchIs400(t *testing.T) {
	// 环境属于别的组件 → 400，且不建 run。
	svc, env := envTriggerFixture(t, "kubeconfig", "team-prod")
	otherComponent := uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: otherComponent, orgID: uuid.New()}
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err == nil {
		t.Fatal("跨组件环境应被拒绝")
	}
	if got := apiStatus(t, err); got != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d", got)
	}
}

func TestTriggerByEnvironment_AccessMismatchIs400(t *testing.T) {
	// 流水线是 kubernetes 作用域（fakePipelineDefStore 默认），环境是 ssh → 400。
	svc, env := envTriggerFixture(t, "ssh", "team-prod")
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err == nil {
		t.Fatal("接入方式与流水线作用域不匹配应被拒绝")
	}
	if got := apiStatus(t, err); got != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d", got)
	}
}

func TestTrigger_WithoutEnvironmentIs400(t *testing.T) {
	// targets 退役后没有「默认选第一个在线目标」：不命名环境就是 400。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{})
	if err == nil {
		t.Fatal("不命名环境的触发应被拒绝")
	}
	if got := apiStatus(t, err); got != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d", got)
	}
	if n := len(store.jobs); n != 0 {
		t.Fatalf("被拒绝的触发不应留下 dispatch job，得到 %d 个", n)
	}
}

func TestTriggerFanoutByEnvironment_OneRunPerEnvironment(t *testing.T) {
	// 两个环境 → 两个独立 run，各自 environment_id / namespace 正确。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID := uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	e1 := &EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: "ns-a", Access: "kubeconfig"}
	e2 := &EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: "ns-b", Access: "kubeconfig"}
	svc.environmentMeta = multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{e1.ID: *e1, e2.ID: *e2}}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentIDs: []uuid.UUID{e1.ID, e2.ID},
		TriggeredBy:    "tester",
	})
	if err != nil {
		t.Fatalf("fanout by environment: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("期望 2 个 run，得到 %d", len(runs))
	}
	byEnv := map[uuid.UUID]string{}
	for _, r := range runs {
		byEnv[r.EnvironmentID] = r.CRNamespace
	}
	if byEnv[e1.ID] != "ns-a" || byEnv[e2.ID] != "ns-b" {
		t.Fatalf("fanout run 命名空间应各取其环境，得到 %v", byEnv)
	}
	jobs := store.all()
	if len(jobs) != 2 {
		t.Fatalf("期望 2 个 dispatch job，得到 %d", len(jobs))
	}
	for _, j := range jobs {
		if j.ExecKind != models.ExecKindKubernetes {
			t.Fatalf("job %s exec kind = %q, want kubernetes", j.ID, j.ExecKind)
		}
	}
}

func TestTriggerFanoutByEnvironment_RejectsBeforeCreatingAnyRun(t *testing.T) {
	// 第二个环境跨组件 → 整批拒绝，不留半个 fan-out。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID := uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	okEnv := EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: "ns-a", Access: "kubeconfig"}
	badEnv := EnvironmentBinding{ID: uuid.New(), ComponentID: uuid.New(), Namespace: "ns-b", Access: "kubeconfig"}
	svc.environmentMeta = multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{okEnv.ID: okEnv, badEnv.ID: badEnv}}

	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentIDs: []uuid.UUID{okEnv.ID, badEnv.ID},
	})
	if err == nil {
		t.Fatal("含跨组件环境的 fan-out 应被拒绝")
	}
	if got := apiStatus(t, err); got != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d", got)
	}
	if n := len(store.jobs); n != 0 {
		t.Fatalf("被拒绝的 fan-out 不应留下 dispatch job，得到 %d 个", n)
	}
}

// multiEnvMeta 是持多个环境的 EnvironmentMetaStore fake（fan-out 用）。
type multiEnvMeta struct {
	envs map[uuid.UUID]EnvironmentBinding
}

func (m multiEnvMeta) GetEnvironment(id uuid.UUID) (EnvironmentBinding, bool) {
	e, ok := m.envs[id]
	return e, ok
}

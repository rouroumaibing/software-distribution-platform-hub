package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// hub#117 环境触发路径：EnvironmentID(s) 直接命名环境，run 行以它为锚；
// namespace 取环境行；run.target_id 仍由环境绑定回填（PR-1 桥接）。

func envTriggerFixture(t *testing.T, access, ns string) (*PipelineRunService, *EnvironmentBinding, uuid.UUID) {
	t.Helper()
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID, targetID := uuid.New(), uuid.New()
	env := &EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: ns, Access: access}
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	svc.environmentMeta = fakeEnvMeta{env: env, targetID: targetID}
	return svc, env, targetID
}

func apiStatus(t *testing.T, err error) int {
	t.Helper()
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("期望 APIError，得到 %T: %v", err, err)
	}
	return ae.Code
}

func TestTriggerByEnvironment_StampsEnvironmentAndRoutesByTarget(t *testing.T) {
	// 环境路径下 run.environment_id 必须 == 入参（不靠三元组反查），
	// namespace 取环境行，target_id 由环境绑定回填供 dispatch/status 路由。
	svc, env, targetID := envTriggerFixture(t, "kubeconfig", "team-prod")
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
	if run.EnvironmentID == nil || *run.EnvironmentID != env.ID {
		t.Fatalf("run.environment_id 应 == 入参环境，得到 %v", run.EnvironmentID)
	}
	if run.TargetID != targetID {
		t.Fatalf("run.target_id 应由环境绑定回填为 %s，得到 %s", targetID, run.TargetID)
	}
	if run.CRNamespace != "team-prod" {
		t.Fatalf("run 命名空间应取环境行 team-prod，得到 %q", run.CRNamespace)
	}
}

func TestTriggerByEnvironment_RequestNamespaceIsIgnored(t *testing.T) {
	// 环境即部署目标 + 命名空间：请求体不能把它改到别处。
	svc, env, _ := envTriggerFixture(t, "kubeconfig", "team-prod")
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID:   &env.ID,
		TargetNamespace: "somewhere-else",
		TriggeredBy:     "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].CRNamespace != "team-prod" {
		t.Fatalf("请求体 targetNamespace 不应覆盖环境命名空间，得到 %q", runs[0].CRNamespace)
	}
}

func TestTriggerByEnvironment_NotFoundIs404(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	// fake 没登记任何 env → GetEnvironment ok=false
	svc.environmentMeta = fakeEnvMeta{}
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
	svc, env, _ := envTriggerFixture(t, "kubeconfig", "team-prod")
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
	svc, env, _ := envTriggerFixture(t, "ssh", "team-prod")
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err == nil {
		t.Fatal("接入方式与流水线作用域不匹配应被拒绝")
	}
	if got := apiStatus(t, err); got != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d", got)
	}
}

func TestTriggerByEnvironment_UnboundTargetIs409(t *testing.T) {
	// 环境没有绑定目标（PR-1 迁移期可能出现）→ 409，提示重新保存对接配置。
	svc, env, _ := envTriggerFixture(t, "kubeconfig", "team-prod")
	svc.environmentMeta = fakeEnvMeta{env: env, targetID: uuid.Nil}
	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err == nil {
		t.Fatal("未绑定目标的环境应报 409")
	}
	if got := apiStatus(t, err); got != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d", got)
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
	// fakeEnvMeta 只持有一个 env；这里用 multi fake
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
		if r.EnvironmentID == nil {
			t.Fatal("fanout run 缺 environment_id")
		}
		byEnv[*r.EnvironmentID] = r.CRNamespace
	}
	if byEnv[e1.ID] != "ns-a" || byEnv[e2.ID] != "ns-b" {
		t.Fatalf("fanout run 命名空间应各取其环境，得到 %v", byEnv)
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

func (m multiEnvMeta) TargetOfEnvironment(id uuid.UUID) (uuid.UUID, bool) {
	if _, ok := m.envs[id]; !ok {
		return uuid.Nil, false
	}
	return id, true // PR-1 桥接：测试只要求路由键非空且稳定
}

func (m multiEnvMeta) UniqueByComponentTargetNamespace(uuid.UUID, uuid.UUID, string) (uuid.UUID, bool) {
	return uuid.Nil, false
}

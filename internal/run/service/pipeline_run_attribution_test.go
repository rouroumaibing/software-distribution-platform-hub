package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// run 行反规范化归属（ui-12 §5.1 环境覆盖档 / §6.3 配额 org 维度）：
// 触发时沿 pipeline→component 解析 org；environment_id 由请求直接命名。

type fakeComponentMeta struct {
	componentID uuid.UUID
	orgID       uuid.UUID
}

func (f fakeComponentMeta) ResolveComponentOrg(uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	return f.componentID, f.orgID, nil
}

type fakeEnvMeta struct {
	env *EnvironmentBinding
}

func (f fakeEnvMeta) GetEnvironment(id uuid.UUID) (EnvironmentBinding, bool) {
	if f.env == nil || f.env.ID != id {
		return EnvironmentBinding{}, false
	}
	return *f.env, true
}

func TestTriggerStampsOrgAndEnvironmentAttribution(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID, orgID, envID := uuid.New(), uuid.New(), uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: orgID}
	svc.environmentMeta = fakeEnvMeta{env: &EnvironmentBinding{
		ID: envID, ComponentID: componentID, Namespace: "sdp-test", Access: "kubeconfig",
	}}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &envID,
		TriggeredBy:   "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := runs[0]
	if run.OrgID == nil || *run.OrgID != orgID {
		t.Fatalf("run 行应落 org_id，得到 %v", run.OrgID)
	}
	if run.EnvironmentID != envID {
		t.Fatalf("run 行应落 environment_id，得到 %s", run.EnvironmentID)
	}
}

func TestTriggerAttribution_MissingEnvironmentIs404(t *testing.T) {
	// 环境路径下环境不存在是调用方错误：404，且不落任何 run 行。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	svc.componentMeta = fakeComponentMeta{componentID: uuid.New(), orgID: uuid.New()}
	svc.environmentMeta = fakeEnvMeta{}

	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &uuid.UUID{}, TriggeredBy: "tester",
	})
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusNotFound {
		t.Fatalf("未知环境应为 404，得到 %v", err)
	}
	if len(store.all()) != 0 {
		t.Fatalf("404 不得入队任何 dispatch，得到 %d", len(store.all()))
	}
}

func TestTriggerAttribution_AbsentComponentMetaLeavesOrgEmpty(t *testing.T) {
	// 未装配 component resolver → org_id 留空，environment_id 仍由请求决定。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	envID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &envID, TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].OrgID != nil {
		t.Fatalf("未装配 component resolver 应留空 org_id，得到 %v", runs[0].OrgID)
	}
	if runs[0].EnvironmentID != envID {
		t.Fatalf("environment_id 应等于请求命名的环境，得到 %s", runs[0].EnvironmentID)
	}
}

type fakeConfigPinner struct {
	snapshotID uuid.UUID
	ok         bool
}

func (f fakeConfigPinner) PinConfig(uuid.UUID, uuid.UUID) (uuid.UUID, bool) {
	return f.snapshotID, f.ok
}

func (f fakeConfigPinner) LatestConfig(uuid.UUID, uuid.UUID) (uuid.UUID, bool) {
	return f.snapshotID, f.ok
}

// 触发时 run 行钉住当次使用的环境配置版本（config_snapshot_id），前提是
// 环境归属已解析且该环境有配置文档。
func TestTriggerPinsConfigSnapshot(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	envID, snapshotID := uuid.New(), uuid.New()
	componentID := uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	svc.environmentMeta = fakeEnvMeta{env: &EnvironmentBinding{
		ID: envID, ComponentID: componentID, Namespace: "default", Access: "kubeconfig",
	}}
	svc.configPinner = fakeConfigPinner{snapshotID: snapshotID, ok: true}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &envID, TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].ConfigSnapshotID == nil || *runs[0].ConfigSnapshotID != snapshotID {
		t.Fatalf("run 行应钉住 config_snapshot_id=%s，得到 %v", snapshotID, runs[0].ConfigSnapshotID)
	}
}

// 环境未绑定配置文档时 run 不钉配置，触发照常——「还没有保存过配置」是
// 首次部署的常态，不是错误。
func TestTriggerConfigSnapshot_StaysEmptyWithoutDocument(t *testing.T) {
	envID, componentID := uuid.New(), uuid.New()
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	svc.environmentMeta = fakeEnvMeta{env: &EnvironmentBinding{
		ID: envID, ComponentID: componentID, Namespace: "default", Access: "kubeconfig",
	}}
	svc.configPinner = fakeConfigPinner{ok: false}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		EnvironmentID: &envID, TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].ConfigSnapshotID != nil {
		t.Fatalf("无配置文档时不应钉 config_snapshot_id，得到 %s", runs[0].ConfigSnapshotID)
	}
}

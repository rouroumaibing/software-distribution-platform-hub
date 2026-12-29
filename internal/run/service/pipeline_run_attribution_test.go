package service

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// run 行反规范化归属（ui-12 §5.1 环境覆盖档 / §6.3 配额 org 维度）：
// 触发时沿 pipeline→component 解析 org、按 (component, target, namespace)
// 唯一命中解析 environment；解析失败/歧义落空值不挡触发（fail-open）。

type fakeComponentMeta struct {
	componentID uuid.UUID
	orgID       uuid.UUID
}

func (f fakeComponentMeta) ResolveComponentOrg(uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	return f.componentID, f.orgID, nil
}

type fakeEnvMeta struct {
	envID uuid.UUID
	ok    bool
	// env 是 GetEnvironment 的返回源（hub#117 环境触发路径）。nil = 环境不存在。
	env *EnvironmentBinding
	// targetID 是 TargetOfEnvironment 的返回值（PR-1 桥接：run 行仍以
	// target_id 路由 dispatch / status）。零值 = 该环境未绑定目标。
	targetID uuid.UUID
}

func (f fakeEnvMeta) UniqueByComponentTargetNamespace(uuid.UUID, uuid.UUID, string) (uuid.UUID, bool) {
	return f.envID, f.ok
}

func (f fakeEnvMeta) GetEnvironment(id uuid.UUID) (EnvironmentBinding, bool) {
	if f.env == nil || f.env.ID != id {
		return EnvironmentBinding{}, false
	}
	return *f.env, true
}

func (f fakeEnvMeta) TargetOfEnvironment(id uuid.UUID) (uuid.UUID, bool) {
	if f.env == nil || f.env.ID != id || f.targetID == uuid.Nil {
		return uuid.Nil, false
	}
	return f.targetID, true
}

func TestTriggerStampsOrgAndEnvironmentAttribution(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	componentID, orgID, envID := uuid.New(), uuid.New(), uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: orgID}
	svc.environmentMeta = fakeEnvMeta{envID: envID, ok: true}

	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:        &targetID,
		TargetNamespace: "sdp-test",
		TriggeredBy:     "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := runs[0]
	if run.OrgID == nil || *run.OrgID != orgID {
		t.Fatalf("run 行应落 org_id，得到 %v", run.OrgID)
	}
	if run.EnvironmentID == nil || *run.EnvironmentID != envID {
		t.Fatalf("run 行应落 environment_id，得到 %v", run.EnvironmentID)
	}
}

func TestTriggerAttribution_AmbiguousEnvStaysEmpty(t *testing.T) {
	// 环境解析歧义/未命中（ok=false）→ environment_id 留空，org_id 照常落；
	// 触发本身不受影响（归属是统计/指派精度问题，不是闸门）。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	orgID := uuid.New()
	svc.componentMeta = fakeComponentMeta{componentID: uuid.New(), orgID: orgID}
	svc.environmentMeta = fakeEnvMeta{envID: uuid.New(), ok: false}

	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:    &targetID,
		TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := runs[0]
	if run.OrgID == nil || *run.OrgID != orgID {
		t.Fatalf("org_id 应照常落列，得到 %v", run.OrgID)
	}
	if run.EnvironmentID != nil {
		t.Fatalf("歧义解析应留空 environment_id，得到 %s", run.EnvironmentID)
	}
}

func TestTriggerAttribution_AbsentMetaStaysEmpty(t *testing.T) {
	// 未装配 resolver（旧库/单测缺省）→ 两列留空，触发照常。
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:    &targetID,
		TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].OrgID != nil || runs[0].EnvironmentID != nil {
		t.Fatalf("未装配 resolver 应两列留空，得到 org=%v env=%v", runs[0].OrgID, runs[0].EnvironmentID)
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
	svc.componentMeta = fakeComponentMeta{componentID: uuid.New(), orgID: uuid.New()}
	svc.environmentMeta = fakeEnvMeta{envID: envID, ok: true}
	svc.configPinner = fakeConfigPinner{snapshotID: snapshotID, ok: true}

	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:    &targetID,
		TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if runs[0].ConfigSnapshotID == nil || *runs[0].ConfigSnapshotID != snapshotID {
		t.Fatalf("run 行应钉住 config_snapshot_id=%s，得到 %v", snapshotID, runs[0].ConfigSnapshotID)
	}
}

// 环境未绑定配置文档（或环境归属未解析）时 run 不钉配置，触发照常——
// 「还没有保存过配置」是首次部署的常态，不是错误。
func TestTriggerConfigSnapshot_StaysEmptyWithoutDocument(t *testing.T) {
	for name, env := range map[string]fakeEnvMeta{
		"env resolved, no document": {envID: uuid.New(), ok: true},
		"env unresolved":            {ok: false},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeDispatchStore()
			svc := newFullTestService(store)
			svc.componentMeta = fakeComponentMeta{componentID: uuid.New(), orgID: uuid.New()}
			svc.environmentMeta = env
			svc.configPinner = fakeConfigPinner{ok: false}

			targetID := uuid.New()
			runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
				TargetID:    &targetID,
				TriggeredBy: "tester",
			})
			if err != nil {
				t.Fatalf("trigger: %v", err)
			}
			if runs[0].ConfigSnapshotID != nil {
				t.Fatalf("无配置文档时不应钉 config_snapshot_id，得到 %s", runs[0].ConfigSnapshotID)
			}
		})
	}
}

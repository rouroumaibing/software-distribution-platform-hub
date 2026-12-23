package service

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"gorm.io/datatypes"

	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

func param(name, value string) runnerapi.Param { return runnerapi.Param{Name: name, Value: value} }

// N-26 触发参数解析：声明默认 < 变量组 < 环境覆盖 < 运行输入，逐层钉死。
// 这条链是「触发弹窗与运行时行为一致」的根基（§5.3 验收 gate），任何一层
// 静默反转会直接造成"界面上填的值和任务里跑的值不一样"。
func TestTriggerParamsResolutionOrder(t *testing.T) {
	p := &pipelinemodels.Pipeline{
		Params: datatypes.JSON(`[
			{"name":"IMAGE","type":"string","default":"app:default"},
			{"name":"REPLICAS","type":"number","default":"3"},
			{"name":"REGION","type":"string"}
		]`),
	}
	svc := &PipelineRunService{}
	if svc.varSource != nil {
		t.Fatalf("fresh service must have nil varSource")
	}

	runParams := []runnerapi.Param{param("IMAGE", "app:v9"), param("EXTRA", "1")}
	got := svc.triggerParams(p, uuid.Nil, runParams)
	m := map[string]string{}
	for _, prm := range got {
		m[prm.Name] = prm.Value
	}
	// 运行输入覆盖声明默认
	if m["IMAGE"] != "app:v9" {
		t.Errorf("IMAGE = %q, want app:v9 (run input wins)", m["IMAGE"])
	}
	// 无运行输入时用声明默认
	if m["REPLICAS"] != "3" {
		t.Errorf("REPLICAS = %q, want 3 (declared default)", m["REPLICAS"])
	}
	// 无默认的声明只出现在有值时
	if v, ok := m["REGION"]; ok && v != "" {
		t.Errorf("REGION should be absent without default/source, got %q", v)
	}
	// 运行输入直通
	if m["EXTRA"] != "1" {
		t.Errorf("EXTRA = %q, want 1", m["EXTRA"])
	}
}

// varSource 提供：环境覆盖覆盖组变量；运行输入覆盖两者。
func TestTriggerParamsWithVarSource(t *testing.T) {
	envID := uuid.New()
	p := &pipelinemodels.Pipeline{Params: datatypes.JSON(`[{"name":"A","default":"decl"}]`)}
	svc := &PipelineRunService{}
	svc.varSource = fakeVarSource{
		group: []runnerapi.Param{param("A", "from-group"), param("G_ONLY", "g")},
		env:   []runnerapi.Param{param("A", "from-env"), param("E_ONLY", "e")},
	}

	got := svc.triggerParams(p, envID, []runnerapi.Param{param("A", "from-run")})
	m := map[string]string{}
	for _, prm := range got {
		m[prm.Name] = prm.Value
	}
	if m["A"] != "from-run" {
		t.Errorf("A = %q, want from-run (run input wins)", m["A"])
	}
	if m["G_ONLY"] != "g" || m["E_ONLY"] != "e" {
		t.Errorf("tiers missing: %+v", m)
	}
}

// 环境覆盖 > 组变量的冲突方向。
func TestTriggerParamsEnvironmentBeatsGroup(t *testing.T) {
	envID := uuid.New()
	p := &pipelinemodels.Pipeline{}
	svc := &PipelineRunService{}
	svc.varSource = fakeVarSource{
		group: []runnerapi.Param{param("K", "group")},
		env:   []runnerapi.Param{param("K", "env")},
	}
	got := svc.triggerParams(p, envID, nil)
	if len(got) != 1 || got[0].Value != "env" {
		t.Fatalf("environment override must beat group var, got %+v", got)
	}
}

// 目标未绑定环境（uuid.Nil）时环境层不贡献任何参数，且不会去查数据源。
func TestTriggerParamsSkipsEnvironmentTierWhenUnbound(t *testing.T) {
	p := &pipelinemodels.Pipeline{}
	svc := &PipelineRunService{}
	svc.varSource = fakeVarSource{
		group:        []runnerapi.Param{param("G", "g")},
		env:          []runnerapi.Param{param("E", "e")},
		strictEnvArg: true,
	}
	got := svc.triggerParams(p, uuid.Nil, nil)
	if len(got) != 1 || got[0].Name != "G" {
		t.Fatalf("unbound environment must skip the environment tier, got %+v", got)
	}
}

type fakeVarSource struct {
	group []runnerapi.Param
	env   []runnerapi.Param
	// strictEnvArg fails the test when EnvironmentParams is called with
	// uuid.Nil (the unbound-environment sentinel).
	strictEnvArg bool
}

func (f fakeVarSource) EnvironmentParams(_, environmentID uuid.UUID) []runnerapi.Param {
	if f.strictEnvArg && environmentID == uuid.Nil {
		panic("EnvironmentParams must not be called for an unbound environment")
	}
	return f.env
}
func (f fakeVarSource) GroupParams(uuid.UUID) []runnerapi.Param { return f.group }

// EnvironmentHelmValues / LatestHelmValues complete the VarSource interface
// for the fake: the trigger_params tests exercise the flat ${KEY} tier only,
// so the nested tier yields nothing unless a test sets it.
func (f fakeVarSource) EnvironmentHelmValues(uuid.UUID) json.RawMessage { return nil }

func (f fakeVarSource) LatestHelmValues(uuid.UUID, uuid.UUID) json.RawMessage { return nil }

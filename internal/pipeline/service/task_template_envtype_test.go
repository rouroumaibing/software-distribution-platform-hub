package service

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

// vm 流水线的子任务不能带容器 / 编排字段（console#3）：shell 在目标机执行，
// 没有「镜像」「特权」「chart」「金丝雀」的落点，存了也会被运行时静默忽略。

func vmStageFixture(envType string) (*TaskTemplateService, uuid.UUID) {
	pipelineID := uuid.New()
	stageID := uuid.New()
	parent := &fakePipelineParent{live: map[uuid.UUID]models.Pipeline{
		pipelineID: {Base: common.Base{ID: pipelineID}, EnvType: envType},
	}}
	stages := &fakeStageStore{rows: map[uuid.UUID]models.PipelineStage{
		stageID: {ID: stageID, PipelineID: pipelineID},
	}}
	svc := &TaskTemplateService{stages: NewStageService(stages, parent, nil)}
	return svc, stageID
}

func TestRejectMaskedFields_VMPipelineRejectsContainerFields(t *testing.T) {
	svc, stageID := vmStageFixture(models.PipelineEnvTypeVM)

	cases := map[string]models.PipelineTaskTemplate{
		"image":         {Image: "golang:1.27"},
		"privileged":    {Privileged: true},
		"resources":     {Resources: datatypes.JSON(`{"requests":{"cpu":"1"}}`)},
		"releaseConfig": {ReleaseConfig: datatypes.JSON(`{"chart":{"name":"x"}}`)},
		"rolloutConfig": {RolloutConfig: datatypes.JSON(`{"steps":[]}`)},
	}
	for name, tmpl := range cases {
		err := svc.rejectFieldsMaskedByEnvType(stageID, &tmpl)
		if err == nil {
			t.Fatalf("%s: vm pipeline must reject the masked field", name)
		}
		apiErr, ok := err.(*common.APIError)
		if !ok {
			t.Fatalf("%s: want *common.APIError, got %T", name, err)
		}
		if apiErr.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", name, apiErr.Code)
		}
	}
}

func TestRejectMaskedFields_VMPipelineAcceptsShellOnlyTask(t *testing.T) {
	svc, stageID := vmStageFixture(models.PipelineEnvTypeVM)

	// 保留清单：命令 / 脚本 / 超时 / 重试 / 产物 / 审批。
	tmpl := models.PipelineTaskTemplate{
		Name:           "run-tests",
		Command:        datatypes.JSON(`["bash"]`),
		Args:           datatypes.JSON(`["-c","make test"]`),
		ScriptPath:     "scripts/build.sh",
		Produces:       datatypes.JSON(`["bin/app"]`),
		RetryPolicy:    datatypes.JSON(`{"maxRetries":2}`),
		ApprovalConfig: datatypes.JSON(`{"requiredApprovals":1}`),
	}
	if err := svc.rejectFieldsMaskedByEnvType(stageID, &tmpl); err != nil {
		t.Fatalf("a shell-only task must be accepted on a vm pipeline: %v", err)
	}
}

func TestRejectMaskedFields_KubernetesPipelineUnaffected(t *testing.T) {
	svc, stageID := vmStageFixture(models.PipelineEnvTypeKubernetes)

	tmpl := models.PipelineTaskTemplate{
		Image:         "golang:1.27",
		Privileged:    true,
		ReleaseConfig: datatypes.JSON(`{"chart":{"name":"x"}}`),
		RolloutConfig: datatypes.JSON(`{"steps":[]}`),
	}
	if err := svc.rejectFieldsMaskedByEnvType(stageID, &tmpl); err != nil {
		t.Fatalf("a kubernetes pipeline must keep accepting container fields: %v", err)
	}
}

// 空值 envType（建列前的行）按 DB 默认值 kubernetes 处理。
func TestRejectMaskedFields_EmptyEnvTypeDefaultsToKubernetes(t *testing.T) {
	svc, stageID := vmStageFixture("")

	tmpl := models.PipelineTaskTemplate{Image: "golang:1.27"}
	if err := svc.rejectFieldsMaskedByEnvType(stageID, &tmpl); err != nil {
		t.Fatalf("empty envType must behave as kubernetes: %v", err)
	}
}

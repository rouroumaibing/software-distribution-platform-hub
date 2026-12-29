package service

// hub#112: buildSpec returned a bare fmt.Errorf for a pipeline with no task
// template. Every caller (Trigger, fan-out, admitRerun) hands the error to
// AbortWithError, whose fallback turns a non-APIError into a 500 — so an
// empty pipeline looked like a server fault. The fix returns a coded 400.
// This file pins the contract at the service boundary so a future bare
// error on this path fails here instead of surfacing as a 500 in production.

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

func TestBuildSpec_EmptyPipelineIsCoded400(t *testing.T) {
	pid := uuid.New()
	s1 := uuid.New()
	// A stage exists but carries no task template: the common "created the
	// pipeline, never added tasks" state.
	svc := newSerialTestSvc(t,
		[]pipelinemodels.PipelineStage{{ID: s1, PipelineID: pid, Name: "build", Sequence: 1}},
		map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate{s1: nil},
	)

	_, err := svc.buildSpec(pid, &models.TriggerRequest{TriggeredBy: "test"}, uuid.Nil, "default", nil)
	if err == nil {
		t.Fatal("buildSpec succeeded for a pipeline with no task templates; want coded 400")
	}
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %T (%v), want *common.APIError — a bare error becomes a 500 via AbortWithError", err, err)
	}
	if ae.Code != 400 {
		t.Fatalf("code = %d, want 400", ae.Code)
	}
	if ae.ErrorCode != "ERR.09400007" {
		t.Fatalf("errorCode = %s, want ERR.09400007 (KindRun module 09, 400 bucket seq 7)", ae.ErrorCode)
	}
	if len(ae.Reasons) == 0 {
		t.Fatal("reasons empty, want the pipeline id in reasons for client diagnostics")
	}
}

func TestBuildSpec_NoStagesIsCoded400(t *testing.T) {
	svc := newSerialTestSvc(t, nil, nil)
	_, err := svc.buildSpec(uuid.New(), &models.TriggerRequest{TriggeredBy: "test"}, uuid.Nil, "default", nil)
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != 400 {
		t.Fatalf("err = %v, want coded 400 for a pipeline with no stages", err)
	}
}

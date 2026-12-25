package service

// selectTarget 只认 status=online 的回归测试：hub 拉起的一次性 exec Job
// 自行连接目标，不存在 agent 心跳通道在选路时刻二次否决。target 行只有
// 运维维护的 status 一个在线口径（hub#102 后 agent 时代的版本 / 心跳列已删）。

import (
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

func TestSelectTargetPicksOnline(t *testing.T) {
	// A target whose status says online is dispatchable — nothing else on
	// the row gates selection.
	id := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: id, Name: "online-target", Status: models.TargetStatusOnline},
		}},
	}
	got, err := svc.selectTarget(nil)
	if err != nil {
		t.Fatalf("selectTarget: %v", err)
	}
	if got != id {
		t.Fatalf("expected %s, got %s", id, got)
	}
}

func TestSelectTargetExplicitOnlineAccepted(t *testing.T) {
	id := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: id, Name: "online-target", Status: models.TargetStatusOnline},
		}},
	}
	got, err := svc.selectTarget(&id)
	if err != nil {
		t.Fatalf("selectTarget explicit: %v", err)
	}
	if got != id {
		t.Fatalf("expected %s, got %s", id, got)
	}
}

func TestSelectTargetSkipsOffline(t *testing.T) {
	onlineID := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: uuid.New(), Name: "offline-box", Status: models.TargetStatusOffline},
			{ID: onlineID, Name: "online-box", Status: models.TargetStatusOnline},
		}},
	}
	got, err := svc.selectTarget(nil)
	if err != nil {
		t.Fatalf("selectTarget: %v", err)
	}
	if got != onlineID {
		t.Fatalf("expected %s, got %s", onlineID, got)
	}
}

func TestSelectTargetNoOnlineTargetErrs(t *testing.T) {
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: uuid.New(), Name: "offline-box", Status: models.TargetStatusOffline},
		}},
	}
	_, err := svc.selectTarget(nil)
	var ae *common.APIError
	if !errors.As(err, &ae) || !errors.Is(err, ErrNoOnlineTarget) {
		t.Fatalf("expected ErrNoOnlineTarget, got %v", err)
	}
	if ae.Code != http.StatusConflict || ae.ErrorCode != "ERR.06409001" {
		t.Fatalf("expected 409 ERR.06409001, got %d %s", ae.Code, ae.ErrorCode)
	}
}

func TestSelectTargetExplicitOfflineErrs(t *testing.T) {
	offlineID := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: offlineID, Name: "offline-box", Status: models.TargetStatusOffline},
		}},
	}
	_, err := svc.selectTarget(&offlineID)
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("expected coded APIError when explicitly selecting an offline target, got %v", err)
	}
	if ae.Code != http.StatusConflict || ae.ErrorCode != "ERR.06409002" {
		t.Fatalf("expected 409 ERR.06409002, got %d %s", ae.Code, ae.ErrorCode)
	}
}

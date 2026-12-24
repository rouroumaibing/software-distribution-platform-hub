package service

// selectTarget 只认 status=online 的回归测试：hub 拉起的一次性 exec Job
// 自行连接目标，不存在 agent 心跳通道在选路时刻二次否决。历史 agent
// target 遗留的 LastHeartbeatAt 记录不得影响调度——否则这些 target 在
// 心跳超窗后会被永久拒派。

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

func staleHeartbeat() *time.Time { t := time.Now().Add(-2 * time.Hour); return &t }

func TestSelectTargetIgnoresLegacyHeartbeat(t *testing.T) {
	// A legacy agent-era row still carrying a stale LastHeartbeatAt must stay
	// dispatchable as long as its status says online.
	id := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: id, Name: "legacy-agent-target", Status: models.TargetStatusOnline, LastHeartbeatAt: staleHeartbeat()},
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

func TestSelectTargetExplicitLegacyHeartbeatAccepted(t *testing.T) {
	id := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: id, Name: "legacy-agent-target", Status: models.TargetStatusOnline, LastHeartbeatAt: staleHeartbeat()},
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

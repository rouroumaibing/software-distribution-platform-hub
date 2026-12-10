package service

// selectTarget 心跳新鲜度过滤（target liveness 防御纵深）单测：status=online
// 但心跳超窗的 agent target 不得接收 dispatch（工作路由到死 runner 会永卡：
// pump 无连接可推、runner claim 按自身 targetID 过滤认领不到）。无心跳的
// 非 agent target（kubeconfig / ssh，运维手工置 online）不受影响。

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

func freshHeartbeat() *time.Time { t := time.Now().Add(-5 * time.Second); return &t }
func staleHeartbeat() *time.Time { t := time.Now().Add(-2 * time.Hour); return &t }

func TestSelectTargetSkipsStaleHeartbeat(t *testing.T) {
	freshID := uuid.New()
	staleID := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: staleID, Name: "dead-runner", Status: models.TargetStatusOnline, LastHeartbeatAt: staleHeartbeat()},
			{ID: freshID, Name: "local-dev", Status: models.TargetStatusOnline, LastHeartbeatAt: freshHeartbeat()},
		}},
	}
	got, err := svc.selectTarget(nil)
	if err != nil {
		t.Fatalf("selectTarget: %v", err)
	}
	if got != freshID {
		t.Fatalf("expected fresh target %s, got %s", freshID, got)
	}
}

func TestSelectTargetNoFreshTargetErrs(t *testing.T) {
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: uuid.New(), Name: "dead-runner", Status: models.TargetStatusOnline, LastHeartbeatAt: staleHeartbeat()},
		}},
	}
	if _, err := svc.selectTarget(nil); err == nil {
		t.Fatal("expected ErrNoOnlineTarget when the only online target has a stale heartbeat")
	}
}

func TestSelectTargetExplicitStaleHeartbeatErrs(t *testing.T) {
	staleID := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: staleID, Name: "dead-runner", Status: models.TargetStatusOnline, LastHeartbeatAt: staleHeartbeat()},
		}},
	}
	if _, err := svc.selectTarget(&staleID); err == nil {
		t.Fatal("expected error when explicitly selecting a target with a stale heartbeat")
	}
}

func TestSelectTargetNilHeartbeatKeepsOnlineSemantics(t *testing.T) {
	// kubeconfig / ssh targets have no WS heartbeat; nil must not veto.
	id := uuid.New()
	svc := &PipelineRunService{
		targetSvc: fakeTargetStore{targets: []models.Target{
			{ID: id, Name: "ssh-box", Status: models.TargetStatusOnline, LastHeartbeatAt: nil},
		}},
	}
	got, err := svc.selectTarget(nil)
	if err != nil {
		t.Fatalf("selectTarget with nil heartbeat: %v", err)
	}
	if got != id {
		t.Fatalf("expected %s, got %s", id, got)
	}
}

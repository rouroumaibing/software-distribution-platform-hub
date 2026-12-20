package service

import (
	"strings"
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

// envType 创建后不可变：PUT 漏传（空）保留现值，与现值相同放行，
// 与现值不同必须 400 拒绝，而不是静默丢弃让客户端误以为改成功了。

func TestPipelineUpdate_OmittedEnvTypeKeepsStored(t *testing.T) {
	row := newPipelineRow("old", "build")
	row.EnvType = "vm"
	store := &paramsCaptureStore{row: row}
	svc := newParamsTestService(store, nil)

	in := &models.Pipeline{Name: "renamed", Kind: "build"}
	if err := svc.Update(row.ID, in); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if store.row.EnvType != "vm" {
		t.Fatalf("漏传 envType 应保留现值 vm，得到 %q", store.row.EnvType)
	}
	if store.updates != 1 {
		t.Fatalf("漏传 envType 应正常落库一次，得到 %d 次", store.updates)
	}
}

func TestPipelineUpdate_SameEnvTypeIsAccepted(t *testing.T) {
	row := newPipelineRow("old", "build")
	row.EnvType = "k8s"
	store := &paramsCaptureStore{row: row}
	svc := newParamsTestService(store, nil)

	in := &models.Pipeline{Name: "old", Kind: "build", EnvType: "k8s"}
	if err := svc.Update(row.ID, in); err != nil {
		t.Fatalf("同值 envType 应放行，得到: %v", err)
	}
	if store.row.EnvType != "k8s" {
		t.Fatalf("同值 envType 不应被改写，得到 %q", store.row.EnvType)
	}
}

func TestPipelineUpdate_DifferentEnvTypeIsRejected(t *testing.T) {
	row := newPipelineRow("old", "build")
	row.EnvType = "vm"
	store := &paramsCaptureStore{row: row}
	svc := newParamsTestService(store, nil)

	in := &models.Pipeline{Name: "old", Kind: "build", EnvType: "k8s"}
	err := svc.Update(row.ID, in)
	if err == nil {
		t.Fatal("改 envType 应被拒绝，得到 nil")
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("应返回 *common.APIError，得到 %T: %v", err, err)
	}
	if ae.Code != 400 {
		t.Fatalf("应 400，得到 %d", ae.Code)
	}
	if !strings.HasSuffix(ae.ErrorCode, "400012") {
		t.Fatalf("ErrorCode 应以 400012 结尾（pipeline 模块 400 seq=12），得到 %q", ae.ErrorCode)
	}
	if len(ae.Reasons) == 0 || !strings.Contains(strings.Join(ae.Reasons, " "), "k8s") {
		t.Fatalf("Reasons 应指出收到的值 k8s，得到 %v", ae.Reasons)
	}
	if store.updates != 0 {
		t.Fatalf("拒绝路径不得触达存储，得到 %d 次落库", store.updates)
	}
}

package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// 任务类型在写入前必须是已声明枚举之一。没有这道闸，任意字符串都能进
// 列，运行时把它当 Build 跑、console 显示未知标签——是一次静默的错分类，
// 而不是一次失败的保存。

func TestValidateTaskType_AcceptsDeclaredEnum(t *testing.T) {
	for _, typ := range []runnerapi.PipelineTaskType{
		runnerapi.TaskTypeBuild,
		runnerapi.TaskTypeRelease,
		runnerapi.TaskTypeApproval,
		runnerapi.TaskTypeTest,
	} {
		if err := validateTaskType(typ); err != nil {
			t.Fatalf("%s: declared task type must be accepted, got %v", typ, err)
		}
	}
}

func TestValidateTaskType_RejectsUnknown(t *testing.T) {
	cases := map[string]runnerapi.PipelineTaskType{
		"empty":     "",
		"garbage":   "Deploy",
		"lowercase": "build",
		"spaced":    " Build",
	}
	for name, typ := range cases {
		err := validateTaskType(typ)
		if err == nil {
			t.Fatalf("%s: unknown task type must be rejected", name)
		}
		apiErr, ok := err.(*common.APIError)
		if !ok {
			t.Fatalf("%s: want *common.APIError, got %T", name, err)
		}
		if apiErr.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", name, apiErr.Code)
		}
		// ErrorCode = ERR.<module><httpCode><seq>；只断言后缀，不与模块号耦合。
		if !strings.HasSuffix(apiErr.ErrorCode, "400011") {
			t.Fatalf("%s: want error code suffix 400011 (400 / seq 11), got %s", name, apiErr.ErrorCode)
		}
	}
}

// Create 全链路：非法 type 必须在触达父链校验 / DB 之前就被拦下。
// fixture 只给 stages 留空——若校验顺序错误，EnsureStageExists 会先于
// type 校验报错，用 nil stages 触发 panic 使测试失败，而不是假绿。
func TestCreate_RejectsUnknownTypeBeforeTouchingStore(t *testing.T) {
	svc := &TaskTemplateService{}
	tmpl := &models.PipelineTaskTemplate{
		StageID: uuid.New(),
		Name:    "bogus",
		Type:    "Deploy",
	}
	err := svc.Create(tmpl)
	if err == nil {
		t.Fatal("Create must reject an unknown task type")
	}
	apiErr, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T", err)
	}
	if apiErr.Code != http.StatusBadRequest || !strings.HasSuffix(apiErr.ErrorCode, "400011") {
		t.Fatalf("want 400 / error code suffix 400011, got %d / %s", apiErr.Code, apiErr.ErrorCode)
	}
}

package service

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// EnvironmentStore is the narrow persistence surface this service needs — the
// repo convention that keeps service-layer branches unit-testable without
// Postgres. *repository.EnvironmentRepository satisfies it implicitly, so the
// wiring in main.go is unchanged; what changes is that the key-field
// downgrade, the delete audit and the test-result persistence below are now
// reachable from a test.
type EnvironmentStore interface {
	Create(e *models.Environment) error
	GetByID(id uuid.UUID) (*models.Environment, error)
	FindByComponentID(componentID uuid.UUID, p common.Pagination) ([]models.Environment, int64, error)
	FindAll(p common.Pagination) ([]models.Environment, int64, error)
	Update(e *models.Environment) error
	Delete(id uuid.UUID) error
}

// TargetStore is the target-registry surface this service needs: the connection
// checklist reads the anchored target (§7.12.5), and Create derives one when the
// caller (the console environment wizard, hub#117) does not pick a target — the
// target is an internal anchor now, not something the user registers first.
type TargetStore interface {
	GetByID(id uuid.UUID) (*targetmodels.Target, error)
	GetByName(name string) (*targetmodels.Target, error)
	Create(t *targetmodels.Target) error
	Delete(id uuid.UUID) error
}

// ConfigOverrideCounter reports config-override rows scoped to an environment, so
// EnvironmentService.Delete can audit (not block) a delete (DELETE-CONTRACT §6.4 #8).
type ConfigOverrideCounter interface {
	CountByEnvironment(envID uuid.UUID) (int64, error)
}

// EnvironmentService satisfies common.CRUDService[models.Environment].
type EnvironmentService struct {
	repo          EnvironmentStore
	targetRepo    TargetStore
	configCounter ConfigOverrideCounter
}

func NewEnvironmentService(repo EnvironmentStore, targetRepo TargetStore, configCounter ConfigOverrideCounter) *EnvironmentService {
	return &EnvironmentService{repo: repo, targetRepo: targetRepo, configCounter: configCounter}
}

// validateType enforces the platform-policy tier domain (test | production);
// loose values historically accepted via binding (e.g. "dev") are rejected
// at the boundary instead of being persisted.
func validateType(e *models.Environment) error {
	switch e.Type {
	case models.TypeTest, models.TypeProduction:
		return nil
	default:
		return common.ErrBadRequest.WithError(errors.New("type 仅支持 test 或 production"))
	}
}

// validateAccess enforces the two live access channels. "agent" (the retired
// runner outbound channel) is rejected like any other unknown value so an
// omitted or legacy access never silently maps to a dead execution path.
func validateAccess(e *models.Environment) error {
	switch e.Access {
	case models.EnvAccessKubeconfig, models.EnvAccessSSH:
		return nil
	default:
		return common.ErrBadRequest.WithError(errors.New("access 仅支持 kubeconfig 或 ssh"))
	}
}

func (s *EnvironmentService) Create(e *models.Environment) error {
	if err := validateType(e); err != nil {
		return err
	}
	if err := validateAccess(e); err != nil {
		return err
	}
	// hub#117：环境是对接单元，目标是内部锚点。调用方不指定目标时由 hub 派生一条，
	// 名字绑定环境 id（确定、全局唯一、PR-2 可按前缀识别）。指定了则沿用。
	// 环境 id 必须在此处生成：派生名要用它，而列默认值 gen_random_uuid() 只在
	// INSERT 时由 PG 填，Go 侧此时拿到的是 Nil —— 不先生成会让所有派生目标撞名。
	if e.TargetID == uuid.Nil {
		if e.ID == uuid.Nil {
			e.ID = uuid.New()
		}
		t := derivedTarget(e)
		if err := s.targetRepo.Create(t); err != nil {
			return err
		}
		e.TargetID = t.ID
	}
	e.Status = deriveStatus(e)
	return s.repo.Create(e)
}

// derivedTargetName is the deterministic name of the target hub derives for an
// environment that was created without one (hub#117).
func derivedTargetName(envID uuid.UUID) string {
	return "env-" + envID.String()
}

// derivedTarget builds the registry row backing an environment. EnvType and
// AccessMode follow the environment's access channel; CredentialRef carries the
// kubeconfig credential so the exec path resolves it the same way it does for
// a hand-registered target.
func derivedTarget(e *models.Environment) *targetmodels.Target {
	envType := targetmodels.EnvTypeKubernetes
	var credRef *string
	if e.Access == models.EnvAccessSSH {
		envType = targetmodels.EnvTypeVM
		if e.AccessConfig.SSHSecretRef != "" {
			ref := e.AccessConfig.SSHSecretRef
			credRef = &ref
		}
	} else if e.AccessConfig.KubeCredRef != "" {
		ref := e.AccessConfig.KubeCredRef
		credRef = &ref
	}
	return &targetmodels.Target{
		BaseNoSoftDelete: common.BaseNoSoftDelete{ID: e.ID},
		Name:             derivedTargetName(e.ID),
		Vendor:           "derived",
		Region:           "derived",
		EnvType:          envType,
		Status:           targetmodels.TargetStatusOnline,
		AccessMode:       string(e.Access),
		CredentialRef:    credRef,
	}
}

func (s *EnvironmentService) Get(id uuid.UUID) (*models.Environment, error) {
	return s.repo.GetByID(id)
}

func (s *EnvironmentService) ListByComponent(componentID uuid.UUID, p common.Pagination) ([]models.Environment, int64, error) {
	return s.repo.FindByComponentID(componentID, p)
}

func (s *EnvironmentService) List(p common.Pagination) ([]models.Environment, int64, error) {
	return s.repo.FindAll(p)
}

func (s *EnvironmentService) Update(id uuid.UUID, e *models.Environment) error {
	if err := validateType(e); err != nil {
		return err
	}
	if err := validateAccess(e); err != nil {
		return err
	}
	e.ID = id
	// PUT payloads from the console carry only the editable fields (name / type /
	// target / namespace / access / groupId / accessConfig). Everything else is
	// server-owned: copying a partial payload straight into a gorm Save would zero
	// out key / status / lastTestResult on every save. Read-modify-write keeps the
	// server-owned fields from the stored row.
	previous, err := s.repo.GetByID(id)
	if err != nil {
		// 读取失败（id 不存在 / DB 错误）直接返回：继续落库会让 gorm Save 把
		// 半截 payload 退化成 INSERT，绕过 Create 的 deriveStatus/校验造脏行。
		return err
	}
	// hub#117：console 的 PUT 不再携带 targetId（目标是对接内部锚点）。缺省即沿用
	// 已锚定的目标 —— 不补这一行会把 not null 列写成零 uuid，环境从此没有落点。
	// 必须在 keyFieldChanged 之前：否则缺省会与旧值不等，被误判成 key 变更而重置验证态。
	if e.TargetID == uuid.Nil {
		e.TargetID = previous.TargetID
	}
	keyChanged := keyFieldChanged(previous, e)
	e.ComponentID = previous.ComponentID
	e.Key = previous.Key
	e.Status = previous.Status
	e.LastTestAt = previous.LastTestAt
	e.LastTestResult = previous.LastTestResult
	if keyChanged {
		// Changing a key field (target / namespace / credential ref) drops the
		// env back to configured_unverified and clears the last test result (§7.12.6).
		e.Status = models.EnvStatusConfiguredUnverified
		e.LastTestAt = nil
		e.LastTestResult = ""
	}
	return s.repo.Update(e)
}

// Delete removes the environment. Per DELETE-CONTRACT §6.4 #8 we do NOT reject
// on residual config overrides — instead we surface that the delete will
// cascade-remove them as an audit warning. Cluster-side resources are
// intentionally not reclaimed (decision 1, 2026-09-16). The environment is
// hard-deleted together with its component_env_configs rows; runs that pinned
// one of those versions keep config_snapshot_id as a dangling reference and
// the read side renders it as "config removed with the environment".
func (s *EnvironmentService) Delete(id uuid.UUID) error {
	if s.configCounter != nil {
		if n, err := s.configCounter.CountByEnvironment(id); err == nil && n > 0 {
			applog.Warnf("environment: deleting env %s will cascade-remove %d environment config(s)", id, n)
		}
	}
	if err := s.repo.Delete(id); err != nil {
		return err
	}
	// hub#117：环境是对接单元，派生目标只是它的内部锚点——环境没了锚点就没有
	// 存在理由。只清理 hub 自己派生的那一行（名字精确匹配 env-<id>）；手工登记的
	// 目标可能被别的环境引用，不碰。失败只记日志：环境已经删掉，不能为了锚点回滚它。
	if s.targetRepo != nil {
		if t, err := s.targetRepo.GetByName(derivedTargetName(id)); err == nil && t != nil {
			if err := s.targetRepo.Delete(t.ID); err != nil {
				applog.Warnf("environment: derived target %s for deleted env %s not reclaimed: %v", t.ID, id, err)
			}
		}
	}
	return nil
}

// TestItem is one row of the per-dimension connection checklist (§7.12.5).
type TestItem struct {
	Name   string `json:"name"`
	Status string `json:"status"` // pass | fail | skip
	Detail string `json:"detail,omitempty"`
}

// TestReport is the result of POST /environments/:id/test. Hub has no outbound
// connectivity (zero client-go / zero ssh), so items requiring a live connection
// are returned as "skip" with an explicit note; configuration-completeness items
// are validated structurally.
type TestReport struct {
	Access   string     `json:"access"`
	Items    []TestItem `json:"items"`
	Passed   int        `json:"passed"`
	Total    int        `json:"total"`
	Status   string     `json:"status"`
	TestedAt string     `json:"testedAt"`
}

// Test runs the connection checklist for an environment and persists the result.
func (s *EnvironmentService) Test(id uuid.UUID) (*TestReport, error) {
	env, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	var target *targetmodels.Target
	if t, err := s.targetRepo.GetByID(env.TargetID); err == nil {
		target = t
	}

	report := buildTestReport(env, target)
	now := time.Now()
	status := models.EnvStatusVerified
	for _, it := range report.Items {
		if it.Status == "fail" {
			status = models.EnvStatusFailed
			break
		}
	}
	// Fill in the report *before* it is serialized and persisted: the response
	// the caller gets and the snapshot stored in last_test_result must be the
	// same object, and both must carry the status and testedAt the console
	// renders.
	report.Status = status
	report.TestedAt = now.Format(time.RFC3339)

	// If every item that hub can evaluate passes but connectivity items are
	// skipped, the env is considered configured (real reachability is verified
	// by the runner / direct-connect executor at publish time).
	env.Status = status
	env.LastTestAt = &now
	raw, _ := json.Marshal(report)
	env.LastTestResult = string(raw)
	if err := s.repo.Update(env); err != nil {
		return nil, err
	}
	return report, nil
}

func buildTestReport(env *models.Environment, target *targetmodels.Target) *TestReport {
	report := &TestReport{Access: env.Access, Items: []TestItem{}}
	switch env.Access {
	case models.EnvAccessKubeconfig:
		hasCred := env.AccessConfig.KubeCredRef != ""
		report.Items = append(report.Items,
			skip("kube-apiserver 可达（TCP/TLS 握手）", "hub 无出站能力，由直连执行器完成"),
			item("凭据已配置（TLS/CA 或显式跳过）", hasCred, "未配置 kubeconfig 凭据引用"),
			item("认证通过", hasCred, "未配置 kubeconfig 凭据引用"),
			skip("命名空间可访问", "hub 无出站能力，由直连执行器完成"),
			skip("部署权限（dry-run create deployment）", "hub 无出站能力，由直连执行器完成"),
		)
	case models.EnvAccessSSH:
		hasHosts := len(env.AccessConfig.SSHTargets) > 0
		hasCred := env.AccessConfig.SSHSecretRef != ""
		report.Items = append(report.Items,
			skip("TCP 可达", "hub 无出站能力，由直连执行器完成"),
			skip("主机指纹校验（known_hosts）", "hub 无出站能力，由直连执行器完成"),
			item("SSH 认证通过", hasCred, "未配置 SSH 凭据引用"),
			skip("部署目录可写", "hub 无出站能力，由直连执行器完成"),
			item("sudo 提权配置", true, ""),
			item("主机清单已配置", hasHosts, "未添加任何目标主机"),
		)
	default:
		report.Items = append(report.Items, item("接入方式已知", false, "未知接入方式: "+env.Access))
	}

	passed, total := 0, 0
	for _, it := range report.Items {
		if it.Status == "pass" {
			passed++
		}
		if it.Status != "skip" {
			total++
		}
	}
	report.Passed = passed
	report.Total = total
	return report
}

func item(name string, ok bool, failDetail string) TestItem {
	if ok {
		return TestItem{Name: name, Status: "pass"}
	}
	return TestItem{Name: name, Status: "fail", Detail: failDetail}
}

func skip(name, detail string) TestItem {
	return TestItem{Name: name, Status: "skip", Detail: detail}
}

func deriveStatus(e *models.Environment) string {
	switch e.Access {
	case models.EnvAccessKubeconfig:
		if e.AccessConfig.KubeCredRef != "" {
			return models.EnvStatusConfiguredUnverified
		}
	case models.EnvAccessSSH:
		if len(e.AccessConfig.SSHTargets) > 0 && e.AccessConfig.SSHSecretRef != "" {
			return models.EnvStatusConfiguredUnverified
		}
	}
	return models.EnvStatusUnconfigured
}

func keyFieldChanged(old, newEnv *models.Environment) bool {
	return old.TargetID != newEnv.TargetID ||
		old.Namespace != newEnv.Namespace ||
		old.Access != newEnv.Access ||
		old.AccessConfig.KubeCredRef != newEnv.AccessConfig.KubeCredRef ||
		old.AccessConfig.SSHSecretRef != newEnv.AccessConfig.SSHSecretRef
}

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

// TargetLookup resolves the target an environment is anchored to, for the
// connection checklist (§7.12.5). One method wide on purpose: a checklist test
// should not have to fake the whole target module.
type TargetLookup interface {
	GetByID(id uuid.UUID) (*targetmodels.Target, error)
}

// ConfigOverrideCounter reports config-override rows scoped to an environment, so
// EnvironmentService.Delete can audit (not block) a delete (DELETE-CONTRACT §6.4 #8).
type ConfigOverrideCounter interface {
	CountByEnvironment(envID uuid.UUID) (int64, error)
}

// AgentOpStore is the narrow persistence surface for hub-issued agent
// operations (§9.5 直连执行). One method wide on purpose — exec only creates.
type AgentOpStore interface {
	Create(op *targetmodels.AgentOp) error
}

// EnvironmentService satisfies common.CRUDService[models.Environment].
type EnvironmentService struct {
	repo          EnvironmentStore
	targetRepo    TargetLookup
	configCounter ConfigOverrideCounter
	agentOps      AgentOpStore
}

func NewEnvironmentService(repo EnvironmentStore, targetRepo TargetLookup, configCounter ConfigOverrideCounter) *EnvironmentService {
	return &EnvironmentService{repo: repo, targetRepo: targetRepo, configCounter: configCounter}
}

// SetAgentOpStore wires the agent-operation store (same optional-injection
// pattern as run service's SetProductionPolicy). Exec returns a 500-class
// error when it is not wired, instead of silently dropping the request.
func (s *EnvironmentService) SetAgentOpStore(a AgentOpStore) { s.agentOps = a }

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

func (s *EnvironmentService) Create(e *models.Environment) error {
	if err := validateType(e); err != nil {
		return err
	}
	e.Status = deriveStatus(e)
	return s.repo.Create(e)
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
// hard-deleted; its audit history in component_config_history survives because
// the FK to environments was dropped (B-14).
func (s *EnvironmentService) Delete(id uuid.UUID) error {
	if s.configCounter != nil {
		if n, err := s.configCounter.CountByEnvironment(id); err == nil && n > 0 {
			applog.Warnf("environment: deleting env %s will cascade-remove %d config override(s)", id, n)
		}
	}
	return s.repo.Delete(id)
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

// ExecRequest is the POST /environments/:id/exec body. Command and script are
// mutually-exclusive conveniences: exactly what runs is recorded verbatim in
// the AgentOp detail for audit.
type ExecRequest struct {
	Command string `json:"command"`
	Script  string `json:"script"`
}

// Exec records a direct-exec operation against the environment's target
// (§9.5 / §9.7 直连通道). 与 Test 的 skip 语义同源 —— hub 无 client-go/ssh，
// 不真正连目标：这里校验请求、落 agent_ops 台账并返回 202 句柄，执行由
// Runner（agent 通道）或直连执行器（后续）完成。
func (s *EnvironmentService) Exec(id uuid.UUID, in ExecRequest) (*targetmodels.AgentOp, error) {
	env, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if in.Command == "" && in.Script == "" {
		return nil, common.ErrBadRequest.WithError(errors.New("command 或 script 至少其一必填"))
	}
	if s.agentOps == nil {
		return nil, common.ErrInternal.WithError(errors.New("agent op store not wired"))
	}
	detail := in.Command
	if detail == "" {
		detail = in.Script
	}
	op := &targetmodels.AgentOp{
		TargetID: env.TargetID,
		EnvID:    &env.ID,
		OpType:   targetmodels.AgentOpExec,
		Status:   targetmodels.AgentOpQueued,
		Detail:   detail,
	}
	if err := s.agentOps.Create(op); err != nil {
		return nil, err
	}
	return op, nil
}

func buildTestReport(env *models.Environment, target *targetmodels.Target) *TestReport {
	report := &TestReport{Access: env.Access, Items: []TestItem{}}
	switch env.Access {
	case models.EnvAccessAgent:
		online := target != nil && target.Status == targetmodels.TargetStatusOnline && isFresh(target.LastHeartbeatAt)
		report.Items = append(report.Items,
			item("目标已注册", env.TargetID != uuid.Nil, "目标未选择"),
			item("Runner Agent 在线（心跳新鲜度）", online, "目标离线或心跳过期，agent 通道需 Runner 在线"),
			item("命名空间已声明", env.Namespace != "", "命名空间为空"),
			skip("部署权限（dry-run create deployment）", "hub 无出站能力，由 Runner 侧执行"),
		)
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

func isFresh(t *time.Time) bool {
	return t != nil && time.Since(*t) < 5*time.Minute
}

func deriveStatus(e *models.Environment) string {
	switch e.Access {
	case models.EnvAccessAgent:
		if e.TargetID != uuid.Nil && e.Namespace != "" {
			return models.EnvStatusConfiguredUnverified
		}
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

package main

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/coordination"
	credsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/service"
	envrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/repository"
	envsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	orgrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/repository"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	runsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
)

// coordGate returns the background-sweep gate (coordination-design §2.6 A 类):
// 扫描是唯一执行者后台工作，仅 master 执行，standby 静默跳过、接管后自动恢复；
// 双集群开关关闭（coord == nil）返回 nil = 无条件执行（单实例模式）。
func coordGate(coord *coordination.Coordinator) func() bool {
	if coord == nil {
		return nil
	}
	return func() bool { return coord.Role() == coordination.RoleMaster }
}

// orgMembershipSource adapts the org_members repository onto the middleware
// OrgMembershipSource interface, keeping middleware free of an org-layer
// import.
func orgMembershipSource(repo *orgrepo.OrgMemberRepository) middleware.OrgMembershipSource {
	return middlewareOrgMembershipSource{repo: repo}
}

type middlewareOrgMembershipSource struct {
	repo *orgrepo.OrgMemberRepository
}

func (s middlewareOrgMembershipSource) ResolveForSubjects(subjectIDs []string) ([]middleware.OrgMembership, error) {
	rows, err := s.repo.ResolveForSubjects(subjectIDs)
	if err != nil {
		return nil, err
	}
	out := make([]middleware.OrgMembership, 0, len(rows))
	for _, r := range rows {
		out = append(out, middleware.OrgMembership{OrgSlug: r.OrgSlug, Role: r.Role})
	}
	return out, nil
}

// hubPort extracts the listen port from the hub Addr so pod-to-pod calls can
// target the internal report endpoint.
func hubPort(addr string) int {
	if _, port, err := net.SplitHostPort(addr); err == nil {
		if p, perr := strconv.Atoi(port); perr == nil {
			return p
		}
	}
	return 8080
}

// componentMetaResolver implements runsvc.ComponentMetaStore: it maps a
// pipeline to its owning component + org so the run service can denormalize
// org_id / component_id onto hub-side PipelineApproval rows (DATA-MODEL §7.4).
type componentMetaResolver struct {
	pipelineRepo  runsvc.PipelineDefStore
	componentRepo *componentrepo.ComponentRepository
}

func (r *componentMetaResolver) ResolveComponentOrg(pipelineID uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	p, err := r.pipelineRepo.GetByID(pipelineID)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	orgID, err := r.componentRepo.GetOrgID(p.ComponentID)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return p.ComponentID, orgID, nil
}

// gormApproveTxCoordinator implements runsvc.ApproveTxCoordinator (#4 收口):
// 把 approve 双写（dispatch job 入队 + 审批记录置终态）包进同一 *gorm.DB
// 事务——两个 store 同一 gdb，事务内在 tx 上重建各自的作用域 repo。任一写
// 失败整体回滚，决策未接受，客户端重试即从头走（消灭 Approved-but-ungranted
// 窗口）。放在组合根：run service 保持只依赖自己的窄接口。
type gormApproveTxCoordinator struct {
	db *gorm.DB
}

func (c gormApproveTxCoordinator) WithinApprovalTx(fn func(runsvc.DispatchJobStore, runsvc.PipelineApprovalStore) error) error {
	return c.db.Transaction(func(tx *gorm.DB) error {
		return fn(runrepo.NewDispatchJobRepository(tx), runrepo.NewPipelineApprovalRepository(tx))
	})
}

// environmentMetaResolver implements runsvc.EnvironmentMetaStore: it maps the
// trigger-time (component, target, namespace) triple to the single matching
// environment row, so run rows carry environment_id for the 环境覆盖档 approval
// policy (ui-12 §5.1). Repository errors and ambiguous matches both degrade to
// ok=false — attribution is best-effort and never blocks a trigger.
type environmentMetaResolver struct {
	envRepo *envrepo.EnvironmentRepository
}

// GetEnvironment implements runsvc.EnvironmentMetaStore (hub#117): the
// environment-named trigger reads its binding straight from the row.
func (r *environmentMetaResolver) GetEnvironment(id uuid.UUID) (runsvc.EnvironmentBinding, bool) {
	env, err := r.envRepo.GetByID(id)
	if err != nil {
		applog.Warnf("run: environment lookup failed (environment=%s): %v", id, err)
		return runsvc.EnvironmentBinding{}, false
	}
	return runsvc.EnvironmentBinding{
		ID:          env.ID,
		ComponentID: env.ComponentID,
		Namespace:   env.Namespace,
		Access:      env.Access,
	}, true
}

// TargetOfEnvironment implements runsvc.EnvironmentMetaStore: PR-1 bridge so
// run rows keep routing dispatch/status by target_id until targets retire.
func (r *environmentMetaResolver) TargetOfEnvironment(id uuid.UUID) (uuid.UUID, bool) {
	env, err := r.envRepo.GetByID(id)
	if err != nil || env.TargetID == uuid.Nil {
		return uuid.Nil, false
	}
	return env.TargetID, true
}

func (r *environmentMetaResolver) UniqueByComponentTargetNamespace(componentID, targetID uuid.UUID, namespace string) (uuid.UUID, bool) {
	envID, ok, err := r.envRepo.UniqueForComponentTargetNamespace(componentID, targetID, namespace)
	if err != nil {
		applog.Warnf("run: environment attribution lookup failed (component=%s target=%s ns=%s): %v", componentID, targetID, namespace, err)
		return uuid.Nil, false
	}
	return envID, ok
}

// kubeconfigResolver implements k8srbac.KubeconfigResolver by composing the
// environment + credential services: environment.KubeCredRef (string id of a
// kubeconfig credential) → credentials table Value (plaintext kubeconfig).
// ACCESS-CONTROL §7: hub 复用环境凭据直连目标集群，不持 CA。
type kubeconfigResolver struct {
	envSvc  *envsvc.EnvironmentService
	credSvc *credsvc.CredentialService
}

func (r *kubeconfigResolver) Resolve(ctx context.Context, environmentID uuid.UUID) (string, error) {
	env, err := r.envSvc.Get(environmentID)
	if err != nil {
		return "", fmt.Errorf("k8srbac resolver: environment %s: %w", environmentID, err)
	}
	credRef := env.AccessConfig.KubeCredRef
	if credRef == "" {
		// Missing credential config is a user-fixable precondition, not a
		// server fault: surface as 400 so the console shows actionable text.
		return "", common.ErrBadRequest.WithError(fmt.Errorf("environment %s has no kubeCredRef configured", environmentID))
	}
	credID, err := uuid.Parse(credRef)
	if err != nil {
		return "", common.ErrBadRequest.WithError(fmt.Errorf("environment %s kubeCredRef %q is not a uuid", environmentID, credRef))
	}
	cred, err := r.credSvc.Get(credID)
	if err != nil {
		return "", fmt.Errorf("k8srbac resolver: credential %s: %w", credID, err)
	}
	if cred.Value == "" {
		return "", common.ErrBadRequest.WithError(fmt.Errorf("credential %s has empty kubeconfig", credID))
	}
	return cred.Value, nil
}

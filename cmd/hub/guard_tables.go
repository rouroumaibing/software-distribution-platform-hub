package main

import (
	"net/http"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/coordination"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// domainRules is the DomainWriteGuard rule table (§10 / B1 域写守卫): 裸 api
// 上面向 console 的写端点按资源域收口。规则表是「哪些裸写已关」的唯一真源；
// 未列出的写路由放行（fail-open），runner 机器流端点在
// middleware.RunnerFlowWhitelist 里显式留观。
func domainRules() []middleware.DomainRule {
	return []middleware.DomainRule{
		// —— 平台域（iam:user:manage）：组织 / 目录 / 环境接入 / 凭证 / 环境组 / 全局资源
		{Method: http.MethodPost, Path: "/api/v1/orgs", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionOrgManage},
		{Method: http.MethodPut, Path: "/api/v1/orgs/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionOrgManage},
		// —— 父资源管理员规则族（shared/features/service-group.md §5.3）：
		// 写动作要求主体是目标父资源（或其祖先）的管理员；判定为否时回退平台权限
		// （iam:user:manage），两者皆无 → 403（fail-closed）。
		{Method: http.MethodPost, Path: "/api/v1/service-groups", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentOrg, BodyField: "orgId"},
		{Method: http.MethodPut, Path: "/api/v1/service-groups/:id", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentServiceGroup, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/service-groups/:id", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentServiceGroup, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/services", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentServiceGroup, BodyField: "serviceGroupId"},
		{Method: http.MethodPut, Path: "/api/v1/services/:id", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentService, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/services/:id", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentService, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/environments", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionEnvironmentCreate},
		{Method: http.MethodPut, Path: "/api/v1/environments/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodDelete, Path: "/api/v1/environments/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPost, Path: "/api/v1/environments/:id/test", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPost, Path: "/api/v1/credentials", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPut, Path: "/api/v1/credentials/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodDelete, Path: "/api/v1/credentials/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPost, Path: "/api/v1/credentials/parse-kubeconfig", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPost, Path: "/api/v1/environment-groups", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPut, Path: "/api/v1/environment-groups/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodDelete, Path: "/api/v1/environment-groups/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		// —— 组件创建 / 变量组本体 / 全局发布单：无组件 id 或全局资源，收平台组
		{Method: http.MethodPost, Path: "/api/v1/components", Kind: middleware.DomainKindParent, Permission: permmodels.ActionComponentCreate, Parent: middleware.ParentService, BodyField: "serviceId"},
		{Method: http.MethodPost, Path: "/api/v1/variable-groups", Kind: middleware.DomainKindParent, Permission: permmodels.ActionUserManage, Parent: middleware.ParentServiceGroup, BodyField: "serviceGroupId"},
		{Method: http.MethodPost, Path: "/api/v1/releases", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodPut, Path: "/api/v1/releases/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		{Method: http.MethodDelete, Path: "/api/v1/releases/:id", Kind: middleware.DomainKindPlatform, Permission: permmodels.ActionUserManage},
		// —— 组件域（两段式 ownership + RBAC）：组件 / 流水线 / 阶段 / 任务
		{Method: http.MethodPut, Path: "/api/v1/components/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionComponentUpdate, Resource: middleware.ResourceComponent, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/components/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionComponentDelete, Resource: middleware.ResourceComponent, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineCreate, Resource: middleware.ResourceComponent, BodyField: "componentId"},
		{Method: http.MethodPut, Path: "/api/v1/pipelines/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourcePipeline, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/pipelines/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineDelete, Resource: middleware.ResourcePipeline, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/stages", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourcePipeline, Param: "id"},
		{Method: http.MethodPut, Path: "/api/v1/pipelines/:id/stages", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourcePipeline, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/versions/:version/rollback", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourcePipeline, Param: "id"},
		{Method: http.MethodPut, Path: "/api/v1/stages/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourceStage, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/stages/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourceStage, Param: "id"},
		{Method: http.MethodPost, Path: "/api/v1/stages/:id/tasks", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourceStage, Param: "id"},
		{Method: http.MethodPut, Path: "/api/v1/tasks/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourceTask, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/tasks/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionPipelineUpdate, Resource: middleware.ResourceTask, Param: "id"},
		{Method: http.MethodDelete, Path: "/api/v1/variable-group-bindings/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionComponentUpdate, Resource: middleware.ResourceVarBinding, Param: "id"},
		// #7 收口：制品删除是 console 面向动作，不适用 RunnerFlowWhitelist 的
		// 机器流豁免（上传/消费/扫描回写是 runner 通道，删除是人在删）。权限点
		// 复用 component:component:delete（种子实况：component-admin 有、
		// component-editor 无；平台 admin 走 /admin 绑定）。
		{Method: http.MethodDelete, Path: "/api/v1/artifacts/:id", Kind: middleware.DomainKindComponent, Permission: permmodels.ActionComponentDelete, Resource: middleware.ResourceArtifact, Param: "id"},
	}
}

// guardedRoutes lists every non-safe route template mounted under a guarded
// group (scoped / platformGroup / auditGroup). 守卫组的路由自带权限中间件
// （wrap 两段链 / RequirePlatformPermission / RequireAuditAccess / ops:manage），
// 不经 DomainWriteGuard 规则表。census 反向断言保证每个条目真实存在于引擎，
// 新增守卫组写路由漏登此处即启动失败——本表不是注释型文档（#8 收口）。
func guardedRoutes(coord *coordination.Coordinator) []middleware.RouteKey {
	routes := []middleware.RouteKey{
		// —— scoped：通知/令牌（用户自态）/ 运行与流水线（wrap 两段链）
		{Method: http.MethodPost, Path: "/api/v1/notifications/read-mark"},
		{Method: http.MethodPut, Path: "/api/v1/notifications/subscription"},
		{Method: http.MethodPost, Path: "/api/v1/me/tokens"},
		{Method: http.MethodDelete, Path: "/api/v1/me/tokens/:id"},
		// 个人信息：已认证用户改自己的姓名 / 邮箱（主体 = token sub，body 不带 user id）。
		{Method: http.MethodPut, Path: "/api/v1/me/profile"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/runs"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/runs/:runId/tasks/:taskName/decision"},
		{Method: http.MethodPost, Path: "/api/v1/runs/:id/tasks/:name/rollout"},
		{Method: http.MethodPost, Path: "/api/v1/runs/:id/redispatch"},
		{Method: http.MethodPost, Path: "/api/v1/runs/:id/cancel"},
		{Method: http.MethodPost, Path: "/api/v1/runs/:id/tasks/:name/rerun"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/triggers"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/triggers-preview"},
		{Method: http.MethodPut, Path: "/api/v1/pipelines/:id/triggers/:triggerId"},
		{Method: http.MethodDelete, Path: "/api/v1/pipelines/:id/triggers/:triggerId"},
		{Method: http.MethodPost, Path: "/api/v1/pipelines/:id/triggers/:triggerId/rotate"},
		{Method: http.MethodPut, Path: "/api/v1/components/:id/approval-policies"},
		{Method: http.MethodPost, Path: "/api/v1/components/:id/dependencies"},
		{Method: http.MethodDelete, Path: "/api/v1/components/:id/dependencies"},
		{Method: http.MethodPut, Path: "/api/v1/components/:id/env-configs/:envId"},
		{Method: http.MethodPost, Path: "/api/v1/components/:id/variable-group-bindings"},
		// —— platformGroup：平台设置 / 权限管理面（RequirePlatformPermission user:manage）
		{Method: http.MethodPut, Path: "/api/v1/platform/settings/change-window"},
		{Method: http.MethodPut, Path: "/api/v1/platform/settings/exec-capacity"},
		{Method: http.MethodPut, Path: "/api/v1/platform/settings/object-storage"},
		{Method: http.MethodPost, Path: "/api/v1/platform/settings/object-storage/test"},
		{Method: http.MethodPost, Path: "/api/v1/components/:id/role-bindings"},
		{Method: http.MethodDelete, Path: "/api/v1/role-bindings/:id"},
		// 服务群 / 服务管理员绑定（shared/features/service-group.md §3.2）：守卫在
		// handler 内（CanManage 需查库判「该资源的管理员」，规则表表达不了）。
		{Method: http.MethodPost, Path: "/api/v1/service-groups/:id/role-bindings"},
		{Method: http.MethodPost, Path: "/api/v1/services/:id/role-bindings"},
		{Method: http.MethodDelete, Path: "/api/v1/service-role-bindings/:id"},
		// 变量组改删：守卫在 handler 内（RequireParentAdmin 需从变量组 id 反查
		// 所属服务群，规则表的 param/body 形态表达不了）。
		{Method: http.MethodPut, Path: "/api/v1/variable-groups/:id"},
		{Method: http.MethodDelete, Path: "/api/v1/variable-groups/:id"},
		{Method: http.MethodPost, Path: "/api/v1/platform-roles"},
		{Method: http.MethodPut, Path: "/api/v1/platform-roles/:id"},
		{Method: http.MethodDelete, Path: "/api/v1/platform-roles/:id"},
		{Method: http.MethodPost, Path: "/api/v1/platform-role-bindings"},
		{Method: http.MethodDelete, Path: "/api/v1/platform-role-bindings/:id"},
		{Method: http.MethodDelete, Path: "/api/v1/orgs/:id"},
		{Method: http.MethodPost, Path: "/api/v1/org-memberships"},
		{Method: http.MethodDelete, Path: "/api/v1/org-memberships/:id"},
		{Method: http.MethodPost, Path: "/api/v1/component-roles"},
		{Method: http.MethodPut, Path: "/api/v1/component-roles/:id"},
		{Method: http.MethodDelete, Path: "/api/v1/component-roles/:id"},
		{Method: http.MethodPut, Path: "/api/v1/resource-ownership"},
		{Method: http.MethodDelete, Path: "/api/v1/resource-ownership"},
		{Method: http.MethodPut, Path: "/api/v1/role-api-mappings"},
		{Method: http.MethodDelete, Path: "/api/v1/role-api-mappings/:id"},
		{Method: http.MethodPost, Path: "/api/v1/permission-requests"},
		{Method: http.MethodPost, Path: "/api/v1/permission-requests/:id/approve"},
		{Method: http.MethodPost, Path: "/api/v1/permission-requests/:id/reject"},
		{Method: http.MethodPost, Path: "/api/v1/keycloak/users"},
		{Method: http.MethodPut, Path: "/api/v1/keycloak/users/:id"},
		{Method: http.MethodPut, Path: "/api/v1/keycloak/users/:id/password"},
		{Method: http.MethodDelete, Path: "/api/v1/keycloak/users/:id"},
		{Method: http.MethodPost, Path: "/api/v1/keycloak/groups"},
		{Method: http.MethodDelete, Path: "/api/v1/keycloak/groups/:id"},
		{Method: http.MethodPut, Path: "/api/v1/keycloak/groups/:id/members/:userId"},
		{Method: http.MethodDelete, Path: "/api/v1/keycloak/groups/:id/members/:userId"},
		{Method: http.MethodPost, Path: "/api/v1/users"},
		{Method: http.MethodDelete, Path: "/api/v1/users/:id"},
		{Method: http.MethodPost, Path: "/api/v1/organizations/:org/groups"},
		{Method: http.MethodPost, Path: "/api/v1/organizations/:org/groups/:group/users/:userId"},
		{Method: http.MethodDelete, Path: "/api/v1/organizations/:org/groups/:group/users/:userId"},
		{Method: http.MethodDelete, Path: "/api/v1/organizations/:org/groups/:group"},
		{Method: http.MethodPost, Path: "/api/v1/identityprovider"},
		{Method: http.MethodPut, Path: "/api/v1/identityprovider/:alias"},
		{Method: http.MethodDelete, Path: "/api/v1/identityprovider/:alias"},
		{Method: http.MethodPut, Path: "/api/v1/login"},
		{Method: http.MethodPost, Path: "/api/v1/cluster-permissions"},
		{Method: http.MethodPost, Path: "/api/v1/cluster-permissions/:id/revoke"},
		{Method: http.MethodDelete, Path: "/api/v1/cluster-permissions/:id"},
	}
	// coordination drain 条件挂载（coord 未启用时引擎上无此路由，登记也须
	// 条件化——census 双向断言会抓无条件登记造成的 dangling），与 main 里
	// `if coord != nil` 的 AdminHandler 挂载点保持同一条件。
	if coord != nil {
		routes = append(routes, middleware.RouteKey{Method: http.MethodPost, Path: "/api/v1/admin/coordination/drain"})
	}
	return routes
}

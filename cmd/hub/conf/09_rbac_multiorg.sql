-- ============================================================
-- 09_rbac_multiorg.sql — §7 两层 RBAC 预置角色（多 org 目标态）
-- 表: platform_roles, component_roles, platform_role_bindings
-- 说明:
--   * 预置角色 OrgID 为 NULL（built-in / 全局），与 V1 内置角色一致；
--     各 org 的自定义角色由运行时创建。
--   * actions 为 JSONB 数组，取值见 DATA-MODEL §7.2 / §7.3。
--   * 平台权限种子（platform_roles / platform_role_bindings）的主键由
--     gen_random_uuid() 生成，判重按自然键（角色 name / 绑定主体+角色）。
--     内置角色名由 partial unique index 保证全局唯一（org_id IS NULL），
--     绑定重复由 NOT EXISTS 按生效判重挡住，与 hub 启动播种同语义。
-- ============================================================

-- ---------- 平台级角色 ----------
INSERT INTO platform_roles (id, org_id, name, description, actions, is_system, created_at) VALUES
(gen_random_uuid(), NULL, 'admin',
 '平台管理员：全部页面与全局动作（角色名对齐 console L1 守卫与 realm 角色）',
 '["console:overview:view","console:servicetree:view","console:settings:view","org:org:manage","iam:user:manage","ops:ops:manage","component:component:create","environment:environment:create"]'::jsonb,
 true, now()),
(gen_random_uuid(), NULL, 'viewer',
 '平台只读：仅页面查看',
 '["console:overview:view","console:servicetree:view","console:settings:view"]'::jsonb,
 true, now())
ON CONFLICT (name) WHERE org_id IS NULL DO NOTHING;

-- ---------- 组件级角色（ArgoCD Project-scoped 风格） ----------
-- 组件角色 ID 仍沿用确定前缀：06_permissions.sql 的演示绑定在其之前导入并按 ID 引用。
-- 它们是演示数据（主体为 dev-keycloak-sub-*），不构成高权对象的可预测标识。
INSERT INTO component_roles (id, org_id, name, description, actions, is_system, created_at) VALUES
('f2000000-0000-0000-0000-000000000001', NULL, 'component-viewer',
 '组件只读',
 '["component:component:read","pipeline:pipeline:read","config:config:read","artifact:artifact:read"]'::jsonb,
 true, now()),
('f2000000-0000-0000-0000-000000000002', NULL, 'component-editor',
 '组件编辑 + 触发流水线',
 '["component:component:read","component:component:update","pipeline:pipeline:read","pipeline:pipeline:create","pipeline:pipeline:update","pipeline:pipeline:delete","pipeline:pipeline:trigger","config:config:read","config:config:update","artifact:artifact:read","artifact:artifact:download"]'::jsonb,
 true, now()),
('f2000000-0000-0000-0000-000000000003', NULL, 'component-approver',
 '组件审批人（仅 approver 持有审批决策）',
 '["component:component:read","pipeline:pipeline:read","pipeline:approval:approve","artifact:artifact:read"]'::jsonb,
 true, now()),
('f2000000-0000-0000-0000-000000000004', NULL, 'component-admin',
 '组件管理员：组件全部动作（创建组件的 owner 自动绑定此角色，见 §7.4）',
 '["component:component:read","component:component:update","component:component:delete","component:component:create","component:component:manage","pipeline:pipeline:read","pipeline:pipeline:create","pipeline:pipeline:update","pipeline:pipeline:delete","pipeline:pipeline:trigger","pipeline:approval:approve","config:config:read","config:config:update","artifact:artifact:read","artifact:artifact:download"]'::jsonb,
 true, now())
ON CONFLICT (id) DO NOTHING;

-- ---------- 平台级绑定（C-10 / ACCOUNT-PERMISSION-MODEL §10 #15 的可达性种子） ----------
-- 为什么必须种：D2①（hub 表是唯一权限权威）落地 + 打开鉴权后，若一条平台级绑定
-- 都没有，就会出现「鉴权已开、人确实是管理员、但没有任何主体持有平台级权限」
-- —— 连配置权限的入口都进不去（plans/ACCOUNT-PERMISSION-DECISIONS.md §2.5）。
--
-- 为什么用**组**而不是用户：用户绑定的主体是 Keycloak `sub`，运行时才生成，
-- 无法写进静态 SQL；组主体与 sub 无关，可随本文件导入。
--
-- 前置（realm 侧，已随 realm JSON 补齐）：realm `sdp` 现在含顶层组 `/admin`，
--   且预置用户 `admin` 已加入它（见
--   build/hub/charts/software-distribution-platform-hub/templates/keycloak-realm-configmap.yaml
--   的顶层 `groups` 与 `users[admin].groups`）。`sdp-console` 的 groups mapper 已挂
--   且 `full.path=true`，故 claim 里的值是 **`/admin`**（带前导斜杠，§5.3）。
--   ⚠️ `--import-realm` **不覆盖已存在的 realm**：既有安装需手工在 Keycloak 里建组
--   并加人（或删 realm 重装），否则本绑定解析不到主体 —— 表现为开启鉴权后平台级
--   路由恒 403（ACCOUNT-PERMISSION-MODEL §5.3「装了没数据」）。
--
-- 主体格式按 §5.3 写死：`subject_type='group'` 时 subject_id 必须与 token claim
-- **逐字一致**；本 realm 挂的是 `full.path=true`，故**带前导斜杠**。
-- 注意 `/org:` 是保留前缀（组织维度，不得作为 RBAC 主体）—— 本行不是该前缀。
--
-- platform_role_id 从 platform_roles 按 name 现取，不在 SQL 里写死角色 UUID；
-- NOT EXISTS 仅挡生效中的重复绑定（expires_at IS NULL OR > now），与仓库
-- ExistsActive 一致，过期后允许重投。
INSERT INTO platform_role_bindings (id, org_id, subject_type, subject_id, platform_role_id, expires_at, created_at)
SELECT gen_random_uuid(), NULL, 'group', '/admin', pr.id, NULL, now()
FROM platform_roles pr
WHERE pr.name = 'admin' AND pr.org_id IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM platform_role_bindings b
    WHERE b.org_id IS NULL
      AND b.subject_type = 'group'
      AND b.subject_id = '/admin'
      AND b.platform_role_id = pr.id
      AND (b.expires_at IS NULL OR b.expires_at > now())
  );

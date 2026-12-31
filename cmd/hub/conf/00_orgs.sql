-- ============================================================
-- 00_orgs.sql — 组织 + 服务群（服务树根）
-- 对应页面: 总览(Dashboard)、平台管理
-- 表: orgs, service_groups
-- 约定: 所有 ID 使用确定性 UUID(前缀区分实体类型), 供后续
--       文件外键引用; ON CONFLICT DO NOTHING 保证可重复导入。
-- 前缀: a1=orgs, a2=service_groups
-- ============================================================

-- 组织: 平台工程部(中性示例, 不与 hub 读时自举的 Default/default 冲突)
INSERT INTO orgs (id, name, slug, created_at, updated_at) VALUES
('a1000000-0000-0000-0000-000000000001', '平台工程部', 'platform-eng',
 now() - interval '90 days', now() - interval '90 days')
ON CONFLICT (id) DO NOTHING;

-- 服务群: 服务树的根, 经 org_id 归属组织(一组织多服务群,
-- shared/features/service-group.md §2.1); 业务服务挂在 services 表, 见 01_services.sql。
INSERT INTO service_groups (id, org_id, name, description, created_at, updated_at) VALUES
('a2000000-0000-0000-0000-000000000001', 'a1000000-0000-0000-0000-000000000001', 'platform-eng-core', '平台工程核心服务群',
 now() - interval '90 days', now() - interval '90 days')
ON CONFLICT (id) DO NOTHING;

-- ============================================================
-- 03_targets.sql — 接入目标注册表
-- 对应页面: 平台管理-接入管理
-- 表: targets
-- 前缀: c1=targets
-- 说明: status 是运维维护的可达性标记（hub 不自动翻转），
--       这里只是测试初始值。
-- ============================================================

INSERT INTO targets (id, name, vendor, region, status, created_at, updated_at) VALUES
('c1000000-0000-0000-0000-000000000001', 'kind-dev',     'kind',    'local',  'online',  now() - interval '85 days', now() - interval '2 minutes'),
('c1000000-0000-0000-0000-000000000002', 'staging-01',   'k3s',     'cn-east','online',  now() - interval '85 days', now() - interval '5 minutes'),
('c1000000-0000-0000-0000-000000000003', 'prod-east-1',  'kubernetes','cn-east','offline', now() - interval '85 days', now() - interval '30 days')
ON CONFLICT (id) DO NOTHING;

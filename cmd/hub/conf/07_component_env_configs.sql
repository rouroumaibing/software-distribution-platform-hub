-- ============================================================
-- 07_component_env_configs.sql — 组件环境配置（每环境一份 values 文档）
-- 对应页面: 组件详情-环境-参数配置
-- 表: component_env_configs
-- 前缀: f1=component_env_configs
-- 说明: 每个 (component, environment) 一份文档，版本单调递增、只追加。
--       overrides 只存用户显式覆盖的键（省略的键沿用 chart 默认值）；
--       secret 不进 values，secret_refs 引用目标集群中已有的 Secret，
--       部署时由 exec 容器物化为 Kubernetes Secret 供 chart 的 secretKeyRef 使用。
--       运行记录通过 pipeline_runs.config_snapshot_id 钉住当次使用的版本。
-- ============================================================

INSERT INTO component_env_configs (id, component_id, environment_id, version, comment, overrides, chart_values, secret_refs, created_by, created_at) VALUES
-- order-service dev: 1 副本
('f1000000-0000-0000-0000-000000000001', 'b2000000-0000-0000-0000-000000000004', 'c2000000-0000-0000-0000-000000000001', 1, '初始配置：开发环境 1 副本',
 '{"replica":{"count":1}}', '{}', '{}', NULL, now() - interval '20 days'),
-- order-service staging: 2 副本 + 订单库密码
('f1000000-0000-0000-0000-000000000002', 'b2000000-0000-0000-0000-000000000004', 'c2000000-0000-0000-0000-000000000002', 1, '初始配置：预发 2 副本 + 订单库密码',
 '{"replica":{"count":2}}', '{}',
 '{"db.password":{"ref":"secret/order-db","secret":"order-db","key":"password"}}',
 NULL, now() - interval '20 days'),
-- order-service prod: 3 副本 + 订单库密码
('f1000000-0000-0000-0000-000000000003', 'b2000000-0000-0000-0000-000000000004', 'c2000000-0000-0000-0000-000000000003', 1, '初始配置：生产 3 副本 + 订单库密码',
 '{"replica":{"count":3}}', '{}',
 '{"db.password":{"ref":"secret/order-db","secret":"order-db","key":"password"}}',
 NULL, now() - interval '30 days'),
-- api-gateway dev: 1 副本 + 限流 100 QPS
('f1000000-0000-0000-0000-000000000004', 'b2000000-0000-0000-0000-000000000001', 'c2000000-0000-0000-0000-000000000004', 1, '初始配置：开发 1 副本、限流 100',
 '{"replica":{"count":1},"rateLimit":{"qps":100}}', '{}', '{}', NULL, now() - interval '28 days'),
-- api-gateway prod: 2 副本 + 限流 1000 QPS
('f1000000-0000-0000-0000-000000000005', 'b2000000-0000-0000-0000-000000000001', 'c2000000-0000-0000-0000-000000000005', 1, '初始配置：生产 2 副本、限流 1000',
 '{"replica":{"count":2},"rateLimit":{"qps":1000}}', '{}', '{}', NULL, now() - interval '28 days')
ON CONFLICT (id) DO NOTHING;

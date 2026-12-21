-- 0028: pipeline_runs 记录当次运行使用的组件环境配置版本。
--
-- trigger 时按 run 绑定的环境查 component_env_configs 最新版本，把 id 钉在
-- run 行上：运行详情据此展示「本次部署用了哪份 values」，任务重跑据此决定
-- 沿用原配置还是刷新到最新版本。环境未绑定配置文档时为 NULL。
-- 幂等。

ALTER TABLE pipeline_runs
    ADD COLUMN IF NOT EXISTS config_snapshot_id uuid;

CREATE INDEX IF NOT EXISTS idx_pipeline_runs_config_snapshot_id
    ON pipeline_runs (config_snapshot_id);

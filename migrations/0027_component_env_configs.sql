-- 0027: 组件配置改为「每环境一份 values 文档」（component_env_configs），
-- 取代扁平行模型 component_configs / component_config_history /
-- component_config_snapshots。
--
-- 新模型只存用户显式覆盖的键（overrides）与部署时观察到的 chart 默认值
-- （chart_values）；secret 不进 values，走 secret_refs 引用，部署时物化为
-- Kubernetes Secret。版本按 (component, environment) 单调递增、只追加，
-- run 通过 config_snapshot_id 钉住当次使用的版本。
--
-- 旧三表直接 DROP（当前版本未定版，无兼容包袱）。幂等。

BEGIN;

CREATE TABLE IF NOT EXISTS component_env_configs (
    id              uuid primary key default gen_random_uuid(),
    component_id    uuid not null,
    environment_id  uuid not null,
    version         bigint not null,
    comment         varchar(512),
    overrides       jsonb not null default '{}'::jsonb,
    chart_values    jsonb not null default '{}'::jsonb,
    secret_refs     jsonb not null default '{}'::jsonb,
    created_by      varchar(128),
    created_at      timestamptz not null default now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_component_env_configs_scope_version
    ON component_env_configs (component_id, environment_id, version);

DROP TABLE IF EXISTS component_config_snapshots;
DROP TABLE IF EXISTS component_config_history;
DROP TABLE IF EXISTS component_configs;

COMMIT;

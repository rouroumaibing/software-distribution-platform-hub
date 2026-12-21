-- 0027: 组件配置改为「每环境一份 values 文档」（component_env_configs），
-- 取代扁平行模型 component_configs / component_config_history /
-- component_config_snapshots。
--
-- 新模型只存用户显式覆盖的键（overrides）与保存时固化的组件 chart 默认值
-- 快照（base_chart_values，用于标记「自上次保存后 chart 新增了哪些键」）；
-- 默认值本体是组件级的，见 0029。secret 不进 values，走 secret_refs 引用，
-- 部署时物化为 Kubernetes Secret。版本按 (component, environment) 单调递增、
-- 只追加，run 通过 config_snapshot_id 钉住当次使用的版本。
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
    base_chart_values jsonb not null default '{}'::jsonb,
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

-- 0029: chart 默认值为组件级表。
--
-- component_chart_values：每组件一行，存最近一次成功 Build 产出的
-- values.yaml。同一组件的全部环境共用一份默认值，随构建更新；环境配置
-- 表只存用户显式覆盖与保存时的默认值快照（base_chart_values，见 0027）。
-- 幂等。

BEGIN;

CREATE TABLE IF NOT EXISTS component_chart_values (
    component_id   uuid primary key,
    values         jsonb not null default '{}'::jsonb,
    source         varchar(512),
    chart_name     varchar(128),
    chart_version  varchar(64),
    last_run_id    uuid,
    updated_at     timestamptz not null default now()
);

COMMIT;

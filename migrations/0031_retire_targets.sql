-- 0031: 退役「接入目标（targets）」领域（hub issue #117 PR-2）。
--
-- targets 是 runner 时代的产物：runner 部署在目标集群里，run 必须先选一个
-- 「装了 runner 的目标」。runner 通道已退役（hub#38），执行由 hub exec 直连
-- 集群，PR-1（2349d5f）已让 run 调度以 environment_id 为锚；本迁移把 targets
-- 表与三张表上的 target_id 列物理删除，并把 pipeline_runs.environment_id
-- 收紧为 NOT NULL（环境成为唯一对接单元）。
--
-- 当前无 release 版本，不考虑兼容性（与 0030 同一裁定）；environment_id 无法
-- 回填的历史 run（PR-1 前触发、环境已删）直接删除，不保留。
-- 无升级场景，不设备份步骤；若未来需要保留存量库，先：
--   pg_dump -t targets -t environments -t pipeline_runs -t dispatch_jobs <db> > before-0031.sql
--
-- 顺序不可调换：
--   1. 先删 dispatch_jobs 上含 target_id 的复合索引（PG DROP COLUMN 会连带删
--      单列索引，但复合索引须显式删，否则 42704）。
--   2. 回填 environment_id 必须在删 environments.target_id 之前（回填靠它反查）。
--   3. 删 environment_id IS NULL 的 run 之前，先删其 dispatch_jobs（无 FK，
--      不删会留孤儿行）。
--
-- 幂等：列 / 表不存在时为空操作；回填与删除用 WHERE 自然落空。
-- 前置：environments / pipeline_runs / dispatch_jobs 三表由 AutoMigrate 建，
-- 引导库（0001-0005）若不存在会在第一步 RAISE，不会静默跳过。

DO $$
BEGIN
    IF to_regclass('public.environments') IS NULL
       OR to_regclass('public.pipeline_runs') IS NULL
       OR to_regclass('public.dispatch_jobs') IS NULL THEN
        RAISE EXCEPTION '0031: environments / pipeline_runs / dispatch_jobs 不存在；请先启动 hub 让 AutoMigrate 建表';
    END IF;
END $$;

BEGIN;

-- 1. 含 target_id 的复合索引
DROP INDEX IF EXISTS idx_dispatch_jobs_target_state_created;

-- 2. 回填：environment_id 为空的 run 按 (component, target, namespace) 反查环境。
--    反查无歧义：environments 对 (component_id, target_id, namespace) 唯一。
--    仅在 target_id 列仍在时执行（重复执行时列已删，整段跳过）。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_schema = 'public' AND table_name = 'environments' AND column_name = 'target_id') THEN
        UPDATE pipeline_runs r
           SET environment_id = e.id
          FROM environments e
         WHERE r.environment_id IS NULL
           AND e.target_id = r.target_id
           AND e.namespace = r.cr_namespace;
    END IF;
END $$;

-- 3. 删无法回填的 run 及其 dispatch 行。两类都不可用：environment_id 为空
--    （PR-1 前触发且环境已删），或指向已不存在的环境（PR-1 过渡期删环境
--       未连带删 run 留下的孤儿，本机实测 1 行）。
DELETE FROM dispatch_jobs
 WHERE pipeline_run_id IN (
       SELECT r.id FROM pipeline_runs r
        WHERE r.environment_id IS NULL
           OR NOT EXISTS (SELECT 1 FROM environments e WHERE e.id = r.environment_id));
DELETE FROM pipeline_runs r
 WHERE r.environment_id IS NULL
    OR NOT EXISTS (SELECT 1 FROM environments e WHERE e.id = r.environment_id);

-- 4. 删列（单列索引随列删除）
ALTER TABLE environments   DROP COLUMN IF EXISTS target_id;
ALTER TABLE pipeline_runs  DROP COLUMN IF EXISTS target_id;
ALTER TABLE dispatch_jobs  DROP COLUMN IF EXISTS target_id;

-- 5. 收紧：环境成为 run 的必选锚点
ALTER TABLE pipeline_runs ALTER COLUMN environment_id SET NOT NULL;

-- 6. 删表
DROP TABLE IF EXISTS targets;

COMMIT;

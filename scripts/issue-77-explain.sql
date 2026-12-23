-- issue-77-explain.sql — hub#77 云上 PG 索引审计（EXPLAIN ANALYZE, BUFFERS）
--
-- 只读：不改 schema、不写数据。对 console 列表面涉及的 9 个分页查询，各跑一条
-- EXPLAIN (ANALYZE, BUFFERS)，并先记录表量级（结论只对当前量级有效，表头须注明）。
-- WHERE / ORDER 形状取自 repository 代码，不是手写近似：
--   1 run/repository/dispatch_job.go       ListPendingExec   (executor 热路径)
--   2 permission/repository/audit_log.go   Query             (增长最快，无任何索引)
--   3 run/repository/pipeline_run.go       FindAll           (默认 created_at desc)
--   4 run/repository/rollout_run.go        List
--   5 run/repository/task_run_log.go       ListByRunTask     (大对象行，注意 TOAST)
--   6 run/repository/approval.go           ListCenter        (view = pending)
--   7 artifact/repository/artifact.go      ListDeployableVersions
--   8 component/repository/env_config.go   ListVersions
--   9 pipeline/repository/version.go       ListByPipelineID
--
-- 用法（云上 PG pod 内执行；形态与 pytest common/clients.py 的 query() 一致：单容器 pod，不指定 -c）：
--   kubectl exec -n sdp-workflow "${PG_POD}" -- \
--     psql -U postgresql -d CMDB -v ON_ERROR_STOP=1 \
--     -v component_id="$(kubectl exec -n sdp-workflow "${PG_POD}" -- psql -U postgresql -d CMDB -tA -c "SELECT id FROM components LIMIT 1")" \
--     -f - < scripts/issue-77-explain.sql > tmp/issue-77-explain/$(date +%F).txt
--
-- 执行前替换：
--   :'component_id' / :'pipeline_id' / :'run_id' / :'task_name' / :'environment_id' / :'subject'
--   subject 是 audit_log.subject 的真值 = Keycloak sub（UUID），不是用户名；取法：
--     SELECT DISTINCT subject FROM audit_log LIMIT 5;
--   用 psql -v 传入，取一条真实数据的 id（第 0 节 sample 查询给出取法）。
--   未传时 psql 对 :'var' 展开为空串导致语法错——这是刻意的 fail-closed，避免对
--   假 id 跑出无意义的 EXPLAIN。
--
-- 把输出贴回 hub#77 时每条附：Execution Time / Buffers shared hit vs read / 是否 Seq Scan。

\timing off
\echo ===== 0. 量级与样本 id（结论只对这些量级有效）=====
SELECT 'dispatch_jobs'    AS tbl, count(*) FROM dispatch_jobs
UNION ALL SELECT 'audit_log',        count(*) FROM audit_log
UNION ALL SELECT 'pipeline_runs',     count(*) FROM pipeline_runs
UNION ALL SELECT 'rollout_runs',      count(*) FROM rollout_runs
UNION ALL SELECT 'task_run_logs',     count(*) FROM task_run_logs
UNION ALL SELECT 'pipeline_approvals',count(*) FROM pipeline_approvals
UNION ALL SELECT 'artifacts',         count(*) FROM artifacts
UNION ALL SELECT 'component_env_configs', count(*) FROM component_env_configs
UNION ALL SELECT 'pipeline_versions', count(*) FROM pipeline_versions;

\echo --- sample ids（用 -v 传回给下面的 EXPLAIN）---
SELECT 'component_id'  AS k, (SELECT id FROM components   WHERE deleted_at IS NULL LIMIT 1)           AS v
UNION ALL SELECT 'pipeline_id',   (SELECT pipeline_id FROM pipeline_versions LIMIT 1)
UNION ALL SELECT 'run_id',        (SELECT id FROM pipeline_runs ORDER BY created_at DESC LIMIT 1)
UNION ALL SELECT 'task_name',     (SELECT task_name FROM task_run_logs LIMIT 1)::text
UNION ALL SELECT 'environment_id',(SELECT environment_id FROM component_env_configs LIMIT 1)::text;

\echo
\echo ===== 1. ListPendingExec（executor 每 tick；冷/热各一次）=====
\echo --- exec_kind 枚举真值: kubernetes | vm (run/models/dispatch_job.go ExecKindKubernetes/ExecKindVM)
\echo --- 1a. 冷缓存：首跑。冷/热以 Buffers: shared read vs hit 判定；不逐页驱逐生产库。
\echo --- 1a. EXPLAIN（首跑）
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM dispatch_jobs
WHERE exec_kind IN ('kubernetes', 'vm')
  AND (state = 'pending' OR (state = 'failed' AND next_retry_at <= now()))
ORDER BY created_at ASC
LIMIT 100;
\echo --- 1b. EXPLAIN（二跑，热缓存）
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM dispatch_jobs
WHERE exec_kind IN ('kubernetes', 'vm')
  AND (state = 'pending' OR (state = 'failed' AND next_retry_at <= now()))
ORDER BY created_at ASC
LIMIT 100;
\echo --- 1c. 候选形状 A：拆 UNION ALL（各走一次 (state, created_at) 索引）
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM (
  SELECT *, 0 AS pri FROM dispatch_jobs WHERE exec_kind IN ('kubernetes','vm') AND state = 'pending'
  UNION ALL
  SELECT *, 1 AS pri FROM dispatch_jobs WHERE exec_kind IN ('kubernetes','vm') AND state = 'failed' AND next_retry_at <= now()
) u ORDER BY created_at ASC LIMIT 100;
\echo --- 1d. 现有索引
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'dispatch_jobs';

\echo
\echo ===== 2. audit_log Query（增长最快；当前无索引）=====
\echo --- 2a. 典型列表面：按时间倒序分页
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM audit_log ORDER BY timestamp DESC LIMIT 20 OFFSET 0;
\echo --- 2b. 带主体过滤
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM audit_log WHERE subject = :'subject' ORDER BY timestamp DESC LIMIT 20;
\echo --- 2c. action 前缀 LIKE（注意是否走索引：普通 btree 对 LIKE '%...' 无效，仅前缀 LIKE 'xxx%' 可能走）
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM audit_log WHERE action LIKE 'pipeline.%' ORDER BY timestamp DESC LIMIT 20;
\echo --- 2d. reason ILIKE '%kw%'（预期 Seq Scan；判断是否可接受）
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM audit_log WHERE reason ILIKE '%error%' ORDER BY timestamp DESC LIMIT 20;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'audit_log';

\echo
\echo ===== 3. pipeline_runs FindAll（默认 created_at desc）=====
\echo --- 3a. 无过滤分页
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM pipeline_runs ORDER BY created_at DESC LIMIT 20 OFFSET 0;
\echo --- 3b. org 可见域 IN
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM pipeline_runs WHERE org_id IN ('00000000-0000-0000-0000-000000000000') ORDER BY created_at DESC LIMIT 20;
\echo --- 3c. component 过滤（JOIN pipelines）
EXPLAIN (ANALYZE, BUFFERS)
SELECT pipeline_runs.* FROM pipeline_runs
JOIN pipelines p ON p.id = pipeline_runs.pipeline_id
WHERE p.component_id = :'component_id' AND p.deleted_at IS NULL
ORDER BY pipeline_runs.created_at DESC LIMIT 20;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'pipeline_runs';

\echo
\echo ===== 4. rollout_runs List =====
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM rollout_runs
WHERE task_run_id IN (SELECT id FROM task_runs WHERE pipeline_run_id = :'run_id')
ORDER BY id DESC LIMIT 20 OFFSET 0;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'rollout_runs';

\echo
\echo ===== 5. task_run_logs ListByRunTask（大对象行；看 TOAST 与 Heap Fetches）=====
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM task_run_logs
WHERE pipeline_run_id = :'run_id' AND task_name = :'task_name'
ORDER BY created_at ASC, id ASC LIMIT 200;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'task_run_logs';
-- TOAST 占用（判断 Seq Scan 是否被大字段放大）
SELECT pg_size_pretty(pg_total_relation_size('task_run_logs')) AS total_with_toast,
       pg_size_pretty(pg_relation_size('task_run_logs'))        AS heap_only;

\echo
\echo ===== 6. pipeline_approvals ListCenter（view = pending）=====
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM pipeline_approvals WHERE status = 'Pending' ORDER BY created_at DESC LIMIT 50;
\echo --- 6b. pending view 带 subject 的真实形状 (approval.go assigneePendingClause)：OR + 两头通配 LIKE，btree 无法覆盖
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM pipeline_approvals
WHERE status = 'Pending' AND (assignee = '' OR assignee LIKE '%"admin"%')
ORDER BY created_at DESC LIMIT 50;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'pipeline_approvals';

\echo
\echo ===== 7. artifacts ListDeployableVersions =====
\echo --- 真实形状 (artifact/repository/artifact.go liveForComponent)：无 deleted_at，按 cleanup_state 排除逻辑删除行；
\echo --- 注意 LIMIT 是 defaultDeployableVersionFetchCap=2000，拉回后在 Go 内按 version 去重再截到 limit。
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM artifacts
WHERE component_id = :'component_id'
  AND cleanup_state <> 'pending_deletion'
  AND upload_status = 'ready'
ORDER BY created_at DESC
LIMIT 2000;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'artifacts';

\echo
\echo ===== 8. component_env_configs ListVersions =====
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM component_env_configs
WHERE component_id = :'component_id' AND environment_id = :'environment_id'
ORDER BY version DESC LIMIT 20;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'component_env_configs';

\echo
\echo ===== 9. pipeline_versions ListByPipelineID =====
EXPLAIN (ANALYZE, BUFFERS)
SELECT * FROM pipeline_versions WHERE pipeline_id = :'pipeline_id' ORDER BY version DESC LIMIT 20;
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'pipeline_versions';

\echo
\echo ===== hub 侧抓实际 SQL 的方法（已按 chart 核实）=====
\echo -- 链路：chart values log.level → deployment-hub.yaml env LOG_LEVEL → internal/config/config.go:380
\echo --   → internal/db/db.go gorm logger level（info = 记录每条 SQL 与耗时；默认 warn）。
\echo -- Deployment 名 = values.basic.component = hub（namespace sdp-workflow）。
\echo -- LOG_LEVEL 由 chart 渲染，kubectl set env 会在下次 helm upgrade 被覆盖；应走 values：
\echo --   helm upgrade hub <chart> -n sdp-workflow --reuse-values --set log.level=info
\echo --   kubectl logs deployment/hub -n sdp-workflow --since=2m | grep -E 'SELECT|UPDATE|INSERT' | head -50
\echo --   helm upgrade hub <chart> -n sdp-workflow --reuse-values --set log.level=warn
\echo -- PG 侧替代：SET log_min_duration_statement = 0;（会话级，不影响其他连接）

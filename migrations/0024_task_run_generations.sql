-- 0024: 任务重跑代际（rerun generation, hub issue #30）。
-- task_runs.uid 保存当前代 TaskRun CR 的 Kubernetes UID；reflux 用它比对
-- 状态帧、拒绝旧代尾帧。空串 = 老库存量行 / 等待新代首帧（升级兼容：
-- 老 runner 不发 uid，按 CRName 现状路径处理，直到第一次带 uid 的帧到达）。
--
-- task_run_attempts 是每代只读历史快照：新代首帧到达时，先把上一代最后
-- 已知状态归档，再用新代覆盖 task_runs 当前行。当前态仍一任务一行，
-- 六个 GetByRunAndTaskName / StageProgress / 三个外键全部零改动。
--
-- 建表/加列本身由 GORM AutoMigrate（internal/db/db.go）完成；本文件是
-- 老库升级路径的幂等补充，全新库上为空操作。
--
-- 备份（老库执行前）：pg_dump -Fc <db> > task_run_generations.bak

BEGIN;

ALTER TABLE task_runs
    ADD COLUMN IF NOT EXISTS uid varchar(64) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS task_run_attempts (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    task_run_id     uuid NOT NULL REFERENCES task_runs(id) ON DELETE CASCADE,
    uid             varchar(64) NOT NULL,
    phase           varchar(32) NOT NULL,
    exit_code       integer,
    retry_count     integer NOT NULL DEFAULT 0,
    start_time      timestamptz,
    completion_time timestamptz,
    message         text,
    operator        varchar(128),
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- 同一代只归档一次（多次旧代尾帧 / 重复投递幂等）。
CREATE UNIQUE INDEX IF NOT EXISTS idx_task_run_attempts_run_uid
    ON task_run_attempts(task_run_id, uid);
CREATE INDEX IF NOT EXISTS idx_task_run_attempts_uid
    ON task_run_attempts(uid);

COMMIT;

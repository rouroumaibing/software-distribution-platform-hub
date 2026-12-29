-- 0030: 删除 targets 表的 exec 版本观测列（hub issue #102）。
--
-- agent_version / last_heartbeat_at 是 agent 长连接时代的列（身份帧版本 + 心跳）。
-- hub#44（1bcd77d）曾让它们承载 exec 回流语义：容器在 run 级终态帧自报
-- runnerVersion，hub 经 TargetRepository.RecordExecVersion 两列 UPDATE 写入，
-- 读取面只有 GET /ops/runners。2026-12-25 四仓取证：/ops/runners 零消费者
-- （唯一历史消费方 console AdminTargetsView 的「runner 可升级」门控随 agent
-- 退役删除），且 runnerVersion 与 hub 配置的 EXEC_IMAGE tag 按构建约定恒等，
-- hub 无需每目标存一份。整条链路随 #102 删除，两列一并物理删除。
--
-- 当前无 release 版本，不考虑兼容性；直接 DROP，不做数据搬迁。
-- 无升级场景，不设备份步骤；若未来需要兼容存量库，先 pg_dump -t targets <db>。
--
-- 幂等：列不存在时为空操作。
--
-- 2026-12-29 更新（hub#117 PR-2，targets 退役）：targets 表已随 0031 删除，
-- AutoMigrate 不再建它；全新安装上本文件为空操作（表不存在即跳过）。

BEGIN;

DO $$
BEGIN
    IF to_regclass('public.targets') IS NOT NULL THEN
        ALTER TABLE targets
            DROP COLUMN IF EXISTS agent_version,
            DROP COLUMN IF EXISTS last_heartbeat_at;
    END IF;
END $$;

COMMIT;

-- 0025: 删除 targets 表的 agent 时代遗留列（hub issue #54）。
--
-- agent_os / agent_arch / agent_go_version / enroll_token / enroll_token_expire_at
-- 是长连接 agent 模型（issue #38 已退役）的列。exec Job 不上报 OS/Arch 身份帧、
-- 没有注册流程，这五列自退役起零写入、零读取。
--
-- Go 模型已同步移除对应字段（internal/target/models/target.go）；AutoMigrate 只加
-- 不删，删列必须走本文件。幂等：列不存在时为空操作。
--
-- agent_version 列保留：它现在存 exec 镜像的构建戳（issue #44），只是列名沿用历史。
-- （2026-12-22 更新：该列与 last_heartbeat_at 已随 hub#102 整体删除，见 0030。）

BEGIN;

ALTER TABLE targets
    DROP COLUMN IF EXISTS agent_os,
    DROP COLUMN IF EXISTS agent_arch,
    DROP COLUMN IF EXISTS agent_go_version,
    DROP COLUMN IF EXISTS enroll_token,
    DROP COLUMN IF EXISTS enroll_token_expire_at;

COMMIT;

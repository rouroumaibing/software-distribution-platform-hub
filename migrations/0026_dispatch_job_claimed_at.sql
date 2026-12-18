-- 0026: dispatch_jobs 加 claimed_at，记录 executor 领取时刻（hub issue #39 T-1）。
--
-- T-1 的验收口径是「触发 → segment Job 创建」的 P95。created_at 是 enqueue 时刻，
-- 但领取时刻此前没有任何列记录：state 经 pending→dispatching→dispatched→completed
-- 只留最终行的 updated_at，它包含整个 Job 执行时间，量不出领取延迟。用 hub 日志
-- 时间戳与 created_at 配对在多节点部署下又受容器时钟偏差干扰（本地 kind 实测
-- 偏差达数百毫秒，出现负延迟）。
--
-- claimed_at 由 MarkDispatching 用 SQL now() 写入，与 created_at 同属 postgres
-- 时钟，claimed_at - created_at 是纯 DB 内减法，不引入任何外部时钟。AutoMigrate
-- 会加列，本文件保证存量部署也拿到它。幂等：列存在即空操作。

BEGIN;

ALTER TABLE dispatch_jobs
    ADD COLUMN IF NOT EXISTS claimed_at TIMESTAMPTZ;

COMMIT;

#!/usr/bin/env bash
# =====================================================================
# hack/migration-check.sh —— 用一次性 Postgres 验证迁移集合在全新安装路径全绿。
#
# 为什么需要它（2026-09-23 新增）:
#   本仓的 DB-free 门禁（go build / vet / test / GORM DryRun）**看不到**迁移是否
#   真能执行 —— DryRun 只捕获 SQL 文本，不碰 Postgres。实测在真实 PG 16 上一次
#   就跑出多个纸面审查看不出的缺陷，全都不是编译错误、全都在启动时才爆。故把
#   "真库跑一遍"固化成脚本，作为迁移类改动的前置门禁。
#
# 验证的路径:
#   Path A 全新安装（= pytest 部署用例的实际路径）
#     AutoMigrate ──► migrations/0006..0031（范围随 migrations/ 增长同步）
#
#   2026-12-25 更新（hub#102，用户裁定「无 release 版本，不考虑兼容性」）：
#   原 Path B「老库升级」路径及其两路径收敛断言已整体移除——那是兼容性测试，
#   不再需要。针对已删除对象（users / component_configs / agent_ops）的死迁移
#   0003 / 0008 / 0018 已删除；0015 只保留 users 退役 / owner_sub 回填逻辑，
#   在 Path A 上为空操作路径。
#
# 用法: bash hack/migration-check.sh
#   环境变量: PG_IMAGE(默认 postgres:16-alpine) CHECK_PORT(默认 55433)
#   依赖: docker、go。不依赖本机 psql（一律 docker exec 进容器）。
# =====================================================================
set -euo pipefail

APP_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$APP_DIR"

PG_IMAGE="${PG_IMAGE:-postgres:16-alpine}"
CHECK_PORT="${CHECK_PORT:-55433}"
CT="sdp-migration-check"
BIN="$(mktemp -t hub-migcheck.XXXXXX)"
LOGDIR="$(mktemp -d -t hub-migcheck-logs.XXXXXX)"

cleanup() {
    kill "${HUB_PID:-}" 2>/dev/null || true
    docker rm -f "$CT" >/dev/null 2>&1 || true
    rm -f "$BIN"
    echo "[migration-check] 日志留在: $LOGDIR"
}
trap cleanup EXIT

fail() { echo "[migration-check] FAIL: $*" >&2; exit 1; }

# ---------------------------------------------------------------- 准备
command -v docker >/dev/null || fail "需要 docker"
docker info >/dev/null 2>&1 || fail "docker daemon 未运行"

echo "[migration-check] 构建 hub 二进制…"
go build -o "$BIN" ./cmd/hub

# 注意: 变量后紧跟非 ASCII 字符（如 … / 中文）必须写 ${VAR} —— 否则多字节字符会被
#      当作变量名的一部分，在 set -u 下直接 unbound variable 崩掉（本项目踩过）。
echo "[migration-check] 启动一次性 Postgres (${PG_IMAGE}) 于 127.0.0.1:${CHECK_PORT}"
docker rm -f "$CT" >/dev/null 2>&1 || true
docker run -d --name "$CT" \
    -e POSTGRES_USER=postgresql -e POSTGRES_PASSWORD=postgresql@123 -e POSTGRES_DB=CMDB \
    -e POSTGRES_HOST_AUTH_METHOD=trust \
    -p "127.0.0.1:$CHECK_PORT:5432" "$PG_IMAGE" >/dev/null

for _ in $(seq 1 40); do
    docker exec "$CT" pg_isready -U postgresql -d CMDB >/dev/null 2>&1 && break
    sleep 1
done
docker exec "$CT" pg_isready -U postgresql -d CMDB >/dev/null 2>&1 || fail "Postgres 未就绪"

psql_on() { docker exec -i "$CT" psql -v ON_ERROR_STOP=1 -U postgresql -d "$1"; }
dsn()     { echo "postgres://postgresql:postgresql%40123@127.0.0.1:$CHECK_PORT/$1?sslmode=disable"; }
freshdb() { docker exec "$CT" psql -q -U postgresql -d CMDB -c "drop database if exists $1;" -c "create database $1;" >/dev/null; }

# 启动 hub 触发 AutoMigrate，等到「auto-migrate complete」或进程死亡。$1=db $2=port $3=log
# KEYCLOAK_* 占位：hub 启动 fail-closed 校验这两个值非空（internal/config.Validate），
# 但 AutoMigrate 阶段不连 Keycloak——migrate 一完成进程就被 kill。占位值只需让校验
# 通过，不能为空。
run_automigrate() {
    local db="$1" port="$2" log="$3"
    DB_DSN="$(dsn "$db")" HUB_ADDR="127.0.0.1:$port" LOG_LEVEL=error \
    KEYCLOAK_ISSUER="http://127.0.0.1:1/realms/migcheck" \
    KEYCLOAK_ADMIN_CLIENT_SECRET="migcheck-placeholder" \
    "$BIN" >"$log" 2>&1 &
    HUB_PID=$!
    # 成功信号是「auto-migrate complete」而非「listening on」：hub 启动路径在
    # migrate 之后、listen 之前还有 fail-closed 的 RBAC 种子（要连 Keycloak 解
    # /admin 组），本脚本只验证 schema 收敛，不验证身份提供方——migrate 一完成
    # 立刻 kill，既不碰 Keycloak，也不让种子失败误报成 migrate 失败。
    local ok=1
    for _ in $(seq 1 30); do
        if grep -q 'auto-migrate complete' "$log" 2>/dev/null; then ok=0; break; fi
        kill -0 "$HUB_PID" 2>/dev/null || break   # 进程已退出 = 启动失败
        sleep 1
    done
    kill "$HUB_PID" 2>/dev/null || true
    wait "$HUB_PID" 2>/dev/null || true
    if [ "$ok" -ne 0 ]; then
        echo "----- $log -----" >&2; tail -n 20 "$log" >&2
        fail "AutoMigrate 在库 $db 上失败（hub 未能完成 migrate）"
    fi
}

apply_ops_set() {   # 运维集合 0006..0031（范围随 migrations/ 增长同步）
    local db="$1" f b
    # 显式 glob + case 过滤而不用 brace 展开：bash 的 {06..29} 不做零填充（得 6..29 →
    # 006*.sql），与 zsh 行为不同，会在 set -u 下直接报 No such file。引导集合 0001..0005
    # 不能在 AutoMigrate 之后重放（README §2），这里按前缀跳过；0031+ 自动纳入。
    for f in migrations/0[0-9][0-9][0-9]*.sql; do
        case "$(basename "$f")" in 000[0-5]*) continue ;; esac
        b="$(basename "$f")"
        if psql_on "$db" <"$f" >/dev/null 2>"$LOGDIR/$db-$b.err"; then
            printf '    OK   %s\n' "$b"
        else
            printf '    FAIL %s\n' "$b"
            sed 's/^/         /' "$LOGDIR/$db-$b.err" | head -4
            fail "$db: $b 执行失败"
        fi
    done
}

# ---------------------------------------------------------------- Path A
echo
echo "[migration-check] ===== Path A: 全新安装（AutoMigrate → 0006..0031）====="
freshdb sdp_patha
run_automigrate sdp_patha 18071 "$LOGDIR/patha-hub.log"
T_A="$(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c \
    "select count(*) from information_schema.tables where table_schema='public' and table_type='BASE TABLE';")"
echo "    AutoMigrate 建出 $T_A 张表；users 表存在? $(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c "select coalesce(to_regclass('public.users')::text,'no');")"
apply_ops_set sdp_patha

# ---------------------------------------------------------------- 结果断言
# 迁移集合跑完后，hub#102 要求被删除的列必须不存在。
echo
echo "[migration-check] ===== 结果断言 ====="
assert_eq() { # $1=期望 $2=实际 $3=说明
    [ "$1" = "$2" ] || fail "$3: 期望 [$1] 实际 [$2]"
    echo "    OK   $3 = $1"
}
C_AGENT="$(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c \
    "select count(*) from information_schema.columns where table_schema='public' and table_name='targets' and column_name in ('agent_version','last_heartbeat_at');")"
assert_eq '0' "$C_AGENT" 'targets 表已无 agent_version / last_heartbeat_at 两列（hub#102）'
# hub#117 PR-2：targets 领域整体退役——表不存在、三表无 target_id 列、
# pipeline_runs.environment_id 已收紧为 NOT NULL。
T_TARGETS="$(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c \
    "select coalesce(to_regclass('public.targets')::text,'absent');")"
assert_eq 'absent' "$T_TARGETS" 'targets 表已删除（hub#117 PR-2）'
C_TID="$(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c \
    "select count(*) from information_schema.columns where table_schema='public' and column_name='target_id';")"
assert_eq '0' "$C_TID" '全库已无 target_id 列（hub#117 PR-2）'
C_ENVNN="$(docker exec "$CT" psql -t -A -U postgresql -d sdp_patha -c \
    "select is_nullable from information_schema.columns where table_schema='public' and table_name='pipeline_runs' and column_name='environment_id';")"
assert_eq 'NO' "$C_ENVNN" 'pipeline_runs.environment_id 为 NOT NULL（hub#117 PR-2）'
echo "    Path A 全绿"

echo
echo "[migration-check] PASS：全新安装路径全绿。"

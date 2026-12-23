#!/usr/bin/env bash
# sdp-testenv-clean.sh — 清理 sdp 测试环境中的平台部署、持久数据与旧镜像。
#
# 三个清理面，可单独或组合执行；harbor 本身（helm release / ns / PVC）一律不碰：
#   releases  卸载 sdp 平台 helm release（console / runner / hub，顺序同 pytest 清理）
#   pvc       删除 ns 下固定名单的 TLS/CA secret，以及除 PG 数据卷保护名单外的全部 PVC
#             （与 pytest clean_sdp 同一模型；数据不可逆，默认只列不删）
#   images    清理 harbor 项目内的旧镜像：每个 repository 保留最新 KEEP 个 tag，
#             其余删除（含其 artifact；harbor 垃圾回收由 harbor 自身的 GC 任务负责）
#
# 默认 dry-run：只打印将执行的动作清单，不删任何东西。确认无误后加 --apply。
# 破坏性动作执行前先把将删资源的 manifest / 镜像清单写入 BACKUP_DIR。
#
# 用法:
#   ./sdp-testenv-clean.sh [--scope releases,pvc,images] [--keep N] [--apply]
#                          [--namespace NS] [--harbor-addr HOST] [--harbor-project PROJECT]
#                          [--kubeconfig PATH] [--backup-dir DIR]
#
# 环境变量覆盖（与 flag 同名，flag 优先）:
#   KUBECONFIG                kubectl 入口（默认 ~/.kube/config；当前须为云上集群）
#   SDP_NAMESPACE             sdp 平台命名空间（默认 sdp-workflow）
#   HARBOR_ADDR               harbor 域名（默认 harbor.sdpworkflow.com）
#   HARBOR_PROJECT            harbor 项目名（默认 sdp）
#   HARBOR_SCHEME             http | https（默认 https；本机 port-forward 演练用 http）
#   HARBOR_PASSWORD           harbor admin 口令；缺省从集群 secret harbor-core-envvars
#                             的 key HARBOR_ADMIN_PASSWORD 读取（与 pytest deploy_harbor 同源）
#   KEEP_TAGS                 每 repository 保留的 tag 数（默认 5）
#   BACKUP_DIR                清单备份目录（默认 <脚本目录>/../.cleanup-backup/testenv-<时间戳>）

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT_NAME="$(basename "${BASH_SOURCE[0]}")"

# ===== 可变输入（默认值）=====
SCOPE="releases,pvc,images"
APPLY=0
KEEP_TAGS="${KEEP_TAGS:-5}"
NAMESPACE="${SDP_NAMESPACE:-sdp-workflow}"
HARBOR_ADDR="${HARBOR_ADDR:-harbor.sdpworkflow.com}"
HARBOR_SCHEME="${HARBOR_SCHEME:-https}"
HARBOR_PROJECT="${HARBOR_PROJECT:-sdp}"
HARBOR_PASSWORD="${HARBOR_PASSWORD:-}"
HARBOR_USER="admin"
HARBOR_SECRET_NAME="harbor-core-envvars"
HARBOR_SECRET_NS="harbor"
KUBECONFIG_PATH="${KUBECONFIG:-${HOME}/.kube/config}"
BACKUP_DIR="${BACKUP_DIR:-}"

# sdp 平台的 helm release 名与卸载顺序，与 pytest 部署用例的 CLEANUP_RELEASES 一致：
# 先应用后数据，hub 最后（连带 keycloak 子 chart）。
SDP_RELEASES=("console" "runner" "hub")

# 清理范围与 pytest clean_sdp（TestCase/ssh/test_ssh_deploy_sdp.py）同一模型：
#   secrets = 固定名单；pvc = ns 下全部，减去 PG 数据卷保护名单（黑名单，不用 label 白名单：
#   hub chart 的 artifacts PVC 带 helm.sh/resource-policy=keep，卸载后必然遗留，且无统一 label）。
SDP_CLEANUP_SECRETS=("console-ingress-tls" "console-tls" "hub-tls" "hub-keycloak-tls" "sdp-ca")
PROTECTED_PVC_NAMES=("postgres-data")
PROTECTED_PVC_PREFIXES=("data-postgres")

# pvc 面是黑名单模型（ns 下全部 PVC 减去 PG 保护名单），对非平台 ns 会清空周边服务的数据卷。
# 因此 --namespace 指向以下 ns 时直接拒绝执行（fail-closed），不依赖操作者小心。
DENY_NAMESPACES=("harbor" "kube-system" "default" "envoy-gateway-system" "istio-system" "monitoring")

# ===== 日志 =====
log()  { echo "[${SCRIPT_NAME}] $*"; }
warn() { echo "[${SCRIPT_NAME}][WARN] $*" >&2; }
die()  { echo "[${SCRIPT_NAME}][ERROR] $*" >&2; exit 1; }

usage() {
    # 只打印文件头部连续的注释行，直到第一条非注释行为止
    awk 'NR==1 {next} /^#/ {sub(/^# ?/, ""); print; next} {exit}' "${BASH_SOURCE[0]}"
    exit 0
}

# ===== 参数解析 =====
while [[ $# -gt 0 ]]; do
    case "$1" in
        --scope)          SCOPE="$2"; shift 2 ;;
        --keep)           KEEP_TAGS="$2"; shift 2 ;;
        --apply)          APPLY=1; shift ;;
        --namespace)      NAMESPACE="$2"; shift 2 ;;
        --harbor-addr)    HARBOR_ADDR="$2"; shift 2 ;;
        --harbor-project) HARBOR_PROJECT="$2"; shift 2 ;;
        --kubeconfig)     KUBECONFIG_PATH="$2"; shift 2 ;;
        --backup-dir)     BACKUP_DIR="$2"; shift 2 ;;
        -h|--help)        usage ;;
        *)                die "未知参数: $1（--help 查看用法）" ;;
    esac
done

has_scope() { [[ ",${SCOPE}," == *",${1},"* ]]; }

for dn in "${DENY_NAMESPACES[@]}"; do
    if [[ "${NAMESPACE}" == "${dn}" ]] && has_scope pvc; then
        die "拒绝：--namespace ${NAMESPACE} 在保护名单内（周边服务 ns），pvc 面会清空其数据卷。平台清理只应指向 sdp 平台 ns（默认 sdp-workflow）。"
    fi
done

# ===== 前置检查 =====
command -v kubectl >/dev/null 2>&1 || die "缺少 kubectl"
command -v helm    >/dev/null 2>&1 || die "缺少 helm"
command -v curl    >/dev/null 2>&1 || die "缺少 curl"
command -v jq      >/dev/null 2>&1 || die "缺少 jq"
command -v python3 >/dev/null 2>&1 || die "缺少 python3"

[[ -f "${KUBECONFIG_PATH}" ]] || die "kubeconfig 不存在: ${KUBECONFIG_PATH}"
export KUBECONFIG="${KUBECONFIG_PATH}"
KUBE_CONTEXT="$(kubectl config current-context 2>/dev/null || true)"
[[ -n "${KUBE_CONTEXT}" ]] || die "kubeconfig 无 current-context"
if [[ "${KUBE_CONTEXT}" == "docker-desktop" ]]; then
    warn "当前 context 为 docker-desktop（本机集群），不是云上测试环境；仅适合演练 dry-run"
fi

if [[ -z "${BACKUP_DIR}" ]]; then
    BACKUP_DIR="${SCRIPT_DIR}/../.cleanup-backup/testenv-$(date +%Y%m%d-%H%M%S)"
fi
mkdir -p "${BACKUP_DIR}"

log "context=${KUBE_CONTEXT} namespace=${NAMESPACE} scope=${SCOPE} keep=${KEEP_TAGS} apply=${APPLY}"
log "backup_dir=${BACKUP_DIR}"

# 动作执行器：dry-run 只打印，--apply 真执行
run() {
    if [[ "${APPLY}" -eq 1 ]]; then
        "$@"
    else
        log "[dry-run] $*"
    fi
}

# ===== 清理面 1：helm releases =====
clean_releases() {
    log "===== releases: 卸载 ${NAMESPACE} 下的 sdp 平台 release ====="
    local found=0
    for rel in "${SDP_RELEASES[@]}"; do
        if helm status "${rel}" -n "${NAMESPACE}" >/dev/null 2>&1; then
            found=1
            helm get manifest "${rel}" -n "${NAMESPACE}" > "${BACKUP_DIR}/${rel}-manifest.yaml" \
                || warn "备份 ${rel} manifest 失败，继续"
            run helm uninstall "${rel}" -n "${NAMESPACE}" --wait --timeout 120s
        else
            log "release ${rel} 不存在，跳过"
        fi
    done
    if [[ "${found}" -eq 0 ]]; then
        log "releases: 无 sdp 平台 release，无需卸载"
    fi
    log "提示：harbor 不在清理范围（release=harbor, ns=${HARBOR_SECRET_NS}），保持不动"
}

# ===== 清理面 2：secrets + PVC =====
pvc_is_protected() {
    local name="$1"
    for p in "${PROTECTED_PVC_NAMES[@]}"; do [[ "${name}" == "${p}" ]] && return 0; done
    for p in "${PROTECTED_PVC_PREFIXES[@]}"; do [[ "${name}" == "${p}"* ]] && return 0; done
    return 1
}

clean_secrets() {
    log "===== secrets: 删除 ${NAMESPACE} 下的 TLS/CA secret（固定名单）====="
    local existing doomed=()
    existing="$(kubectl get secrets -n "${NAMESPACE}" -o jsonpath='{.items[*].metadata.name}' 2>/dev/null || true)"
    for sec in "${SDP_CLEANUP_SECRETS[@]}"; do
        [[ " ${existing} " == *" ${sec} "* ]] && doomed+=("${sec}")
    done
    if [[ ${#doomed[@]} -eq 0 ]]; then
        log "secrets: 名单内无存在项，无需删除"
        return
    fi
    printf '%s\n' "${doomed[@]}" > "${BACKUP_DIR}/secrets-deleted.txt"
    log "将删除 ${#doomed[@]} 个 secret: ${doomed[*]}"
    if [[ "${APPLY}" -eq 1 ]]; then
        kubectl delete secret "${doomed[@]}" -n "${NAMESPACE}" --ignore-not-found --wait=false
    else
        log "[dry-run] 将删除上述 secret"
    fi
}

clean_pvc() {
    log "===== pvc: 删除 ${NAMESPACE} 下除 PG 保护名单外的全部 PVC ====="
    local names protected=() doomed=()
    names="$(kubectl get pvc -n "${NAMESPACE}" -o jsonpath='{.items[*].metadata.name}' 2>/dev/null || true)"
    if [[ -z "${names}" ]]; then
        log "pvc: ns 下无 PVC，无需删除"
        return
    fi
    for pvc in ${names}; do
        if pvc_is_protected "${pvc}"; then protected+=("${pvc}"); else doomed+=("${pvc}"); fi
    done
    kubectl get pvc -n "${NAMESPACE}" -o yaml > "${BACKUP_DIR}/pvc-all.yaml" || warn "备份 PVC 清单失败，继续"
    log "保护（不删）: ${protected[*]:-无}"
    if [[ ${#doomed[@]} -eq 0 ]]; then
        log "pvc: 无可删 PVC，无需删除"
        return
    fi
    printf '%s\n' "${doomed[@]}" > "${BACKUP_DIR}/pvc-deleted.txt"
    log "将删除以下 PVC（数据不可逆）："
    printf '    %s\n' "${doomed[@]}"
    if [[ "${APPLY}" -eq 1 ]]; then
        kubectl delete pvc "${doomed[@]}" -n "${NAMESPACE}" --ignore-not-found --wait=false
    else
        log "[dry-run] 将删除上述 ${#doomed[@]} 个 PVC"
    fi
}

# ===== 清理面 3：harbor 旧镜像 =====
harbor_curl() {
    # $1=method $2=path ；返回 0 表示 2xx
    local method="$1" path="$2"
    local code
    code="$(curl -sS -k -o "${BACKUP_DIR}/harbor-resp.json" -w '%{http_code}' \
        -u "${HARBOR_USER}:${HARBOR_PASSWORD}" -X "${method}" \
        "${HARBOR_SCHEME}://${HARBOR_ADDR}/api/v2.0${path}")" || return 1
    [[ "${code}" =~ ^2 ]]
}

# harbor_get_all <path-without-page> <out-file>
# 按 page_size=100 逐页拉取直到返回空数组，合并为一个 JSON 数组写入 out-file。
# 不依赖 X-Total-Count 响应头（代理可能剥掉）；空数组是 harbor 的「已到末页」信号。
# 没有它时只拿第一页 100 条，备份不完整、删除决策也基于残缺清单（#90）。
harbor_get_all() {
    local base_path="$1" out="$2" page=1 page_file="${BACKUP_DIR}/harbor-page.json"
    : > "${out}.pages"
    while :; do
        local sep='?'
        [[ "${base_path}" == *'?'* ]] && sep='&'
        harbor_curl GET "${base_path}${sep}page=${page}&page_size=100" || return 1
        # 空数组 = 末页；非数组（错误信封）直接失败而不是静默截断。
        # harbor 对未授权请求的某些列表端点返回 200 + []，所以第一页就必须
        # 能区分「真的为空」与「没权限」：由调用方前置的 harbor_curl 探活兜底。
        if ! python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); sys.exit(0 if isinstance(d,list) and len(d)>0 else 1)' "${BACKUP_DIR}/harbor-resp.json"; then
            python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); sys.exit(0 if d==[] else 2)' "${BACKUP_DIR}/harbor-resp.json" \
                || die "harbor 分页响应不是数组（第 ${page} 页），检查 ${BACKUP_DIR}/harbor-resp.json"
            break
        fi
        mv "${BACKUP_DIR}/harbor-resp.json" "${page_file}.${page}"
        echo "${page_file}.${page}" >> "${out}.pages"
        page=$((page + 1))
    done
    if [[ ! -s "${out}.pages" ]]; then
        echo "[]" > "${out}"
        return 0
    fi
    python3 - "${out}" "$(wc -l < "${out}.pages" | tr -d ' ')" "${out}.pages" <<'PYEOF'
import json, sys
out, n, lst = sys.argv[1], int(sys.argv[2]), sys.argv[3]
merged = []
for line in open(lst):
    merged.extend(json.load(open(line.strip())))
json.dump(merged, open(out, "w"))
print(f"harbor: fetched {len(merged)} items across {n} page(s)", file=sys.stderr)
PYEOF
    local f
    while read -r f; do rm -f "${f}"; done < "${out}.pages"
    rm -f "${out}.pages"
}

harbor_password_from_cluster() {
    if [[ -n "${HARBOR_PASSWORD}" ]]; then
        return 0
    fi
    log "从 secret ${HARBOR_SECRET_NS}/${HARBOR_SECRET_NAME} 读取 harbor admin 口令"
    HARBOR_PASSWORD="$(kubectl get secret "${HARBOR_SECRET_NAME}" -n "${HARBOR_SECRET_NS}" \
        -o jsonpath='{.data.HARBOR_ADMIN_PASSWORD}' 2>/dev/null | base64 -d || true)"
    [[ -n "${HARBOR_PASSWORD}" ]] || die "未能取得 harbor 口令：请设置 HARBOR_PASSWORD 或确认 secret 存在"
}

clean_images() {
    log "===== images: 清理 harbor ${HARBOR_ADDR} 项目 ${HARBOR_PROJECT} 的旧镜像（每 repo 保留 ${KEEP_TAGS}）====="
    harbor_password_from_cluster
    if ! harbor_curl GET "/projects/${HARBOR_PROJECT}"; then
        die "无法访问 harbor 项目 ${HARBOR_PROJECT}（地址 ${HARBOR_ADDR}，用户 ${HARBOR_USER}），检查地址/口令/网络"
    fi

    # 拉全量 repository 与 artifact 列表落盘，作为备份与决策输入（逐页直到空页）
    local repos_file="${BACKUP_DIR}/harbor-repositories.json"
    local arts_file="${BACKUP_DIR}/harbor-artifacts.json"
    harbor_get_all "/projects/${HARBOR_PROJECT}/repositories" "${repos_file}" \
        || die "拉取 repository 列表失败"
    harbor_get_all "/projects/${HARBOR_PROJECT}/artifacts?with_tag=true&sort=-push_time" "${arts_file}" \
        || die "拉取 artifact 列表失败"

    # 产出待删清单：按 repository 分组，push_time 最新的 KEEP_TAGS 个保留，其余删除。
    # 不删 latest 与带 sticky 约束的 artifact（immutable 规则命中的由 harbor 拒绝，记录即可）。
    local plan="${BACKUP_DIR}/harbor-delete-plan.tsv"
    python3 - "${arts_file}" "${KEEP_TAGS}" > "${plan}" <<'PYEOF'
import json, sys
from collections import defaultdict

arts_path, keep = sys.argv[1], int(sys.argv[2])
data = json.load(open(arts_path))
by_repo = defaultdict(list)
for a in data:
    repo = a.get("repository_name", "")
    if not repo:
        continue
    tags = [t.get("name") for t in (a.get("tags") or []) if t.get("name")]
    by_repo[repo].append({
        "digest": a.get("digest"),
        "push_time": a.get("push_time") or "",
        "tags": tags,
        "immutable": bool(a.get("immutable") or any(t.get("immutable") for t in (a.get("tags") or []))),
    })

for repo, items in sorted(by_repo.items()):
    items.sort(key=lambda x: x["push_time"], reverse=True)
    for idx, it in enumerate(items):
        if idx < keep or it["immutable"] or "latest" in it["tags"]:
            continue
        print(f"{repo}\t{it['digest']}\t{','.join(it['tags']) or '-'}\t{it['push_time']}")
PYEOF
    local total
    total="$(awk 'END{print NR}' "${plan}")"
    if [[ "${total}" -eq 0 ]]; then
        log "images: 没有超过保留数的旧镜像，无需删除"
        return
    fi
    log "将删除 ${total} 个 artifact（清单见 ${plan}）："
    awk -F'\t' '{printf "    %s  tags=%s  pushed=%s\n", $1, $3, $4}' "${plan}" | head -30
    [[ "${total}" -gt 30 ]] && log "    ...（其余见清单）"

    if [[ "${APPLY}" -eq 1 ]]; then
        local ok=0 fail=0
        while IFS=$'\t' read -r repo digest tags _; do
            if harbor_curl DELETE "/projects/${HARBOR_PROJECT}/repositories/$(python3 -c 'import sys,urllib.parse;print(urllib.parse.quote(sys.argv[1],safe=""))' "${repo#*/}")/artifacts/${digest}"; then
                ok=$((ok+1))
            else
                fail=$((fail+1))
                warn "删除失败 repo=${repo} digest=${digest}（可能命中 immutable 规则，见 harbor-resp.json）"
                cp "${BACKUP_DIR}/harbor-resp.json" "${BACKUP_DIR}/harbor-fail-$(date +%s%N).json" 2>/dev/null || true
            fi
        done < "${plan}"
        log "images: 删除完成 ok=${ok} fail=${fail}（释放磁盘还需在 harbor 上运行 GC：Registry → Garbage Cleanup）"
    fi
}

# ===== 主流程 =====
has_scope releases && clean_releases
has_scope pvc      && clean_secrets
has_scope pvc      && clean_pvc
has_scope images   && clean_images

if [[ "${APPLY}" -eq 0 ]]; then
    log "dry-run 结束。确认清单无误后加 --apply 执行；清单与备份在 ${BACKUP_DIR}"
else
    log "清理完成。备份清单在 ${BACKUP_DIR}"
fi

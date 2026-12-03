#!/bin/bash
# SDP 节点运维脚本（子命令式单文件，hub 仓 scripts/ 交付）。
# 仓库内其它运维脚本先例：e2e-verify.sh / verify-gate.sh / verify-stamp.sh。
#
# 用法: sdp-node-ops.sh <subcommand> [子命令自己的参数]
#   init-hce         HCE 2.0 部署节点初始化：基础依赖 + containerd 只验证 + nerdctl/buildkitd(镜像源配置内嵌生成)/go/node/pnpm/helm
#   init-centos      CentOS Stream 9 构建节点初始化：基础依赖 + docker 安装 + go/node/pnpm
#   stock            镜像备货：--only tars|job-images|keycloak|postgres；离线 tar 优先（IMAGES_DIR，缺省 ../public-images）缺失才回退 pull 上游
#   cleanup-harbor   卸载自建 harbor（默认保留 ns+PVC；--delete-namespace 连 PVC 一并删除，不可逆）
#   cleanup-canary   清理 nginx canary 部署面
#   cleanup-platform 卸载 sdp-workflow 平台部署面
#
# 结构：每个子命令的执行体包装在独立函数里，单次进程只进入一个 case 分支，
# 故各执行体内部的同名函数（usage/main 等）互不冲突。执行体保留各自原有的
# set 系列与参数解析（作用于包装函数入参）。SCRIPT_DIR 指向本文件所在目录，
# IMAGES_DIR 等相对默认值随之解析到 hub/scripts 邻域，可用环境变量覆盖。
set -euo pipefail

OPS_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

ops_usage() {
    cat <<'USAGE'
用法: sdp-node-ops.sh <subcommand> [args]
  init-hce         HCE 2.0 部署节点初始化
  init-centos      CentOS Stream 9 构建节点初始化
  stock            镜像备货
  cleanup-harbor   卸载自建 harbor（默认保留 ns+PVC；--delete-namespace 连 PVC 一并删除，不可逆）
  cleanup-canary   清理 nginx canary 部署面
  cleanup-platform 卸载 sdp-workflow 平台部署面
子命令详细选项：<subcommand> --help 或查看对应执行体头部注释。
USAGE
}

ops_main() {
    if [[ $# -lt 1 ]]; then
        ops_usage >&2
        exit 1
    fi
    local cmd="$1"
    shift
    case "$cmd" in
        init-hce) run_init_hce "$@" ;;
        init-centos) run_init_centos "$@" ;;
        stock) run_stock "$@" ;;
        cleanup-harbor) run_cleanup_harbor "$@" ;;
        cleanup-canary) run_cleanup_canary "$@" ;;
        cleanup-platform) run_cleanup_platform "$@" ;;
        -h|--help) ops_usage ;;
        *) echo "ERROR: 未知子命令 '$cmd'" >&2; ops_usage >&2; exit 1 ;;
    esac
}

# ===== 子命令 init-hce（执行体：hce-2.0-64bit-env.sh 逐字迁移）=====
run_init_hce() {
# =============================================================================
# init-hce —— Huawei Cloud EulerOS 2.0 (x86_64) SDP 构建环境就绪
#
# 背景（2026-10-19 依据 CCE 节点实测装机过程固化）：
#   三仓 build/<组件>/build.sh 依赖 make/git/go/node+pnpm，以及镜像构建能力。
#   本脚本逐项判断，缺失才安装；全部步骤幂等，可重复执行。
#
# 与 centos-stream-9-64bit-env.sh 的关键差异（CCE 节点特有）：
#   * 节点是华为云 CCE 托管 K8s 节点：kubelet + CCE 托管 containerd
#     (/usr/local/bin/containerd，socket /run/containerd/containerd.sock) 在跑。
#     **绝不在本节点安装 docker / docker-engine / containerd.io RPM**——
#     containerd.service 会与 CCE 托管单元冲突，可能弄坏 kubelet。
#   * 镜像构建走 build.sh 已内置的 nerdctl + buildkitd(containerd worker) 路线，
#     本脚本只补 nerdctl / buildkitd 两个用户态二进制（GitHub release）。
#   * 副作用红利：nerdctl 构建的镜像直接落在 CCE containerd 的 default namespace，
#     kubelet 使用需在 k8s.io namespace 或推到仓库（交付以 sdp_save 的 .tar 为准，不受影响）。
#
# 网络现实（HCE 2.0 CCE 节点实测，2026-10-19）：
#   可用：HCE base/updates dnf 源（git/make）、GitHub release（nerdctl/buildkit）、
#         mirrors.aliyun.com（golang）、registry.npmmirror.com（node 二进制 / npm 包）
#   docker-engine 在 HCE 源里有（18.09）但禁用：原因见上。
#
# 用法:
#   ./sdp-node-ops.sh init-hce                 # 检查 + 安装缺失项（需 root）
#   ./sdp-node-ops.sh init-hce --check-only    # 只检查不安装（有缺失则 exit 1）
#   ./sdp-node-ops.sh init-hce --pull-test     # 装完后附加 nerdctl pull 基础镜像验证
#   ./sdp-node-ops.sh init-hce -h | --help
#
# 版本/镜像源覆盖示例:
#   GO_VERSION=1.27.2 NODE_VERSION=v22.23.3 ./sdp-node-ops.sh init-hce
#   NERDCTL_VERSION=v2.4.1 BUILDKIT_VERSION=v0.34.0 ./sdp-node-ops.sh init-hce
#
# 范围说明：平台部署链（pytest 部署用例 / helm 安装）运行需要 helm3 + kubeconfig；
#           helm3 由本脚本安装（HELM_VERSION 可覆盖），kubeconfig 属集群接入凭据不在安装范围。
# =============================================================================

set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# go：go.mod 要求 >= 1.27.0（MIN），默认安装 2026-10 时点最新 1.27.2
MIN_GO_VERSION="1.27.0"
GO_VERSION="${GO_VERSION:-1.27.2}"
GO_MIRROR="${GO_MIRROR:-https://mirrors.aliyun.com/golang}"

# node：Vite 7 的 Node 22 线基线 22.12（MIN），默认安装 22.23.3
MIN_NODE_VERSION="22.12.0"
NODE_VERSION="${NODE_VERSION:-v22.23.3}"
NODE_DIST_MIRROR="${NODE_DIST_MIRROR:-https://registry.npmmirror.com/-/binary/node}"
NODEJS_INSTALL_DIR="/usr/local/lib/nodejs"

# pnpm：package.json packageManager 钉 pnpm@11.10.0，大版本须为 11
PNPM_MAJOR="11"
PNPM_VERSION="${PNPM_VERSION:-11.10.0}"
NPM_REGISTRY="${NPM_REGISTRY:-https://registry.npmmirror.com}"

# nerdctl / buildkitd：GitHub release，仅二进制（不动 CCE 的 containerd）
NERDCTL_VERSION="${NERDCTL_VERSION:-v2.4.1}"
BUILDKIT_VERSION="${BUILDKIT_VERSION:-v0.34.0}"
CONTAINERD_SOCK="${CONTAINERD_SOCK:-/run/containerd/containerd.sock}"

# helm：部署机依赖（部署用例 helm 入口需要），get.helm.sh 官方二进制
HELM_VERSION="${HELM_VERSION:-v3.19.0}"

PULL_TEST_IMAGES=( ubuntu:22.04 nginx:1.27-alpine )   # 三仓 Dockerfile 的全部基础镜像

# 代码目录治理（macOS tar 传输遗留），目录不存在则跳过
SDP_CODE_DIR="${SDP_CODE_DIR:-/var/sdp}"

CHECK_ONLY=0
PULL_TEST=0
MISSING=0

usage() {
    cat <<'USAGE'
用法: ./sdp-node-ops.sh init-hce [选项]

选项:
  --check-only            只检查不安装（有缺失 exit 1，可用于流水线 gate）
  --pull-test             装完后附加 nerdctl pull 基础镜像验证（ubuntu:22.04 / nginx:1.27-alpine）
  -h, --help              显示本帮助

环境变量覆盖（示例）:
  GO_VERSION=1.27.2            go 安装版本（最低要求 1.27.0）
  NODE_VERSION=v22.23.3        node 安装版本（最低要求 22.12.0）
  PNPM_VERSION=11.10.0         pnpm 安装版本
  NPM_REGISTRY=<url>           npm/pnpm registry
  GO_MIRROR=<url>              go 安装包镜像
  NODE_DIST_MIRROR=<url>       node 二进制镜像
  NERDCTL_VERSION=v2.4.1       nerdctl GitHub release tag
  BUILDKIT_VERSION=v0.34.0     buildkit GitHub release tag
  CONTAINERD_SOCK=<path>       containerd socket（缺省 CCE 标准路径）
  HELM_VERSION=v3.19.0         helm 安装版本（get.helm.sh 官方二进制）
  SDP_CODE_DIR=/var/sdp        代码目录（存在则清理 macOS tar 遗留并归一属主）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --check-only)  CHECK_ONLY=1; shift ;;
        --pull-test)   PULL_TEST=1; shift ;;
        -h|--help)     usage; exit 0 ;;
        *)             echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[env] $*"; }
warn() { echo "[env][WARN] $*" >&2; }
die()  { echo "[env][ERROR] $*" >&2; exit 1; }
mark_missing() { MISSING=$((MISSING + 1)); warn "缺失: $*"; }

# 语义化版本比较：ver_ge <have> <want>，have >= want 时返回 0
ver_ge() {
    local have="${1}" want="${2}"
    [[ -n "${have}" && -n "${want}" ]] || return 1
    [[ "$(printf '%s\n%s\n' "${have}" "${want}" | sort -V | head -1)" == "${want}" ]]
}

# ---------- 基础依赖（dnf） ----------
PKG_MGR="$(command -v dnf || command -v yum || true)"
[[ -n "${PKG_MGR}" ]] || die "未找到 dnf/yum 包管理器"

ensure_base_pkgs() {
    local pkg
    for pkg in git make curl tar; do
        if command -v "${pkg}" >/dev/null 2>&1; then
            log "基础依赖已装: ${pkg}"
        elif [[ "${CHECK_ONLY}" -eq 1 ]]; then
            mark_missing "${pkg}（dnf 安装）"
        else
            log "安装 ${pkg}..."
            "${PKG_MGR}" -y install "${pkg}"
        fi
    done
}

# ---------- containerd（CCE 托管，只验证、绝不安装/改动） ----------
containerd_ok() {
    [[ -S "${CONTAINERD_SOCK}" ]] || return 1
    command -v nerdctl >/dev/null 2>&1 && nerdctl info >/dev/null 2>&1
}

ensure_containerd() {
    # CCE 节点铁律：containerd 由 CCE 托管（containerd-monit 看护），
    # 装 docker/docker-engine/containerd.io 会与其 systemd 单元冲突。
    # 本脚本只验证 socket 可达；缺失时给出处置建议并计缺失，不做任何安装。
    if [[ -S "${CONTAINERD_SOCK}" ]]; then
        log "containerd socket 存在: ${CONTAINERD_SOCK}（CCE 托管，保持不动）"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "containerd socket ${CONTAINERD_SOCK}（CCE 托管组件；缺失请走 CCE 侧排查，勿手工安装 docker）"
        return 0
    fi
    mark_missing "containerd socket ${CONTAINERD_SOCK} 不存在；CCE 托管组件缺失请走 CCE 侧排查（本脚本绝不代装 docker/containerd 以免冲突）"
    return 0
}

# ---------- nerdctl ----------
nerdctl_ok() {
    command -v nerdctl >/dev/null 2>&1
}

ensure_nerdctl() {
    if nerdctl_ok; then
        log "nerdctl 已就绪: $(nerdctl --version 2>/dev/null | sed -n '1p')"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "nerdctl（GitHub release 二进制）"
        return 0
    fi
    local ver="${NERDCTL_VERSION#v}"
    local url="https://github.com/containerd/nerdctl/releases/download/${NERDCTL_VERSION}/nerdctl-${ver}-linux-amd64.tar.gz"
    log "安装 nerdctl ${NERDCTL_VERSION}（GitHub release）..."
    curl -fSL --retry 3 -o /tmp/nerdctl.tar.gz "${url}"
    tar -C /usr/local/bin -xzf /tmp/nerdctl.tar.gz nerdctl
    rm -f /tmp/nerdctl.tar.gz
    nerdctl_ok || die "nerdctl 安装后仍不可用"
    log "nerdctl 就绪: $(nerdctl --version 2>/dev/null | sed -n '1p')"
}

# ---------- buildkitd（nerdctl build 的后端，就地拉起） ----------
# 2026-10-19 HCE 节点实测两个坑：
#   1. buildkit v0.34 的 --containerd-worker 已从 bool 变为 string(true/false/auto)，
#      build.sh ensure_nerdctl 里的旧写法 "--containerd-worker --addr ..." 会把 --addr
#      吃进值里导致 strconv.ParseBool 崩溃。本脚本用 "--containerd-worker=true" 显式赋值，
#      新旧 buildkit 通吃；build.sh 检测到 buildkitd 已在运行即跳过启动，无需改动它。
#   2. CCE 节点直连 registry-1.docker.io 不通，镜像源可达。mirror 写进 buildkit 默认
#      配置路径 /etc/buildkit/buildkitd.toml（省 --config 旗标），幂等：已有 registry
#      段则不动。
BUILDKIT_MIRRORS="${BUILDKIT_MIRRORS:-docker.1panel.live dockerproxy.net docker.m.daocloud.io docker.1ms.run}"
BUILDKIT_ADDR="${BUILDKIT_ADDR:-tcp://127.0.0.1:1234}"

buildkitd_ok() {
    command -v buildkitd >/dev/null 2>&1
}

ensure_buildkit_mirror_conf() {
    local conf="/etc/buildkit/buildkitd.toml"
    if [[ -f "${conf}" ]] && grep -q 'registry."docker.io"' "${conf}"; then
        log "buildkit mirror 配置已存在，跳过: ${conf}"
        return 0
    fi
    mkdir -p /etc/buildkit
    {
        echo '# 由 sdp-node-ops.sh init-hce 生成（CCE 节点 docker.io 直连不通，走镜像源）'
        echo '[registry."docker.io"]'
        local m mirrors_json=""
        for m in ${BUILDKIT_MIRRORS}; do
            mirrors_json="${mirrors_json:+${mirrors_json}, }\"https://${m}\""
        done
        echo "  mirrors = [${mirrors_json}]"
    } > "${conf}"
    log "buildkit mirror 配置写入: ${conf}"
}

ensure_buildkitd() {
    if buildkitd_ok; then
        log "buildkitd 已就绪: $( (buildkitd --version 2>/dev/null || echo buildkitd) | sed -n '1p')"
    else
        if [[ "${CHECK_ONLY}" -eq 1 ]]; then
            mark_missing "buildkitd（GitHub release 二进制，nerdctl build 必需）"
            return 0
        fi
        # 注意（404 排查 2026-10-19 实测）：buildkit 资产名是点分隔且**保留 v 前缀**
        # （buildkit-v0.34.0.linux-amd64.tar.gz），与 nerdctl 资产名
        # （nerdctl-2.4.1-linux-amd64.tar.gz，连字符、无 v）不同，不能共用剥前缀的 ver
        local url="https://github.com/moby/buildkit/releases/download/${BUILDKIT_VERSION}/buildkit-${BUILDKIT_VERSION}.linux-amd64.tar.gz"
        log "安装 buildkit ${BUILDKIT_VERSION}（GitHub release）..."
        curl -fSL --retry 3 -o /tmp/buildkit.tar.gz "${url}"
        tar -C /usr/local -xzf /tmp/buildkit.tar.gz
        rm -f /tmp/buildkit.tar.gz
        buildkitd_ok || die "buildkitd 安装后仍不可用"
        log "buildkitd 就绪: $( (buildkitd --version 2>/dev/null || echo buildkitd) | sed -n '1p')"
    fi

    [[ "${CHECK_ONLY}" -eq 1 ]] && return 0

    # mirror 配置 + 就地拉起（幂等：已在运行则跳过）
    if ! grep -q 'registry."docker.io"' /etc/buildkit/buildkitd.toml 2>/dev/null; then
        ensure_buildkit_mirror_conf
    fi
    if pgrep -x buildkitd >/dev/null 2>&1; then
        log "buildkitd 已在运行（PID $(pgrep -x buildkitd | head -1)），跳过启动"
    elif [[ -S "${CONTAINERD_SOCK}" ]]; then
        log "拉起 buildkitd（containerd worker, addr=${BUILDKIT_ADDR}）..."
        nohup buildkitd --containerd-worker=true --addr "${BUILDKIT_ADDR}" \
            >>/var/log/buildkitd.log 2>&1 </dev/null &
        sleep 3
        pgrep -x buildkitd >/dev/null 2>&1 \
            || die "buildkitd 拉起失败，请查看 /var/log/buildkitd.log"
        log "buildkitd 已拉起（PID $(pgrep -x buildkitd | head -1)）"
    else
        warn "containerd socket 不存在，未拉起 buildkitd（等 containerd 就绪后手工拉起）"
    fi
}

# ---------- go ----------
go_ok() {
    command -v go >/dev/null 2>&1 || return 1
    local v
    v="$( (go version 2>/dev/null || true) | sed -nE 's/^go version go([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' )"
    [[ -n "${v}" ]] || return 1
    ver_ge "${v}" "${MIN_GO_VERSION}"
}

ensure_go() {
    if go_ok; then
        log "go 已就绪: $(go version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "go >= ${MIN_GO_VERSION}"
        return 0
    fi
    local tarball="go${GO_VERSION}.linux-amd64.tar.gz"
    log "安装 go ${GO_VERSION}（${GO_MIRROR}）..."
    curl -fSL --retry 3 -o "/tmp/${tarball}" "${GO_MIRROR}/${tarball}"
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "/tmp/${tarball}"
    rm -f "/tmp/${tarball}"
    ln -sf /usr/local/go/bin/go /usr/local/bin/go
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
    go_ok || die "go 安装后仍不满足 >= ${MIN_GO_VERSION}，请检查 GO_VERSION=${GO_VERSION}"
    log "go 就绪: $(go version)"
}

# ---------- node ----------
node_ok() {
    command -v node >/dev/null 2>&1 || return 1
    local v
    v="$( (node --version 2>/dev/null || true) | sed 's/^v//' )"
    [[ -n "${v}" ]] || return 1
    ver_ge "${v}" "${MIN_NODE_VERSION}"
}

ensure_node() {
    if node_ok; then
        log "node 已就绪: $(node --version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "node >= v${MIN_NODE_VERSION}"
        return 0
    fi
    local tarball="node-${NODE_VERSION}-linux-x64.tar.gz"
    log "安装 node ${NODE_VERSION}（${NODE_DIST_MIRROR}）..."
    curl -fSL --retry 3 -o "/tmp/${tarball}" "${NODE_DIST_MIRROR}/${NODE_VERSION}/${tarball}"
    mkdir -p "${NODEJS_INSTALL_DIR}"
    tar -C "${NODEJS_INSTALL_DIR}" -xzf "/tmp/${tarball}"
    rm -f "/tmp/${tarball}"
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/node" /usr/local/bin/node
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/npm"  /usr/local/bin/npm
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/npx"  /usr/local/bin/npx
    node_ok || die "node 安装后仍不满足 >= v${MIN_NODE_VERSION}"
    log "node 就绪: $(node --version)"
}

# ---------- pnpm ----------
pnpm_ok() {
    command -v pnpm >/dev/null 2>&1 || return 1
    local v
    v="$(pnpm --version 2>/dev/null || true)"
    [[ "${v}" == "${PNPM_MAJOR}".* ]]
}

ensure_pnpm() {
    if pnpm_ok; then
        log "pnpm 已就绪: $(pnpm --version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "pnpm ${PNPM_MAJOR}.x（npm -g 安装）"
        return 0
    fi
    command -v npm >/dev/null 2>&1 || die "npm 不可用，无法安装 pnpm（先确保 node 就绪）"
    log "安装 pnpm@${PNPM_VERSION}（registry=${NPM_REGISTRY}）..."
    npm install -g "pnpm@${PNPM_VERSION}" --registry="${NPM_REGISTRY}"
    # npm -g 的 bin 落在 node 安装根的 bin/ 下，补一个全局 symlink
    ln -sf "$(npm prefix -g)/bin/pnpm" /usr/local/bin/pnpm
    pnpm_ok || die "pnpm 安装后仍不满足 ${PNPM_MAJOR}.x"
    log "pnpm 就绪: $(pnpm --version)"
}

# ---------- helm（部署机依赖：部署用例与 helm 安装链入口） ----------
helm_ok() {
    command -v helm >/dev/null 2>&1
}

ensure_helm() {
    if helm_ok; then
        log "helm 已就绪: $(helm version --short 2>/dev/null | sed -n '1p')"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "helm ${HELM_VERSION}（get.helm.sh 官方二进制）"
        return 0
    fi
    local url="https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz"
    log "安装 helm ${HELM_VERSION}（get.helm.sh）..."
    curl -fSL --retry 3 -o /tmp/helm.tar.gz "${url}"
    tar -C /tmp -xzf /tmp/helm.tar.gz
    install -m 0755 /tmp/linux-amd64/helm /usr/local/bin/helm
    rm -rf /tmp/helm.tar.gz /tmp/linux-amd64
    helm_ok || die "helm 安装后仍不可用"
    log "helm 就绪: $(helm version --short 2>/dev/null | sed -n '1p')"
}

# ---------- 构建机网络韧性（/root/.npmrc，键存在则不动，幂等） ----------
ensure_npmrc() {
    local f="/root/.npmrc" pair key
    [[ -f "${f}" ]] || touch "${f}"
    for pair in \
        "registry=${NPM_REGISTRY}" \
        "network-concurrency=4" \
        "fetch-retries=6" \
        "fetch-retry-mintimeout=20000" \
        "fetch-retry-maxtimeout=120000" \
        "fetch-timeout=600000"; do
        key="${pair%%=*}"
        if ! grep -qE "^${key}=" "${f}"; then
            echo "${pair}" >> "${f}"
            log "npmrc 写入: ${pair}"
        fi
    done
}

# ---------- 代码目录治理（macOS tar 传输遗留，可选） ----------
ensure_sdp_code_usable() {
    local dir="${SDP_CODE_DIR}"
    if [[ ! -d "${dir}" ]]; then
        log "代码目录 ${dir} 不存在，跳过传输遗留治理"
        return 0
    fi
    # macOS tar 传输两大遗留：
    #   1) AppleDouble 元数据文件 ._*
    #   2) 归档保留原始 uid → git 因 dubious ownership 拒绝一切操作
    if find "${dir}" -name '._*' -type f -print -quit 2>/dev/null | grep -q .; then
        log "清理 AppleDouble 元数据文件（${dir} 下 ._*）..."
        find "${dir}" -name '._*' -type f -delete
    fi
    if [[ -n "$(find "${dir}" ! -user root -print -quit 2>/dev/null)" ]]; then
        log "归一属主为 root:root（${dir}）..."
        chown -R root:root "${dir}"
    fi
}

# ---------- 核验 ----------
verify_all() {
    log "========== 环境核验 =========="
    local v
    v="MISSING"; command -v make >/dev/null 2>&1 && v="$(make --version | sed -n '1p')"
    printf '%-12s %s\n' "make" "${v}"
    v="MISSING"; command -v git >/dev/null 2>&1 && v="$(git --version)"
    printf '%-12s %s\n' "git" "${v}"
    v="MISSING(需 >= ${MIN_GO_VERSION})"; go_ok && v="$(go version)"
    printf '%-12s %s\n' "go" "${v}"
    v="MISSING(需 >= v${MIN_NODE_VERSION})"; node_ok && v="$(node --version)"
    printf '%-12s %s\n' "node" "${v}"
    v="MISSING(需 ${PNPM_MAJOR}.x)"; pnpm_ok && v="$(pnpm --version)"
    printf '%-12s %s\n' "pnpm" "${v}"
    v="MISSING(${CONTAINERD_SOCK})"; [[ -S "${CONTAINERD_SOCK}" ]] && v="OK(CCE 托管)"
    printf '%-12s %s\n' "containerd" "${v}"
    v="MISSING"; nerdctl_ok && v="$(nerdctl --version 2>/dev/null | sed -n '1p')"
    printf '%-12s %s\n' "nerdctl" "${v}"
    v="MISSING"; buildkitd_ok && v="$( (buildkitd --version 2>/dev/null || echo OK) | sed -n '1p')"
    printf '%-12s %s\n' "buildkitd" "${v}"
    v="MISSING"; helm_ok && v="$(helm version --short 2>/dev/null | sed -n '1p')"
    printf '%-12s %s\n' "helm" "${v}"
    log "============================="
}

pull_test() {
    local img
    for img in "${PULL_TEST_IMAGES[@]}"; do
        log "拉取验证: ${img}"
        nerdctl pull "${img}"
    done
    log "基础镜像拉取验证通过（containerd 链路可用）"
}

# ---------- 主流程 ----------
main() {
    if ! grep -qE 'ID="?hce"?' /etc/os-release 2>/dev/null; then
        warn "当前系统不是 HCE 2.0（$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release 2>/dev/null || echo unknown)），继续执行但请自行确认兼容性"
    fi
    [[ "$(uname -m)" == "x86_64" ]] || die "仅支持 x86_64（当前 $(uname -m)）"

    if [[ "${CHECK_ONLY}" -eq 0 ]]; then
        [[ "$(id -u)" -eq 0 ]] || die "安装需 root（写 /usr/local）；只检查请加 --check-only"
    fi

    ensure_base_pkgs
    ensure_containerd
    ensure_nerdctl
    ensure_buildkitd
    ensure_go
    ensure_node
    ensure_pnpm
    ensure_helm

    if [[ "${CHECK_ONLY}" -eq 0 ]]; then
        ensure_npmrc
        ensure_sdp_code_usable
    fi

    verify_all

    if [[ "${PULL_TEST}" -eq 1 ]]; then
        [[ "${CHECK_ONLY}" -eq 0 ]] || die "--pull-test 需实际安装模式（不能与 --check-only 同用）"
        containerd_ok || die "containerd/nerdctl 不可达，无法 pull-test"
        pull_test
    fi

    if [[ "${MISSING}" -gt 0 ]]; then
        echo "[env] 结果: ${MISSING} 项依赖缺失"
        exit 1
    fi
    log "环境就绪检查完成"
}

main "$@"
}

# ===== 子命令 init-centos（执行体：centos-stream-9-64bit-env.sh 逐字迁移）=====
run_init_centos() {
# =============================================================================
# centos-stream-9-64bit-env.sh —— CentOS Stream 9 (x86_64) SDP 构建环境就绪脚本
#
# 背景（2026-10-15 依据云上 ECS 实际装机过程固化）：
#   三仓 build/<组件>/build.sh 依赖 make/git/go/node+pnpm/docker(containerd)，
#   本脚本逐项判断，缺失才安装；全部步骤幂等，可重复执行。
#
# 网络现实（国内云 ECS 实测，2026-10-15）：
#   不可用/严重限速：download.docker.com、registry-1.docker.io、GitHub 大文件 clone
#   可用镜像源：mirrors.aliyun.com（docker-ce / golang）
#               registry.npmmirror.com（node 二进制 / npm 包）
#               docker.1panel.live / dockerproxy.net / docker.m.daocloud.io / docker.1ms.run
#   因此所有安装源默认走上述镜像，均可用环境变量覆盖。
#
# 用法:
#   ./centos-stream-9-64bit-env.sh                 # 检查 + 安装缺失项（需 root）
#   ./centos-stream-9-64bit-env.sh --check-only    # 只检查不安装（有缺失则 exit 1）
#   ./centos-stream-9-64bit-env.sh --pull-test     # 装完后附加 docker pull 基础镜像验证
#   ./centos-stream-9-64bit-env.sh -h | --help
#
# 版本/镜像源覆盖示例:
#   GO_VERSION=1.27.2 NODE_VERSION=v22.23.3 ./centos-stream-9-64bit-env.sh
#   NPM_REGISTRY=https://registry.npmmirror.com ./centos-stream-9-64bit-env.sh
#
# 范围说明：平台部署链（pytest 部署用例 / helm 安装）还需要 helm3 + kubeconfig，属部署机依赖，
#           不在本脚本安装范围内（缺失时仅告警）。
# =============================================================================

set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# go：go.mod 要求 >= 1.27.0（MIN），默认安装 2026-10 时点最新 1.27.2
MIN_GO_VERSION="1.27.0"
GO_VERSION="${GO_VERSION:-1.27.2}"
GO_MIRROR="${GO_MIRROR:-https://mirrors.aliyun.com/golang}"

# node：Vite 7 的 Node 22 线基线 22.12（MIN），默认安装 22.23.3
MIN_NODE_VERSION="22.12.0"
NODE_VERSION="${NODE_VERSION:-v22.23.3}"
NODE_DIST_MIRROR="${NODE_DIST_MIRROR:-https://registry.npmmirror.com/-/binary/node}"
NODEJS_INSTALL_DIR="/usr/local/lib/nodejs"

# pnpm：package.json packageManager 钉 pnpm@11.10.0，大版本须为 11
PNPM_MAJOR="11"
PNPM_VERSION="${PNPM_VERSION:-11.10.0}"
NPM_REGISTRY="${NPM_REGISTRY:-https://registry.npmmirror.com}"

# docker：官方源/download.docker.com 与 registry-1.docker.io 不可用，走 aliyun 源 + 多镜像
DOCKER_CE_REPO_FILE="/etc/yum.repos.d/docker-ce.repo"
DOCKER_MIRRORS=(
    "https://docker.1panel.live"
    "https://dockerproxy.net"
    "https://docker.m.daocloud.io"
    "https://docker.1ms.run"
)
PULL_TEST_IMAGES=( ubuntu:22.04 nginx:1.27-alpine )   # 三仓 Dockerfile 的全部基础镜像

# 代码目录治理（macOS tar 传输遗留），目录不存在则跳过
SDP_CODE_DIR="${SDP_CODE_DIR:-/var/sdp}"

CHECK_ONLY=0
PULL_TEST=0
MISSING=0

usage() {
    cat <<'USAGE'
用法: ./centos-stream-9-64bit-env.sh [选项]

选项:
  --check-only            只检查不安装（有缺失 exit 1，可用于流水线 gate）
  --pull-test             装完后附加 docker pull 基础镜像验证（ubuntu:22.04 / nginx:1.27-alpine）
  -h, --help              显示本帮助

环境变量覆盖（示例）:
  GO_VERSION=1.27.2            go 安装版本（最低要求 1.27.0）
  NODE_VERSION=v22.23.3        node 安装版本（最低要求 22.12.0）
  PNPM_VERSION=11.10.0         pnpm 安装版本
  NPM_REGISTRY=<url>           npm/pnpm registry
  GO_MIRROR=<url>              go 安装包镜像
  NODE_DIST_MIRROR=<url>       node 二进制镜像
  SDP_CODE_DIR=/var/sdp        代码目录（存在则清理 macOS tar 遗留并归一属主）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --check-only)  CHECK_ONLY=1; shift ;;
        --pull-test)   PULL_TEST=1; shift ;;
        -h|--help)     usage; exit 0 ;;
        *)             echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[env] $*"; }
warn() { echo "[env][WARN] $*" >&2; }
die()  { echo "[env][ERROR] $*" >&2; exit 1; }
mark_missing() { MISSING=$((MISSING + 1)); warn "缺失: $*"; }

# 语义化版本比较：ver_ge <have> <want>，have >= want 时返回 0
ver_ge() {
    local have="${1}" want="${2}"
    [[ -n "${have}" && -n "${want}" ]] || return 1
    [[ "$(printf '%s\n%s\n' "${have}" "${want}" | sort -V | head -1)" == "${want}" ]]
}

# ---------- 基础依赖（dnf） ----------
PKG_MGR="$(command -v dnf || command -v yum || true)"
[[ -n "${PKG_MGR}" ]] || die "未找到 dnf/yum 包管理器"

ensure_base_pkgs() {
    local pkg
    for pkg in git make curl tar; do
        if command -v "${pkg}" >/dev/null 2>&1; then
            log "基础依赖已装: ${pkg}"
        elif [[ "${CHECK_ONLY}" -eq 1 ]]; then
            mark_missing "${pkg}（dnf 安装）"
        else
            log "安装 ${pkg}..."
            "${PKG_MGR}" -y install "${pkg}"
        fi
    done
}

# ---------- docker + containerd ----------
docker_ok() {
    command -v docker >/dev/null 2>&1 || return 1
    docker info >/dev/null 2>&1
}

install_docker_packages() {
    # 坑（2026-10-15 实测）：quoted heredoc（<<'EOF'）不做变量展开，
    # $releasever/$basearch 必须直接写、绝不能加反斜杠转义——
    # 曾因写成 \$releasever 把反斜杠漏进文件，baseurl 变 "...\9/..." → repomd.xml 404
    cat > "${DOCKER_CE_REPO_FILE}" <<'EOF'
[docker-ce-stable]
name=Docker CE Stable - $basearch
baseurl=https://mirrors.aliyun.com/docker-ce/linux/centos/$releasever/$basearch/stable
enabled=1
gpgcheck=0
EOF
    log "安装 docker-ce / docker-ce-cli / containerd.io（aliyun 源）..."
    "${PKG_MGR}" -y install docker-ce docker-ce-cli containerd.io
}

ensure_docker_mirrors() {
    local dj="/etc/docker/daemon.json"
    mkdir -p /etc/docker
    if [[ -f "${dj}" ]] && grep -q 'registry-mirrors' "${dj}"; then
        log "daemon.json 已配置 registry-mirrors，跳过（如需更新请手工调整 ${dj}）"
        return 0
    fi
    if [[ -f "${dj}" ]]; then
        local bak="${dj}.bak.$(date +%Y%m%d%H%M%S)"
        cp -f "${dj}" "${bak}"
        warn "已有 ${dj}，备份至 ${bak} 后重写（合并 registry-mirrors）"
    fi
    local mirrors_json="" m
    for m in "${DOCKER_MIRRORS[@]}"; do
        if [[ -n "${mirrors_json}" ]]; then mirrors_json="${mirrors_json}, "; fi
        mirrors_json="${mirrors_json}\"${m}\""
    done
    cat > "${dj}" <<EOF
{
  "registry-mirrors": [${mirrors_json}],
  "exec-opts": ["native.cgroupdriver=systemd"]
}
EOF
    log "daemon.json 已写入 ${#DOCKER_MIRRORS[@]} 个 registry mirror（单镜像不稳，多镜像并列才可靠）"
    systemctl restart docker 2>/dev/null || true
}

ensure_docker() {
    if docker_ok; then
        log "docker 已就绪: $(docker --version | sed -n '1p')"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "docker(+containerd.io) 及运行中的 daemon"
        return 0
    fi
    if ! command -v docker >/dev/null 2>&1; then
        install_docker_packages
    else
        log "docker 命令已存在但 daemon 不可达，尝试拉起..."
    fi
    ensure_docker_mirrors
    systemctl enable --now docker
    docker_ok || die "docker 安装后仍不可用，请排查: systemctl status docker / journalctl -u docker"
    log "docker 就绪: $(docker --version | sed -n '1p')"
}

# ---------- go ----------
go_ok() {
    command -v go >/dev/null 2>&1 || return 1
    local v
    v="$( (go version 2>/dev/null || true) | sed -nE 's/^go version go([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' )"
    [[ -n "${v}" ]] || return 1
    ver_ge "${v}" "${MIN_GO_VERSION}"
}

ensure_go() {
    if go_ok; then
        log "go 已就绪: $(go version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "go >= ${MIN_GO_VERSION}"
        return 0
    fi
    local tarball="go${GO_VERSION}.linux-amd64.tar.gz"
    log "安装 go ${GO_VERSION}（${GO_MIRROR}）..."
    curl -fSL --retry 3 -o "/tmp/${tarball}" "${GO_MIRROR}/${tarball}"
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "/tmp/${tarball}"
    rm -f "/tmp/${tarball}"
    ln -sf /usr/local/go/bin/go /usr/local/bin/go
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
    go_ok || die "go 安装后仍不满足 >= ${MIN_GO_VERSION}，请检查 GO_VERSION=${GO_VERSION}"
    log "go 就绪: $(go version)"
}

# ---------- node ----------
node_ok() {
    command -v node >/dev/null 2>&1 || return 1
    local v
    v="$( (node --version 2>/dev/null || true) | sed 's/^v//' )"
    [[ -n "${v}" ]] || return 1
    ver_ge "${v}" "${MIN_NODE_VERSION}"
}

ensure_node() {
    if node_ok; then
        log "node 已就绪: $(node --version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "node >= v${MIN_NODE_VERSION}"
        return 0
    fi
    local tarball="node-${NODE_VERSION}-linux-x64.tar.gz"
    log "安装 node ${NODE_VERSION}（${NODE_DIST_MIRROR}）..."
    curl -fSL --retry 3 -o "/tmp/${tarball}" "${NODE_DIST_MIRROR}/${NODE_VERSION}/${tarball}"
    mkdir -p "${NODEJS_INSTALL_DIR}"
    tar -C "${NODEJS_INSTALL_DIR}" -xzf "/tmp/${tarball}"
    rm -f "/tmp/${tarball}"
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/node" /usr/local/bin/node
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/npm"  /usr/local/bin/npm
    ln -sf "${NODEJS_INSTALL_DIR}/node-${NODE_VERSION}-linux-x64/bin/npx"  /usr/local/bin/npx
    node_ok || die "node 安装后仍不满足 >= v${MIN_NODE_VERSION}"
    log "node 就绪: $(node --version)"
}

# ---------- pnpm ----------
pnpm_ok() {
    command -v pnpm >/dev/null 2>&1 || return 1
    local v
    v="$(pnpm --version 2>/dev/null || true)"
    [[ "${v}" == "${PNPM_MAJOR}".* ]]
}

ensure_pnpm() {
    if pnpm_ok; then
        log "pnpm 已就绪: $(pnpm --version)"
        return 0
    fi
    if [[ "${CHECK_ONLY}" -eq 1 ]]; then
        mark_missing "pnpm ${PNPM_MAJOR}.x（npm -g 安装）"
        return 0
    fi
    command -v npm >/dev/null 2>&1 || die "npm 不可用，无法安装 pnpm（先确保 node 就绪）"
    log "安装 pnpm@${PNPM_VERSION}（registry=${NPM_REGISTRY}）..."
    npm install -g "pnpm@${PNPM_VERSION}" --registry="${NPM_REGISTRY}"
    # npm -g 的 bin 落在 node 安装根的 bin/ 下，补一个全局 symlink
    ln -sf "$(npm prefix -g)/bin/pnpm" /usr/local/bin/pnpm
    pnpm_ok || die "pnpm 安装后仍不满足 ${PNPM_MAJOR}.x"
    log "pnpm 就绪: $(pnpm --version)"
}

# ---------- 构建机网络韧性（/root/.npmrc，键存在则不动，幂等） ----------
ensure_npmrc() {
    local f="/root/.npmrc" pair key
    [[ -f "${f}" ]] || touch "${f}"
    for pair in \
        "registry=${NPM_REGISTRY}" \
        "network-concurrency=4" \
        "fetch-retries=6" \
        "fetch-retry-mintimeout=20000" \
        "fetch-retry-maxtimeout=120000" \
        "fetch-timeout=600000"; do
        key="${pair%%=*}"
        if ! grep -qE "^${key}=" "${f}"; then
            echo "${pair}" >> "${f}"
            log "npmrc 写入: ${pair}"
        fi
    done
}

# ---------- 代码目录治理（macOS tar 传输遗留，可选） ----------
ensure_sdp_code_usable() {
    local dir="${SDP_CODE_DIR}"
    if [[ ! -d "${dir}" ]]; then
        log "代码目录 ${dir} 不存在，跳过传输遗留治理"
        return 0
    fi
    # macOS tar 传输两大遗留（2026-10-15 实测）：
    #   1) AppleDouble 元数据文件 ._*
    #   2) 归档保留原始 uid（如 501）→ git 因 dubious ownership 拒绝一切操作
    if find "${dir}" -name '._*' -type f -print -quit 2>/dev/null | grep -q .; then
        log "清理 AppleDouble 元数据文件（${dir} 下 ._*）..."
        find "${dir}" -name '._*' -type f -delete
    fi
    if [[ -n "$(find "${dir}" ! -user root -print -quit 2>/dev/null)" ]]; then
        log "归一属主为 root:root（${dir}）..."
        chown -R root:root "${dir}"
    fi
}

# ---------- 核验 ----------
verify_all() {
    log "========== 环境核验 =========="
    local v
    v="MISSING"; command -v make >/dev/null 2>&1 && v="$(make --version | sed -n '1p')"
    printf '%-12s %s\n' "make" "${v}"
    v="MISSING"; command -v git >/dev/null 2>&1 && v="$(git --version)"
    printf '%-12s %s\n' "git" "${v}"
    v="MISSING(需 >= ${MIN_GO_VERSION})"; go_ok && v="$(go version)"
    printf '%-12s %s\n' "go" "${v}"
    v="MISSING(需 >= v${MIN_NODE_VERSION})"; node_ok && v="$(node --version)"
    printf '%-12s %s\n' "node" "${v}"
    v="MISSING(需 ${PNPM_MAJOR}.x)"; pnpm_ok && v="$(pnpm --version)"
    printf '%-12s %s\n' "pnpm" "${v}"
    v="MISSING"; docker_ok && v="$(docker --version | sed -n '1p')"
    printf '%-12s %s\n' "docker" "${v}"
    v="MISSING"; command -v containerd >/dev/null 2>&1 && v="$(containerd --version | sed -n '1p')"
    printf '%-12s %s\n' "containerd" "${v}"
    command -v helm >/dev/null 2>&1 || warn "helm 未安装：平台部署链需要；不在本脚本安装范围，请另行安装"
    log "============================="
}

pull_test() {
    local img
    for img in "${PULL_TEST_IMAGES[@]}"; do
        log "拉取验证: ${img}"
        docker pull "${img}"
    done
    log "基础镜像拉取验证通过（registry mirror 链路可用）"
}

# ---------- 主流程 ----------
main() {
    if ! grep -qE 'VERSION_ID="9"' /etc/os-release 2>/dev/null; then
        warn "当前系统不是 CentOS 9 系（$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release 2>/dev/null || echo unknown)），继续执行但请自行确认兼容性"
    fi
    [[ "$(uname -m)" == "x86_64" ]] || die "仅支持 x86_64（当前 $(uname -m)）"

    if [[ "${CHECK_ONLY}" -eq 0 ]]; then
        [[ "$(id -u)" -eq 0 ]] || die "安装需 root（写 /usr/local、/etc）；只检查请加 --check-only"
    fi

    ensure_base_pkgs
    ensure_docker
    ensure_go
    ensure_node
    ensure_pnpm

    if [[ "${CHECK_ONLY}" -eq 0 ]]; then
        ensure_npmrc
        ensure_sdp_code_usable
    fi

    verify_all

    if [[ "${PULL_TEST}" -eq 1 ]]; then
        [[ "${CHECK_ONLY}" -eq 0 ]] || die "--pull-test 需实际安装模式（不能与 --check-only 同用）"
        docker_ok || die "docker 不可用，无法 pull-test"
        pull_test
    fi

    if [[ "${MISSING}" -gt 0 ]]; then
        echo "[env] 结果: ${MISSING} 项依赖缺失"
        exit 1
    fi
    log "环境就绪检查完成"
}

main "$@"
}

# ===== 子命令 stock（执行体：stock-images.sh 逐字迁移）=====
run_stock() {
# =============================================================================
# stock-images.sh —— 部署机镜像备货：把平台依赖的第三方镜像备入目标 registry
#
# 三个来源，按镜像分别取用：
#   1. keycloak（chart 子 chart 依赖）：优先离线 tar（public-images/，不出网），
#      tar 缺失时回退 pull upstream（quay.io）
#   2. postgres（hub/keycloak 数据库）：离线 tar（public-images/ 或 PG_TAR 覆盖）load 后重打 tag
#   3. public-images/ 全量（--only tars）：目录内每个 tar load 后按文件名还原的
#      镜像引用重打 tag 推送（harbor bitnamilegacy/* 等"归档仓库"镜像的离线备货主路径，
#      不再依赖 docker.io/bitnamilegacy 归档仓库可达性）
#   4. runner Job 镜像（--only job-images）：executor/job_builder.go 四个默认镜像的
#      上游映射固化（git/curl/helm/kubectl）。kubectl 上游 bitnami/kubectl 已随 bitnami
#      归档 404，缺省源改 bitnamilegacy/kubectl（KUBECTL_SOURCE 可指 registry.k8s.io/kubectl
#      官方源，注意其 tag 形如 v1.30.3）。四镜像各有离线 tar 快路径（IMAGES_DIR 内
#      docker.io__<path>_<tag>.tar 命名，与 public-images/ 单一真源共用），缺失才 pull。
#      pull/push 按宿主平台单架构复制；arm 集群需
#      --all-platforms 能力的工具或 SDP_JOB_IMAGE_* 覆盖（多架构复制属独立工程）
#
# tar 命名约定（public-images/ 单一真源，local-kind-dev 与 prod-deployment 共用）：
#   镜像完整引用中的 "/" 编码为 "__"、name 与 tag 间的 ":" 编码为最后一个 "_"；
#   例：bitnamilegacy__harbor-core_2.13.2-debian-12-r3.tar -> bitnamilegacy/harbor-core:2.13.2-debian-12-r3
#       quay.io__keycloak__keycloak_26.7.4.tar             -> quay.io/keycloak/keycloak:26.7.4
#       registry_2.tar                                     -> registry:2
#
# 三组件自身镜像由 release.sh 聚合的组件包自带，不在本脚本范围。
#
# 前置：
#   * 目标 registry 已登录（凭据落 ${DOCKER_CONFIG:-$HOME/.docker}/config.json；
#     containerd/nerdctl 与 docker 共用该凭据文件）
#   * 容器运行时可用：nerdctl（CCE 节点，复用宿主 containerd）或 docker
#
# 用法:
#   ./stock-images.sh                        # 全量备货（keycloak + postgres + tars）
#   ./stock-images.sh --only keycloak       # 只备 keycloak
#   ./stock-images.sh --only postgres       # 只备 postgres
#   ./stock-images.sh --only tars           # 只备 public-images/ 全量 tar
#   ./stock-images.sh -h | --help
#
# 覆盖示例:
#   REGISTRY_ADDR=swr.cn-north-4.myhuaweicloud.com REGISTRY_PROJECT=sdp-2026 ./stock-images.sh
#   PG_TAR=/root/sdp/postgres_16-alpine.tar ./stock-images.sh --only postgres
# =============================================================================

set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
REGISTRY_ADDR="${REGISTRY_ADDR:-swr.cn-north-4.myhuaweicloud.com}"
REGISTRY_PROJECT="${REGISTRY_PROJECT:-sdp-2026}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# 离线镜像缓存目录（单一真源 = env 仓根 public-images/）
IMAGES_DIR="${IMAGES_DIR:-${SCRIPT_DIR}/../public-images}"

# keycloak：chart values 默认指向 harbor.sdpworkflow.com（仅 kind 可达），云上须换成
# 可达 registry；upstream = quay.io/keycloak/keycloak（仅离线 tar 缺失时才出网 pull）
KEYCLOAK_VERSION="${KEYCLOAK_VERSION:-26.7.4}"
KEYCLOAK_SOURCE="${KEYCLOAK_SOURCE:-quay.io/keycloak/keycloak}"

# postgres：离线 tar 备货路径与 tar 内镜像的 name:tag（load 产出原始 tag）
PG_TAR="${PG_TAR:-${IMAGES_DIR}/postgres_16-alpine.tar}"
PG_IMAGE="${PG_IMAGE:-postgres:16-alpine}"

# runner Job 镜像（上游映射与 runner/pkg/executor/job_builder.go Default* 同源）
# kubectl 上游 bitnami/kubectl:1.30 已随 bitnami 归档 404，缺省走 bitnamilegacy 残留
# （amd64+arm64 齐全）。官方 registry.k8s.io/kubectl（v1.30.3 实测）无 shell 且
# entrypoint=/bin/kubectl，而 Job 消费命令是 sh -c 包装——不可直接改用，切官方
# 须先落自建工具镜像（debian-slim + 官方 kubectl 二进制）。
GIT_SOURCE="${GIT_SOURCE:-docker.io/alpine/git:2.45.2}"
CURL_SOURCE="${CURL_SOURCE:-docker.io/curlimages/curl:8.8.0}"
HELM_SOURCE="${HELM_SOURCE:-docker.io/alpine/helm:3.14.4}"
KUBECTL_SOURCE="${KUBECTL_SOURCE:-docker.io/bitnamilegacy/kubectl:1.30}"

ONLY=""

usage() {
    cat <<'USAGE'
用法: ./stock-images.sh [选项]

选项:
  --only keycloak|postgres|tars|job-images
                              只备货指定镜像（缺省全量；tars = public-images/ 全量，
                              job-images = runner Job 四镜像）

环境变量覆盖（示例）:
  REGISTRY_ADDR=<host>        目标 registry 地址
  REGISTRY_PROJECT=<project>  目标 registry 项目/组织
  IMAGES_DIR=<dir>            离线镜像缓存目录（缺省 env 仓根 public-images/）
  KEYCLOAK_VERSION=26.7.4     keycloak 版本 tag
  KEYCLOAK_SOURCE=<image>     keycloak 上游镜像（离线 tar 缺失时的 pull 回退源）
  PG_TAR=<path>               postgres 离线镜像 tar 路径（缺省 IMAGES_DIR/postgres_16-alpine.tar）
  PG_IMAGE=<name:tag>         tar 内 postgres 镜像的 name:tag（load 后的原始 tag）
  GIT_SOURCE / CURL_SOURCE / HELM_SOURCE / KUBECTL_SOURCE=<image>
                              runner Job 镜像上游（kubectl 缺省 bitnamilegacy/kubectl:1.30，
                              原 bitnami/kubectl 已随归档 404；registry.k8s.io/kubectl
                              官方镜像无 shell，不可直接替代）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --only)  ONLY="${2:?--only 需要值}"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[stock] $*"; }
die()  { echo "[stock][ERROR] $*" >&2; exit 1; }

# ---------- 前置检查 ----------
RUNTIME=""
if command -v nerdctl >/dev/null 2>&1; then
    RUNTIME="nerdctl"
elif command -v docker >/dev/null 2>&1; then
    RUNTIME="docker"
else
    die "未找到 nerdctl 或 docker（CCE 节点请先跑 hce-2.0-64bit-env.sh 装 nerdctl）"
fi
log "容器运行时: ${RUNTIME}"

# registry 登录态：凭据文件里须含目标 registry（push 未经认证会直接 401）
CRED_FILE="${DOCKER_CONFIG:-$HOME/.docker}/config.json"
if [[ ! -f "${CRED_FILE}" ]] || ! grep -q "\"${REGISTRY_ADDR}" "${CRED_FILE}"; then
    die "registry ${REGISTRY_ADDR} 未登录（${CRED_FILE} 无凭据）——先执行 registry login"
fi

repo() { echo "${REGISTRY_ADDR}/${REGISTRY_PROJECT}/$1"; }

# tar 文件名 -> 镜像完整引用（约定见文件头：__=/、末个 _=:）
tar_ref() {
    local base="${1%.tar}"
    local ref="${base%_*}:${base##*_}"
    echo "${ref//__//}"
}

stock_keycloak() {
    local dst; dst="$(repo keycloak):${KEYCLOAK_VERSION}"
    # 离线快路径：public-images/ 内有对应版本 tar 时直接 load，不出网
    local tar="${IMAGES_DIR}/quay.io__keycloak__keycloak_${KEYCLOAK_VERSION}.tar"
    if [[ -f "${tar}" ]]; then
        log "keycloak: ${tar} -> ${dst}（离线 tar）"
        "${RUNTIME}" load -i "${tar}"
    else
        log "keycloak: ${KEYCLOAK_SOURCE}:${KEYCLOAK_VERSION} -> ${dst}（离线 tar 缺失，回退 pull upstream）"
        "${RUNTIME}" pull "${KEYCLOAK_SOURCE}:${KEYCLOAK_VERSION}"
    fi
    "${RUNTIME}" tag "${KEYCLOAK_SOURCE}:${KEYCLOAK_VERSION}" "${dst}"
    "${RUNTIME}" push "${dst}"
    log "keycloak 备货完成: ${dst}"
}

stock_postgres() {
    [[ -n "${PG_TAR}" ]] || die "PG_TAR 未设置（postgres 走离线 tar 备货）"
    [[ -f "${PG_TAR}" ]] || die "PG_TAR 不存在: ${PG_TAR}"
    local dst; dst="$(repo postgres):${PG_IMAGE##*:}"
    log "postgres: ${PG_TAR} (${PG_IMAGE}) -> ${dst}"
    "${RUNTIME}" load -i "${PG_TAR}"
    "${RUNTIME}" tag "${PG_IMAGE}" "${dst}"
    "${RUNTIME}" push "${dst}"
    log "postgres 备货完成: ${dst}"
}

stock_tars() {
    # 目标名保留完整原始 repo 路径（<registry>/<project>/bitnamilegacy/harbor-core 等），
    # 与 harbor values 的 global.imageRegistry 拼接结果一致（SWR 侧既有实证见 pytest config
    # harbor.envoy_image = <addr>/<project>/envoyproxy/envoy）。keycloak/postgres 另有专用
    # 函数推扁平名（<project>/keycloak），本函数的全量镜像路径不替代它们。
    [[ -d "${IMAGES_DIR}" ]] || die "离线镜像缓存目录不存在: ${IMAGES_DIR}"
    local tars=("${IMAGES_DIR}"/*.tar)
    [[ ${#tars[@]} -gt 0 && -e "${tars[0]}" ]] || die "${IMAGES_DIR} 下无 *.tar"
    local tar ref dst ok=0 fail=0
    for tar in "${tars[@]}"; do
        ref="$(tar_ref "$(basename "${tar}")")"
        dst="${REGISTRY_ADDR}/${REGISTRY_PROJECT}/${ref}"
        log "tar 备货: $(basename "${tar}") (${ref}) -> ${dst}"
        if "${RUNTIME}" load -i "${tar}" \
            && "${RUNTIME}" tag "${ref}" "${dst}" \
            && "${RUNTIME}" push "${dst}"; then
            ok=$((ok+1))
        else
            echo "[stock][ERROR] 备货失败: ${ref}" >&2
            fail=$((fail+1))
        fi
    done
    log "public-images 全量备货结束: ok=${ok} fail=${fail}"
    [[ ${fail} -eq 0 ]] || die "存在备货失败镜像（见上）"
}

stock_job_images() {
    # 目标名扁平（<project>/git:2.45.2 等），与 job_builder.go Default* 一致；
    # 离线快路径：IMAGES_DIR 内有对应 tar 时直接 load 不出网，缺失才回退 pull upstream
    local item src dst name tar
    for item in \
        "git|docker.io__alpine__git_2.45.2.tar|${GIT_SOURCE}|git:2.45.2" \
        "curl|docker.io__curlimages__curl_8.8.0.tar|${CURL_SOURCE}|curl:8.8.0" \
        "helm|docker.io__alpine__helm_3.14.4.tar|${HELM_SOURCE}|helm:3.14.4" \
        "kubectl|docker.io__bitnamilegacy__kubectl_1.30.tar|${KUBECTL_SOURCE}|kubectl:1.30"; do
        name="${item%%|*}"; item="${item#*|}"
        tar="${IMAGES_DIR}/${item%%|*}"; item="${item#*|}"
        src="${item%%|*}"; dst="$(repo "${item##*|}")"
        if [[ -f "${tar}" ]]; then
            log "job 镜像 ${name}: ${tar} -> ${dst}（离线 tar）"
            "${RUNTIME}" load -i "${tar}"
        else
            log "job 镜像 ${name}: ${src} -> ${dst}（离线 tar 缺失，回退 pull upstream）"
            "${RUNTIME}" pull "${src}"
        fi
        "${RUNTIME}" tag "${src}" "${dst}"
        "${RUNTIME}" push "${dst}"
    done
    log "job 镜像备货结束（单架构=宿主平台；arm 集群见头注释）"
}

# ---------- 主流程 ----------
case "${ONLY}" in
    "")         stock_keycloak; stock_postgres; stock_tars ;;
    keycloak)   stock_keycloak ;;
    postgres)   stock_postgres ;;
    tars)       stock_tars ;;
    job-images) stock_job_images ;;
    *)          echo "错误: --only 仅支持 keycloak|postgres|tars|job-images"; usage; exit 1 ;;
esac
log "镜像备货结束"
}

# ===== 子命令 cleanup-harbor（执行体：cleanup-harbor.sh 逐字迁移）=====
run_cleanup_harbor() {
# Harbor 清理脚本（华为云 CCE / HCE 2.0 托管 K8s）。
#
# 清理范围（默认仅可逆卸载，保留命名空间与 PVC 数据）：
#   - harbor 命名空间下的 helm release：harbor（bitnamicharts/harbor 27.0.3）
#   - harbor 命名空间下的 Gateway `harbor-gateway` 与 HTTPRoute（harbor / harbor-http-redirect，释放 ELB）
#   - harbor 命名空间下的 TLS Secret `harbor-tls`（helm 卸载不清理）
#   - kube-system 下的 `harbor-ca-trust` DaemonSet（每节点写 /etc/hosts 域名映射与 certs.d/hosts.toml；
#     harbor 移除后不再需要，留之会在新节点纳管时写入失效的域名映射）
#
# 不可逆选项（默认关闭，需显式开启）：
#   --delete-pvc         删除 harbor 下 PVC（registry 50Gi + postgres 8Gi + trivy 5Gi + redis 8Gi + jobservice 1Gi）；
#                        harbor chart 对 registry PVC 设了 resourcePolicy: keep，卸载不删，须显式删；数据不可逆
#   --delete-namespace   删除整个 harbor 命名空间（级联删全部资源+PVC）
#
# 安全：执行任何删除前默认把 harbor / kube-system(harbor-ca-trust) 资源 manifest 备份到 BACKUP_DIR。
#       本脚本不触碰 envoy-gateway GatewayClass（CCE 托管插件）。
set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
NAMESPACE="harbor"
CA_TRUST_NS="kube-system"
CA_TRUST_DS="harbor-ca-trust"
KUBECONFIG_PATH=""
BACKUP_DIR="${SCRIPT_DIR}/.cleanup-backup"
DRY_RUN=0
NO_BACKUP=0
DELETE_PVC=0
DELETE_NAMESPACE=0

usage() {
    cat <<USAGE
用法: ./cleanup-harbor.sh [选项]

选项:
  --namespace <ns>        harbor 命名空间，默认 ${NAMESPACE}
  --kubeconfig <path>    指定 kubeconfig（默认 /root/.kube/config 或环境 KUBECONFIG）
  --backup-dir <dir>     删除前 manifest 备份目录，默认 ${BACKUP_DIR}
  --no-backup            跳过删除前备份
  --delete-pvc           删除 harbor 下 PVC（registry 50Gi 等，数据不可逆），默认关
  --delete-namespace     删除整个 harbor 命名空间（级联删全部资源+PVC），默认关
  --dry-run              只打印将执行的命令，不实际执行
  -h, --help             显示本帮助

示例:
  ./cleanup-harbor.sh                    # 仅可逆卸载（保留 ns+PVC）
  ./cleanup-harbor.sh --delete-namespace # 连 harbor 命名空间与 PVC 一并删除（不可逆）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --namespace)         [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; NAMESPACE="$2"; shift 2 ;;
        --kubeconfig)        [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; KUBECONFIG_PATH="$2"; shift 2 ;;
        --backup-dir)        [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; BACKUP_DIR="$2"; shift 2 ;;
        --no-backup)         NO_BACKUP=1; shift ;;
        --delete-pvc)        DELETE_PVC=1; shift ;;
        --delete-namespace)  DELETE_NAMESPACE=1; shift ;;
        --dry-run)           DRY_RUN=1; shift ;;
        -h|--help)           usage; exit 0 ;;
        *)                   echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[cleanup-harbor] $*"; }
warn() { echo "[cleanup-harbor][WARN] $*" >&2; }

run() {
    if [[ "${DRY_RUN}" -eq 1 ]]; then
        echo "[dry-run] $*"
    else
        "$@"
    fi
}

# ---------- 阶段 0：前置检查 ----------
for tool in kubectl helm; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "错误: 未找到 ${tool}"; exit 1; }
done

if [[ -z "${KUBECONFIG_PATH}" && -f /root/.kube/config ]]; then
    KUBECONFIG_PATH=/root/.kube/config
fi
if [[ -n "${KUBECONFIG_PATH}" ]]; then
    [[ -f "${KUBECONFIG_PATH}" ]] || { echo "错误: kubeconfig 不存在: ${KUBECONFIG_PATH}"; exit 1; }
    export KUBECONFIG="${KUBECONFIG_PATH}"
fi

run kubectl cluster-info >/dev/null || { echo "错误: 集群不可达，检查 kubeconfig"; exit 1; }
log "集群可达"

# ---------- 阶段 1：删除前备份 ----------
if [[ "${NO_BACKUP}" -ne 1 ]]; then
    mkdir -p "${BACKUP_DIR}"
    out="${BACKUP_DIR}/harbor-$(date +%Y%m%d-%H%M%S).yaml"
    log "备份 ns=${NAMESPACE} 资源到 ${out}"
    if [[ "${DRY_RUN}" -ne 1 ]]; then
        kubectl get all,rollout,gateway,httproute,pvc,secret,sa,cm \
            -n "${NAMESPACE}" -o yaml > "${out}" 2>/dev/null \
            || warn "备份 ${NAMESPACE} 部分资源失败（可忽略）"
    fi
    # harbor-ca-trust DaemonSet 备份（在 kube-system）
    dsout="${BACKUP_DIR}/harbor-ca-trust-$(date +%Y%m%d-%H%M%S).yaml"
    log "备份 DaemonSet ${CA_TRUST_DS} (ns ${CA_TRUST_NS}) 到 ${dsout}"
    if [[ "${DRY_RUN}" -ne 1 ]]; then
        kubectl get ds "${CA_TRUST_DS}" -n "${CA_TRUST_NS}" -o yaml > "${dsout}" 2>/dev/null \
            || warn "备份 ${CA_TRUST_DS} 失败（可忽略）"
    fi
else
    log "--no-backup 已设，跳过备份"
fi

# ---------- 阶段 2：卸载 harbor helm release ----------
if helm status harbor -n "${NAMESPACE}" >/dev/null 2>&1; then
    log "卸载 release harbor (ns ${NAMESPACE})"
    run helm uninstall harbor -n "${NAMESPACE}"
else
    log "release harbor 在 ${NAMESPACE} 不存在，跳过"
fi

# ---------- 阶段 3：删除网关与路由（释放 ELB） ----------
log "==> 删除网关 harbor-gateway 与 HTTPRoute（释放 ELB）"
run kubectl delete gateway harbor-gateway -n "${NAMESPACE}" --ignore-not-found
run kubectl delete httproute -n "${NAMESPACE}" --all --ignore-not-found
run kubectl delete secret harbor-tls -n "${NAMESPACE}" --ignore-not-found

# ---------- 阶段 4：删除 harbor-ca-trust DaemonSet ----------
log "==> 删除 ${CA_TRUST_NS}/${CA_TRUST_DS} DaemonSet（节点 registry 可达性，harbor 移除后无需保留）"
run kubectl delete ds "${CA_TRUST_DS}" -n "${CA_TRUST_NS}" --ignore-not-found

# ---------- 阶段 5：可选删除 PVC / 命名空间 ----------
if [[ "${DELETE_NAMESPACE}" -eq 1 ]]; then
    log "==> 删除整个命名空间 ${NAMESPACE}（级联删除全部资源与 PVC，不可逆）"
    run kubectl delete ns "${NAMESPACE}" --ignore-not-found
else
    if [[ "${DELETE_PVC}" -eq 1 ]]; then
        log "==> 删除 ${NAMESPACE} 下 PVC（registry 50Gi 等数据不可逆；resourcePolicy: keep 须显式删）"
        run kubectl delete pvc -n "${NAMESPACE}" --all --ignore-not-found
    else
        log "保留命名空间 ${NAMESPACE} 与其中 PVC（数据）。删除 PVC 加 --delete-pvc；删 ns 加 --delete-namespace"
    fi
fi

log "harbor 清理完成（可逆部分）。不可逆选项未开启时，命名空间与 PVC 仍保留。"
}

# ===== 子命令 cleanup-canary（执行体：cleanup-nginx-canary.sh 逐字迁移）=====
run_cleanup_canary() {
# nginx 测试案例清理脚本（华为云 CCE / HCE 2.0 托管 K8s）。
#
# 清理范围（默认仅可逆卸载，保留命名空间与 PVC 数据）：
#   - 两个 nginx-canary helm release：sdp-run（rev2，灰度测试入口）与 sdp-workflow（rev3，基线部署）
#   - sdp-run 中由 runner 控制器动态创建、helm 不管理的灰度遗留：
#       * Rollout CR（pipeline.sdp.io/v1alpha1，如 pr-3b78b722-canary-task）
#       * canary Deployment（nginx-canary-canary）
#       * 分流 Service（nginx-canary-sdp，app-only selector）
#       * taskrun 测试 Job / Pod
#
# 不可逆选项（默认关闭，需显式开启）：
#   --delete-pvc         删除 sdp-run 下 PVC（本案例无持久化 PVC，通常为空，仅兜底）
#   --delete-namespace   删除整个 sdp-run 命名空间（级联删全部资源+PVC）
#
# 安全：执行任何删除前默认把 sdp-run 资源 manifest 备份到 BACKUP_DIR（--no-backup 可跳过）。
#       注意：本脚本只动 nginx 测试相关资源，不触碰 sdp-workflow 的平台组件。
set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
RUN_NAMESPACE="sdp-run"
KUBECONFIG_PATH=""
BACKUP_DIR="${SCRIPT_DIR}/.cleanup-backup"
DRY_RUN=0
NO_BACKUP=0
DELETE_PVC=0
DELETE_NAMESPACE=0

# 两个 nginx-canary release 所在命名空间
NGINX_RELEASE_NS=(sdp-run sdp-workflow)

usage() {
    cat <<USAGE
用法: ./cleanup-nginx-canary.sh [选项]

选项:
  --run-namespace <ns>   canary 测试运行命名空间，默认 ${RUN_NAMESPACE}
  --kubeconfig <path>    指定 kubeconfig（默认 /root/.kube/config 或环境 KUBECONFIG）
  --backup-dir <dir>     删除前 manifest 备份目录，默认 ${BACKUP_DIR}
  --no-backup            跳过删除前备份
  --delete-pvc           删除 sdp-run 下 PVC，默认关
  --delete-namespace     删除整个 sdp-run 命名空间（级联删全部资源+PVC），默认关
  --dry-run              只打印将执行的命令，不实际执行
  -h, --help             显示本帮助

示例:
  ./cleanup-nginx-canary.sh                    # 仅可逆卸载（保留 ns+PVC）
  ./cleanup-nginx-canary.sh --delete-namespace # 连 sdp-run 命名空间一并删除（不可逆）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --run-namespace)     [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; RUN_NAMESPACE="$2"; shift 2 ;;
        --kubeconfig)        [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; KUBECONFIG_PATH="$2"; shift 2 ;;
        --backup-dir)        [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; BACKUP_DIR="$2"; shift 2 ;;
        --no-backup)         NO_BACKUP=1; shift ;;
        --delete-pvc)        DELETE_PVC=1; shift ;;
        --delete-namespace)  DELETE_NAMESPACE=1; shift ;;
        --dry-run)           DRY_RUN=1; shift ;;
        -h|--help)           usage; exit 0 ;;
        *)                   echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[cleanup-nginx] $*"; }
warn() { echo "[cleanup-nginx][WARN] $*" >&2; }

run() {
    if [[ "${DRY_RUN}" -eq 1 ]]; then
        echo "[dry-run] $*"
    else
        "$@"
    fi
}

# ---------- 阶段 0：前置检查 ----------
for tool in kubectl helm; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "错误: 未找到 ${tool}"; exit 1; }
done

if [[ -z "${KUBECONFIG_PATH}" && -f /root/.kube/config ]]; then
    KUBECONFIG_PATH=/root/.kube/config
fi
if [[ -n "${KUBECONFIG_PATH}" ]]; then
    [[ -f "${KUBECONFIG_PATH}" ]] || { echo "错误: kubeconfig 不存在: ${KUBECONFIG_PATH}"; exit 1; }
    export KUBECONFIG="${KUBECONFIG_PATH}"
fi

run kubectl cluster-info >/dev/null || { echo "错误: 集群不可达，检查 kubeconfig"; exit 1; }
log "集群可达"

# ---------- 阶段 1：删除前备份 ----------
if [[ "${NO_BACKUP}" -ne 1 ]]; then
    mkdir -p "${BACKUP_DIR}"
    for ns in "${NGINX_RELEASE_NS[@]}"; do
        out="${BACKUP_DIR}/nginx-${ns}-$(date +%Y%m%d-%H%M%S).yaml"
        log "备份 ns=${ns} 资源到 ${out}"
        if [[ "${DRY_RUN}" -ne 1 ]]; then
            kubectl get all,rollout,pvc,secret,sa,cm -n "${ns}" -o yaml > "${out}" 2>/dev/null \
                || warn "备份 ${ns} 部分资源失败（可忽略）"
        fi
    done
else
    log "--no-backup 已设，跳过备份"
fi

# ---------- 阶段 2：卸载两个 nginx-canary helm release ----------
uninstall_release() {
    local rel="$1" ns="$2"
    if helm status "${rel}" -n "${ns}" >/dev/null 2>&1; then
        log "卸载 release ${rel} (ns ${ns})"
        run helm uninstall "${rel}" -n "${ns}"
    else
        log "release ${rel} 在 ${ns} 不存在，跳过"
    fi
}

for ns in "${NGINX_RELEASE_NS[@]}"; do
    uninstall_release nginx-canary "${ns}"
done

# ---------- 阶段 3：删除 runner 动态创建的灰度遗留（sdp-run） ----------
# helm uninstall 不会清理 runner 控制器在灰度期间动态建的对象，必须显式删除。
log "==> 删除 sdp-run 中 runner 动态创建的灰度遗留"
run kubectl delete rollout --all -n "${RUN_NAMESPACE}" --ignore-not-found
# 清理 workloads / services / jobs / pods（test 命名空间，全部为测试产物）
run kubectl delete all --all -n "${RUN_NAMESPACE}" --ignore-not-found

# ---------- 阶段 4：可选删除 PVC / 命名空间 ----------
if [[ "${DELETE_NAMESPACE}" -eq 1 ]]; then
    log "==> 删除整个命名空间 ${RUN_NAMESPACE}（级联删除全部资源与 PVC，不可逆）"
    run kubectl delete ns "${RUN_NAMESPACE}" --ignore-not-found
else
    if [[ "${DELETE_PVC}" -eq 1 ]]; then
        log "==> 删除 ${RUN_NAMESPACE} 下 PVC（数据不可逆）"
        run kubectl delete pvc -n "${RUN_NAMESPACE}" --all --ignore-not-found
    else
        log "保留命名空间 ${RUN_NAMESPACE} 与其中资源。删除 PVC 加 --delete-pvc；删 ns 加 --delete-namespace"
    fi
fi

log "nginx 测试案例清理完成（可逆部分）。不可逆选项未开启时，sdp-run 命名空间与 PVC 仍保留。"
}

# ===== 子命令 cleanup-platform（执行体：cleanup-sdp-platform.sh 逐字迁移）=====
run_cleanup_platform() {
# SDP 平台清理脚本（华为云 CCE / HCE 2.0 托管 K8s）。
#
# 清理范围（默认仅可逆卸载，保留命名空间与 PVC 数据）：
#   - sdp-workflow 下的 helm release：console / hub / runner / postgresql
#     （hub 卸载会一并移除其 chart 托管的 hub-keycloak StatefulSet 与 keycloak HTTPRoute）
#   - sdp-workflow 下的 Gateway `sdp-gateway` 及其全部 HTTPRoute（释放 CCE 插件按 listeners 创建的 ELB）
#
# 不可逆选项（默认关闭，需显式开启）：
#   --delete-crds        删除集群级平台 CRD（pipelineruns/rollouts/taskruns.pipeline.sdp.io）
#                        会级联删除全部 CR；仅在确认不再需要平台 API 时开启
#   --delete-pvc         删除 sdp-workflow 下的 PVC（data-postgres-0 20Gi、hub-artifacts 10Gi）——数据不可逆
#   --delete-namespace   删除整个 sdp-workflow 命名空间（级联删除其中所有资源与 PVC）
#
# 安全：执行任何删除前默认把各命名空间资源 manifest 备份到 BACKUP_DIR（--no-backup 可跳过）。
#       本脚本不触碰 envoy-gateway GatewayClass（CCE 托管插件，删除即破坏插件）。
set -euo pipefail

# ---------- 可变输入（参数化，逻辑体不写死） ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
NAMESPACE="sdp-workflow"
KUBECONFIG_PATH=""
BACKUP_DIR="${SCRIPT_DIR}/.cleanup-backup"
DRY_RUN=0
NO_BACKUP=0
DELETE_CRDS=0
DELETE_PVC=0
DELETE_NAMESPACE=0

# sdp-workflow 下的平台 helm release（卸载顺序：先应用后数据）
PLATFORM_RELEASES=(console hub runner postgresql)

usage() {
    cat <<USAGE
用法: ./cleanup-sdp-platform.sh [选项]

选项:
  --namespace <ns>        平台命名空间，默认 ${NAMESPACE}
  --kubeconfig <path>     指定 kubeconfig（默认 /root/.kube/config 或环境 KUBECONFIG）
  --backup-dir <dir>      删除前 manifest 备份目录，默认 ${BACKUP_DIR}
  --no-backup             跳过删除前备份
  --delete-crds           删除集群级平台 CRD（级联删全部 CR），默认关
  --delete-pvc            删除命名空间下 PVC（数据不可逆），默认关
  --delete-namespace      删除整个命名空间（级联删全部资源+PVC），默认关
  --dry-run               只打印将执行的命令，不实际执行
  -h, --help              显示本帮助

示例:
  ./cleanup-sdp-platform.sh                       # 仅可逆卸载（保留 ns+PVC）
  ./cleanup-sdp-platform.sh --dry-run             # 预览
  ./cleanup-sdp-platform.sh --delete-namespace    # 连命名空间一并删除（不可逆）
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --namespace)          [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; NAMESPACE="$2"; shift 2 ;;
        --kubeconfig)         [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; KUBECONFIG_PATH="$2"; shift 2 ;;
        --backup-dir)         [[ $# -lt 2 ]] && { echo "错误: $1 缺少参数"; usage; exit 1; }; BACKUP_DIR="$2"; shift 2 ;;
        --no-backup)          NO_BACKUP=1; shift ;;
        --delete-crds)        DELETE_CRDS=1; shift ;;
        --delete-pvc)         DELETE_PVC=1; shift ;;
        --delete-namespace)   DELETE_NAMESPACE=1; shift ;;
        --dry-run)            DRY_RUN=1; shift ;;
        -h|--help)            usage; exit 0 ;;
        *)                    echo "错误: 未知参数 $1"; usage; exit 1 ;;
    esac
done

log()  { echo "[cleanup-platform] $*"; }
warn() { echo "[cleanup-platform][WARN] $*" >&2; }

run() {  # dry-run 感知的命令执行
    if [[ "${DRY_RUN}" -eq 1 ]]; then
        echo "[dry-run] $*"
    else
        "$@"
    fi
}

# ---------- 阶段 0：前置检查 ----------
for tool in kubectl helm; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "错误: 未找到 ${tool}"; exit 1; }
done

if [[ -z "${KUBECONFIG_PATH}" && -f /root/.kube/config ]]; then
    KUBECONFIG_PATH=/root/.kube/config
fi
if [[ -n "${KUBECONFIG_PATH}" ]]; then
    [[ -f "${KUBECONFIG_PATH}" ]] || { echo "错误: kubeconfig 不存在: ${KUBECONFIG_PATH}"; exit 1; }
    export KUBECONFIG="${KUBECONFIG_PATH}"
fi

run kubectl cluster-info >/dev/null || { echo "错误: 集群不可达，检查 kubeconfig"; exit 1; }
log "集群可达"

# ---------- 阶段 1：删除前备份 ----------
backup_ns() {
    local ns="$1"
    local out="${BACKUP_DIR}/${ns}-$(date +%Y%m%d-%H%M%S).yaml"
    mkdir -p "${BACKUP_DIR}"
    log "备份 ns=${ns} 资源到 ${out}"
    if [[ "${DRY_RUN}" -ne 1 ]]; then
        kubectl get all,rollout,gateway,httproute,pvc,secret,sa,cm \
            -n "${ns}" -o yaml > "${out}" 2>/dev/null \
            || warn "备份 ${ns} 部分资源失败（可忽略）"
    fi
}

if [[ "${NO_BACKUP}" -ne 1 ]]; then
    backup_ns "${NAMESPACE}"
else
    log "--no-backup 已设，跳过备份"
fi

# ---------- 阶段 2：卸载平台 helm release ----------
uninstall_release() {
    local rel="$1" ns="$2"
    if helm status "${rel}" -n "${ns}" >/dev/null 2>&1; then
        log "卸载 release ${rel} (ns ${ns})"
        run helm uninstall "${rel}" -n "${ns}"
    else
        log "release ${rel} 在 ${ns} 不存在，跳过"
    fi
}

for rel in "${PLATFORM_RELEASES[@]}"; do
    uninstall_release "${rel}" "${NAMESPACE}"
done

# ---------- 阶段 3：删除网关与路由（释放 CCE ELB） ----------
# 数据面 Deployment（如 sdp-gateway）由 CCE envoy-gateway 插件按 Gateway 资源托管，
# 删除 Gateway 资源即触发插件回收，无需手动删 Deployment。
log "==> 删除网关 sdp-gateway 与 HTTPRoute（释放 ELB）"
run kubectl delete gateway sdp-gateway -n "${NAMESPACE}" --ignore-not-found
run kubectl delete httproute -n "${NAMESPACE}" --all --ignore-not-found

# ---------- 阶段 4：可选删除集群级 CRD ----------
if [[ "${DELETE_CRDS}" -eq 1 ]]; then
    log "==> 删除平台 CRD（级联删全部 CR）"
    for crd in pipelineruns.pipeline.sdp.io rollouts.pipeline.sdp.io taskruns.pipeline.sdp.io; do
        run kubectl delete crd "${crd}" --ignore-not-found
    done
else
    log "保留平台 CRD（如需删除加 --delete-crds）"
fi

# ---------- 阶段 5：可选删除 PVC / 命名空间 ----------
if [[ "${DELETE_NAMESPACE}" -eq 1 ]]; then
    log "==> 删除整个命名空间 ${NAMESPACE}（级联删除全部资源与 PVC，不可逆）"
    run kubectl delete ns "${NAMESPACE}" --ignore-not-found
else
    if [[ "${DELETE_PVC}" -eq 1 ]]; then
        log "==> 删除 ${NAMESPACE} 下 PVC（数据不可逆）"
        run kubectl delete pvc -n "${NAMESPACE}" --all --ignore-not-found
    else
        log "保留命名空间 ${NAMESPACE} 与其中 PVC（数据）。删除 PVC 加 --delete-pvc；删 ns 加 --delete-namespace"
    fi
fi

log "平台清理完成（可逆部分）。不可逆选项未开启时，命名空间与 PVC 仍保留。"
}

ops_main "$@"

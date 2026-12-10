#!/bin/bash
# 构建 software-distribution-platform-hub（复刻 old/go-devops build/go-devops/build.sh 打包结构）：
#   宿主机交叉编译 -> images/ 二进制 tar.gz -> 运行时镜像 + docker save
#   charts/ chart 源目录 -> 打 tgz；交付包命名规范见 docs 仓 shared/VERSIONING.md：
#   {短名}_{版本}_{架构}_{北京时间秒级时间戳}.tar.gz（如 hub_26.12.0_amd64_20261130164426.tar.gz）
# 用法: ./build.sh [version] [--amd64|--arm64]    默认 26.12.0 amd64（x86）
#       ./build.sh clean                          清理 output/
# 例:   ./build.sh 26.12.0 --arm64
set -e

PROJECT_ROOT=$(cd "$(dirname "$0")"/../..; pwd)
OUTPUTDIR="${PROJECT_ROOT}/output"
component=software-distribution-platform-hub
shortName=hub
# 交付包名时间戳：北京时间（UTC+8）秒级（docs 仓 shared/VERSIONING.md §2）
buildStamp=$(TZ=Asia/Shanghai date +%Y%m%d%H%M%S)

buildDate=$(TZ=Asia/Shanghai date +%FT%T%z)

function clean(){
    rm -rf "${OUTPUTDIR}"
    echo "${component} output cleaned."
}

# ----- 入参解析 -----
function usage(){
    cat <<EOF
用法: $(basename "${0}") [version] [--amd64|--arm64]
  version   SemVer 版本号，默认 26.12.0（兼容 v 前缀，进交付包名前剥掉）
  --amd64   构建 x86_64（amd64）交付包（默认）
  --arm64   构建 arm64 交付包
  clean     清理 output/
EOF
}

version=""
arch=amd64
if [ "${1:-}" = "clean" ]; then
    clean
    exit 0
fi
while [ $# -gt 0 ]; do
    case "$1" in
        --amd64|--x86) arch=amd64 ;;
        --arm64|--arm) arch=arm64 ;;
        -h|--help) usage; exit 0 ;;
        *) if [ -z "${version}" ]; then
               version="$1"
           else
               echo "ERROR: 多余的入参 '${1}'（用法: ./build.sh [version] [--amd64|--arm64]）" >&2
               exit 1
           fi ;;
    esac
    shift
done
version=${version:-"26.12.0"}

function prepare_go_mod(){
    export GO111MODULE=on
    # 用 SDP_GOPROXY 而非裸 GOPROXY：避免节点已 set 的坏 GOPROXY（proxy.golang.org 云上不可达）被沿用（T1）
    export GOPROXY="${SDP_GOPROXY:-https://goproxy.cn,direct}"
    export GONOSUMDB='*'
    export GOSUMDB=off
    export CGO_ENABLED=0
    # ----- 共享构建缓存（PERFORMANCE-100X P-7，三仓 build.sh 同型同步）-----
    # GOCACHE/GOMODCACHE 指向仓外稳定目录（可挂 PVC/NFS 供多构建节点共享）：
    # 命中缓存时冷构建退化为热构建（模块拉取 + 全量编译 → 增量链接）。
    # 缓存键含源码内容 hash，坏缓存表现为缓存失效重编，不会产出错误产物；
    # 显式 export SDP_GOCACHE_DIR="" / SDP_GOMODCACHE_DIR="" 恢复 Go 默认。
    GOCACHE_DIR="${SDP_GOCACHE_DIR:-${HOME}/.cache/sdp-build/go-build}"
    GOMODCACHE_DIR="${SDP_GOMODCACHE_DIR:-${HOME}/.cache/sdp-build/go-mod}"
    export GOCACHE="${GOCACHE_DIR}"
    export GOMODCACHE="${GOMODCACHE_DIR}"
    mkdir -p "${GOCACHE_DIR}" "${GOMODCACHE_DIR}"
}

function prepare_build_file(){
    # output/ 双语义：根目录 {短名}_{版本}_{架构}_{时间戳}.tar.gz = 不可变交付物
    # （累积保留，消费端按包指纹引用）；staging/charts/images = 本次构建工作区，
    # 开始即清——cp -rf 只覆盖不删除，带 buildStamp 的中间产物文件名每次不同，
    # 不清则无界累积，且上次中断的残留会让「本次构建是否产出」不可判读
    # （keycloak tar 清理无网络代价：镜像在本地 runtime store，save 前免拉）
    rm -rf "${OUTPUTDIR}/staging" "${OUTPUTDIR}/charts" "${OUTPUTDIR}/images"
    mkdir -p "${OUTPUTDIR}"
    cp -rf "${PROJECT_ROOT}/build/hub/charts" "${OUTPUTDIR}/"
    cp -rf "${PROJECT_ROOT}/build/hub/images" "${OUTPUTDIR}/"
}

# ----- 版本渲染（2026-09-21 新增）-----
# 背景：此前 build.sh 只把 version 用在 ldflags / 镜像 tag / 文件名三处，
#       chart 内 values.yaml 的 imageAddr 与 Chart.yaml 的 version 是硬编码 v0.0.1，
#       导致发 v0.0.2 的包、chart 里仍指向 v0.0.1 镜像（交付包与镜像 tag 脱节）。
# 现在：打包前把 version 渲染进 output/charts 的副本（不动仓内源文件）。

function sed_inplace(){
    # 不用 sed -i：BSD 与 GNU 的 -i 语义不同、本机可能混装
    # （实测：GNU sed 会把 -i 后的空串当脚本、把表达式当文件名而报错），
    # 统一走「临时文件 + 覆盖」，两种平台行为一致
    local expr="$1" file="$2"
    sed "${expr}" "${file}" > "${file}.tmp" && mv "${file}.tmp" "${file}"
}

# 读 build/hub/versions.yaml（三组件配套版本的事实源）并校验；导出 CONSOLE_VER / RUNNER_VER
function is_semver(){
    # 严格 SemVer 2.0.0（https://semver.org/lang/zh-CN/）：MAJOR.MINOR.PATCH[-PRERELEASE][+BUILD]
    # 允许 v 前缀（git tag 约定，不属于 SemVer 本体）。
    # 字面量一律用 [.] [+] 而非 \. \+，避免 BSD / GNU 的 ERE 转义差异。
    local out
    out=$(printf '%s\n' "$1" | sed -nE '/^v?(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)([.](0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*))?([+]([0-9a-zA-Z-]+([.][0-9a-zA-Z-]+)*))?$/p')
    [ -n "${out}" ]
}

function is_pkg_name(){
    # 交付包名规范（docs 仓 shared/VERSIONING.md §2）：
    # {短名}_{SemVer 版本}_{amd64|arm64}_{14 位北京时间秒级时间戳}.tar.gz
    # 字面量一律用 [.] 而非 \.，避免 BSD / GNU 的 ERE 转义差异
    local out
    out=$(printf '%s\n' "$1" | sed -nE '/^(hub|console|runner)_(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)_(amd64|arm64)_[0-9]{14}[.]tar[.]gz$/p')
    [ -n "${out}" ]
}

function resolve_pkg_identity(){
    # 版本身份 = SemVer 字符串；制品身份 = 完整交付包名（含架构与秒级时间戳）
    # v 前缀是 git tag 约定，进入制品包名前剥掉
    pkgVersion=${version#v}
    # 镜像 tag = 版本 + 构建时间戳（不可变 tag 契约）：同版本迭代重构建产出新 tag，
    # 引用唯一确定内容，节点 pullPolicy=IfNotPresent 天然安全（无需 Always 强拉）
    imageTag="${pkgVersion}.${buildStamp}"
    case "${arch}" in amd64|arm64) ;; *)
        echo "ERROR: 架构 '${arch}' 仅支持 amd64|arm64（用法: ./build.sh [version] [arch]）" >&2
        exit 1 ;;
    esac
    pkgName="${shortName}_${pkgVersion}_${arch}_${buildStamp}.tar.gz"
    if ! is_pkg_name "${pkgName}"; then
        echo "ERROR: 交付包名 '${pkgName}' 不符合命名规范（docs 仓 shared/VERSIONING.md §2）" >&2
        exit 1
    fi
    echo "== 交付包名: ${pkgName} =="
}

function has_semver_suffix(){
    # 是否带预发布（-x）或构建（+x）后缀
    case "$1" in
        *-*|*+*) return 0 ;;
        *)       return 1 ;;
    esac
}

function resolve_versions(){
    local vf="${PROJECT_ROOT}/build/hub/versions.yaml"
    if [ ! -f "${vf}" ]; then
        echo "ERROR: 缺少版本清单 ${vf}（package-versions 的事实源）" >&2
        exit 1
    fi
    CONSOLE_VER=$(sed -nE 's/^console:[[:space:]]*"?([^"[:space:]]+)"?[[:space:]]*$/\1/p' "${vf}" | head -1)
    RUNNER_VER=$(sed  -nE 's/^runner:[[:space:]]*"?([^"[:space:]]+)"?[[:space:]]*$/\1/p' "${vf}" | head -1)
    local hub_ver
    hub_ver=$(sed   -nE 's/^hub:[[:space:]]*"?([^"[:space:]]+)"?[[:space:]]*$/\1/p'      "${vf}" | head -1)
    if [ -z "${CONSOLE_VER}" ] || [ -z "${RUNNER_VER}" ]; then
        echo "ERROR: ${vf} 缺少 console / runner 版本（三个键都必须有值）" >&2
        exit 1
    fi

    # 版本号规范：三个清单值 + 本次 tag 都必须是合法 SemVer。
    # 非法值会被 render_chart_version 写进 Chart.yaml 的 version，helm lint / helm install 直接失败，
    # 故在此提前失败并给人话提示。带后缀（-r1）不致命，但语义与直觉相反，必须提示。
    local bad="" pair kn vv
    for pair in "console=${CONSOLE_VER}" "hub=${hub_ver}" "runner=${RUNNER_VER}" "tag=${version}"; do
        kn=${pair%%=*}
        vv=${pair#*=}
        if ! is_semver "${vv}"; then
            echo "ERROR: ${kn}='${vv}' 不是合法 SemVer（形如 v1.2.3 / v1.2.3-r1；参考 https://semver.org/lang/zh-CN/）" >&2
            bad=1
        elif has_semver_suffix "${vv}"; then
            echo "NOTE: ${kn}='${vv}' 带后缀 —— SemVer 规定 pre-release（-r1）优先级**低于**同号正式版（0.1.2-r1 < 0.1.2）；build metadata（+x）不参与优先级比较，且 Docker/OCI 镜像 tag **不允许 +**"
        fi
    done
    if [ -n "${bad}" ]; then
        exit 1
    fi

    if [ "${hub_ver}" != "${version}" ]; then
        echo "WARN: versions.yaml 里 hub=${hub_ver:-<空>}，本次构建 tag=${version}（以 tag 为准）"
    fi
    echo "== versions.yaml: console=${CONSOLE_VER} hub=${version} runner=${RUNNER_VER} =="
}

# 渲染 chart 副本：imageAddr 的 tag + Chart.yaml 的 version
function render_chart_version(){
    local chartdir="${OUTPUTDIR}/charts/${component}"
    local vf="${chartdir}/values.yaml"
    local cf="${chartdir}/Chart.yaml"
    local repo
    repo=$(sed -nE 's/^[[:space:]]*imageAddr:[[:space:]]*(.*):[^:]*[[:space:]]*$/\1/p' "${vf}" | head -1)
    if [ -z "${repo}" ]; then
        echo "ERROR: 未能在 ${vf} 解析 imageAddr 的仓库地址" >&2
        exit 1
    fi
    sed_inplace "s#^\([[:space:]]*imageAddr:[[:space:]]*\).*#\1${repo}:${imageTag}#" "${vf}"
    sed_inplace "s#^version: .*#version: ${version#v}#" "${cf}"
    echo "chart rendered: imageAddr=${repo}:${imageTag} chartVersion=${version#v}"
}

# hub 专有：把三组件配套版本写进 chart 的 packageVersions 段（供 CM package-versions 使用）
function render_package_versions(){
    local vf="${OUTPUTDIR}/charts/${component}/values.yaml"
    local tmp="${vf}.tmp"
    awk -v c="${CONSOLE_VER}" -v h="${version}" -v r="${RUNNER_VER}" '
        /^packageVersions:[[:space:]]*$/ { inblk=1; print; next }
        inblk && /^[[:space:]]+console:[[:space:]]/ { print "  console: " c; next }
        inblk && /^[[:space:]]+hub:[[:space:]]/     { print "  hub: " h;     next }
        inblk && /^[[:space:]]+runner:[[:space:]]/  { print "  runner: " r;  next }
        inblk && /^[^[:space:]]/ { inblk=0 }
        { print }
    ' "${vf}" > "${tmp}" && mv "${tmp}" "${vf}"
    echo "packageVersions rendered: console=${CONSOLE_VER} hub=${version} runner=${RUNNER_VER}"
}

function build_hub(){
    mkdir -p "${OUTPUTDIR}/staging"
    pushd "${PROJECT_ROOT}" > /dev/null
    echo "== go build (linux/${arch}) ${component} =="
    # -buildvcs=false：从 tar/artifact 展开的无 .git 源码构建时，Go 默认的 VCS 戳记
    # 会直接报错退出；版本信息由 ldflags 注入——buildVersion 同样取 imageTag（SemVer.stamp），
    # 与版本矩阵/镜像 tag 同一命名空间（runner 侧同型裁定）。
    GOOS=linux GOARCH=${arch} go build -buildvcs=false -trimpath \
        -ldflags "-s -w -X main.buildDate=${buildDate} -X main.buildVersion=${imageTag}" \
        -o "${OUTPUTDIR}/staging/${component}" ./cmd/hub
    popd > /dev/null
    if [ -f "${OUTPUTDIR}/staging/${component}" ]; then
        COPYFILE_DISABLE=1 tar --exclude '._*' --exclude '.DS_Store' -zcvf "${OUTPUTDIR}/images/${component}.tar.gz" -C "${OUTPUTDIR}/staging" "${component}"
        echo "${component} build successfully."
    else
        echo "${component} build failed."
        exit 1
    fi
}

# ---------- 容器运行时自感知分派（docker / containerd-nerdctl 双支持）----------
# k8s 1.24+ 默认 containerd、节点无 docker：构建与镜像操作按本地可用运行时分派。
# 默认 nerdctl（containerd 工具）；若环境存在 docker 命令则重赋为 docker；
# 否则保持 nerdctl；nerdctl 须已在环境中就绪，缺失直接报失败（不做自动安装）。
SDP_RUNTIME="${SDP_RUNTIME:-nerdctl}"

ensure_nerdctl() {
    # nerdctl 硬判断：环境中必须已安装 nerdctl + buildkitd，否则直接报失败。
    # （nerdctl build 依赖 buildkitd，nerdctl 不自带也不自动启动；离线节点请提前装好。）
    command -v nerdctl >/dev/null 2>&1 || {
        echo "ERROR: 当前环境无 docker，且未检测到 nerdctl，无法构建镜像。请先安装 nerdctl + buildkitd。" >&2
        exit 1
    }
    command -v buildkitd >/dev/null 2>&1 || {
        echo "ERROR: 检测到 nerdctl 但缺少 buildkitd（nerdctl build 必需），请先安装 buildkitd。" >&2
        exit 1
    }
    # --containerd-worker 为 string 型（buildkit v0.34+），必须显式赋值；裸旗标会吃掉后面的 --addr 导致 strconv.ParseBool 崩
    pgrep -x buildkitd >/dev/null 2>&1 || nohup buildkitd --containerd-worker=true --addr tcp://127.0.0.1:1234 >/var/log/buildkitd.log 2>&1 &
    export BUILDKIT_HOST=tcp://127.0.0.1:1234
}

resolve_runtime() {
    case "${SDP_RUNTIME}" in docker|nerdctl) ;; *) echo "ERROR: SDP_RUNTIME 仅支持 docker|nerdctl" >&2; exit 1 ;; esac
    if command -v docker >/dev/null 2>&1; then SDP_RUNTIME=docker; return 0; fi
    ensure_nerdctl
    nerdctl info >/dev/null 2>&1 || { echo "ERROR: containerd/nerdctl 不可达" >&2; exit 1; }
}

sdp_build() { local ctx="$1" img="$2"; shift 2
    case "${SDP_RUNTIME}" in
        docker)  docker  build  "$@" -t "$img" "$ctx" ;;
        nerdctl) nerdctl build  "$@" -t "$img" "$ctx" ;;
    esac; }
sdp_save() {
    # nerdctl 2.x 的 save 默认输出 docker 归档格式（无 --format 旗标），直接 save
    if [ -n "${2:-}" ]; then
        case "${SDP_RUNTIME}" in
            docker)  docker  save -o "$2" "$1" ;;
            nerdctl) nerdctl save -o "$2" "$1" ;;
        esac
    else
        case "${SDP_RUNTIME}" in
            docker)  docker  save "$1" ;;
            nerdctl) nerdctl save "$1" ;;
        esac
    fi; }
sdp_inspect() { case "${SDP_RUNTIME}" in docker) docker image inspect "$1" ;; nerdctl) nerdctl image inspect "$1" ;; esac; }
sdp_pull() { case "${SDP_RUNTIME}" in docker) docker pull "$1" ;; nerdctl) nerdctl pull "$1" ;; esac; }
sdp_tag() { case "${SDP_RUNTIME}" in docker) docker tag "$1" "$2" ;; nerdctl) nerdctl tag "$1" "$2" ;; esac; }
sdp_push() { case "${SDP_RUNTIME}" in docker) docker push "$1" ;; nerdctl) nerdctl push "$1" ;; esac; }
sdp_run() { case "${SDP_RUNTIME}" in docker) docker run "$@" ;; nerdctl) nerdctl run "$@" ;; esac; }
sdp_commit() { case "${SDP_RUNTIME}" in docker) docker commit "$@" ;; nerdctl) nerdctl commit "$@" ;; esac; }
sdp_rm() { case "${SDP_RUNTIME}" in docker) docker rm -f "$@" ;; nerdctl) nerdctl rm -f "$@" ;; esac; }
sdp_login() { case "${SDP_RUNTIME}" in docker) docker login "$@" ;; nerdctl) nerdctl login "$@" ;; esac; }

# ---------- keycloak 运行时镜像随包备货 ----------
# keycloak 是 chart vendor 子 chart（codecentric/keycloakx）的运行时依赖，不在本组件
# Dockerfile 构建链上：部署节点若无可达 registry，keycloak pod 直接 ImagePullBackOff
# （此前云上部署缺 keycloak 即此因）。落盘 tar 的 tag 固定为子 chart 默认引用，
# 使 keycloak pod（pullPolicy=IfNotPresent + 节点缓存）在离线/内网环境直接命中；
# 拉取源默认即该引用，registry 不可达环境经 SDP_KEYCLOAK_IMAGE 指向可达镜像源
# （如 SWR mirror），拉取后 re-tag 回 chart 默认引用再落盘。
# repo/tag 单一真源 = vendor 子 chart values.yaml 的 image 块，不在脚本里写死。
SDP_KEYCLOAK_IMAGE="${SDP_KEYCLOAK_IMAGE:-}"
KEYCLOAK_SUBCHART_VALUES="${PROJECT_ROOT}/build/hub/charts/${component}/charts/keycloak/values.yaml"

function resolve_keycloak_ref(){
    local repo tag
    repo=$(sed -nE 's/^[[:space:]]*repository:[[:space:]]*([^"[:space:]]+)[[:space:]]*$/\1/p' "${KEYCLOAK_SUBCHART_VALUES}" | head -1)
    tag=$(sed -nE 's/^[[:space:]]*tag:[[:space:]]*"?([^"[:space:]]+)"?[[:space:]]*$/\1/p' "${KEYCLOAK_SUBCHART_VALUES}" | head -1)
    if [ -z "${repo}" ] || [ -z "${tag}" ]; then
        echo "ERROR: 未能从 ${KEYCLOAK_SUBCHART_VALUES} 解析 keycloak image repository/tag" >&2
        exit 1
    fi
    KEYCLOAK_REF="${repo}:${tag}"
    KEYCLOAK_TAG="${tag}"
}

function pull_keycloak_image(){
    resolve_keycloak_ref
    echo "== stock keycloak image: ${KEYCLOAK_REF} (pull src: ${SDP_KEYCLOAK_IMAGE:-<chart default>} ) =="
    # 本地已有即免拉（pull 会无视本地缓存强制连 registry，离线/抖动环境误伤）
    if sdp_inspect "${KEYCLOAK_REF}" > /dev/null 2>&1; then
        echo "keycloak image already present locally, skip pull."
    elif [ -n "${SDP_KEYCLOAK_IMAGE}" ]; then
        sdp_pull "${SDP_KEYCLOAK_IMAGE}"
        sdp_tag "${SDP_KEYCLOAK_IMAGE}" "${KEYCLOAK_REF}"
    else
        sdp_pull "${KEYCLOAK_REF}"
    fi
    sdp_save "${KEYCLOAK_REF}" "${OUTPUTDIR}/images/keycloak-${KEYCLOAK_TAG}.tar"
    if [ -f "${OUTPUTDIR}/images/keycloak-${KEYCLOAK_TAG}.tar" ]; then
        echo "keycloak image stock successfully."
    else
        echo "keycloak image stock failed."
        exit 1
    fi
}

# ---------- agentops 运行时镜像随包备货 ----------
# agent ops 执行体（runner 仓 internal/agentops）的默认镜像：exec Job 跑 busybox、
# 自升级 Job 跑 kubectl。与 keycloak 同理不在本组件 Dockerfile 构建链上：部署
# registry 缺镜像时 exec op 直接 ImagePullBackOff（2026-12-10 claim 轨 E2E 实测
# 即此因）。tar 按 repo 真实路径落盘 images/sdp/<name>-<tag>.tar（文件名 = 目标
# 引用的 repo/tag 同源），部署用例 ensure_bundle_images 按文件名解析备货。
# 真源 = runner 仓 internal/agentops/handler.go DefaultImage / DefaultKubectlImage，
# 换 tag/换源时两处同步（此处默认值 + runner 常量）。
# busybox（exec 核心路径）：拉取链 = SWR 受控镜像源 → 公网 registry → 节点
# k8s.io ns 缓存，全链失败即构建失败（fail-closed，同 keycloak 先例）。SWR 为
# 链上一源而非必配主源——未 mirror 时自动落到公网；受限网络经
# SDP_AGENT_BUSYBOX_IMAGE 覆盖整条链（空格分隔多源）。
# kubectl（自升级 Job）：无第三方镜像拉取——本构建节点对组织命名空间镜像无
# 可达源（SWR docker.io 加速器仅命中 library/*，组织镜像 400；registry.k8s.io
# 不可达），与 runner build.sh 同裁定退役 bitnamilegacy/kubectl 类第三方镜像，
# 改 vendored 二进制本地构建：FROM busybox + COPY kubectl。二进制三档解析
# （显式路径 → 节点本地版本化缓存 → 下载落缓存）与 runner 共用同一缓存目录
# 与文件名约定，构建零外网依赖。
SDP_AGENT_BUSYBOX_IMAGE="${SDP_AGENT_BUSYBOX_IMAGE:-swr.cn-north-4.myhuaweicloud.com/sdp-2026/busybox:1.36 docker.io/library/busybox:1.36}"
AGENTOPS_BUSYBOX_REF="harbor.sdpworkflow.com/sdp/busybox:1.36"
AGENTOPS_KUBECTL_REF="harbor.sdpworkflow.com/sdp/kubectl:1.30"
SDP_KUBECTL_VERSION="${SDP_KUBECTL_VERSION:-v1.30.3}"
SDP_TOOL_BIN_CACHE="${SDP_TOOL_BIN_CACHE:-${HOME}/.cache/sdp-build/tool-bin}"

function stock_agentop_image(){
    local required="$1" ref="$2" srcs="$3" tarpath="$4"
    echo "== stock agentops image: ${ref} (pull srcs: ${srcs}) =="
    if [ -f "${tarpath}" ]; then
        echo "  tar already present, skip."
        return 0
    fi
    if ! sdp_inspect "${ref}" > /dev/null 2>&1; then
        # 引用不在本地：按链序逐源拉取（SWR → 公网）；全链失败再兜底 k8s.io
        # ns 缓存（k8s 节点此前拉过的镜像在 containerd k8s.io namespace，
        # 外网全不可达时零外网补货）。
        local src pulled=""
        for src in ${srcs}; do
            if sdp_pull "${src}" 2>/dev/null; then
                sdp_tag "${src}" "${ref}"
                pulled="yes"
                break
            fi
            echo "  pull ${src} failed, try next source"
        done
        if [ "${pulled}" != "yes" ] && [ "${SDP_RUNTIME}" = "nerdctl" ] && nerdctl -n k8s.io image inspect "${ref}" > /dev/null 2>&1; then
            nerdctl -n k8s.io image save -o "${tarpath}" "${ref}"
            echo "  stocked from k8s.io cache: ${tarpath}"
            return 0
        fi
        if ! sdp_inspect "${ref}" > /dev/null 2>&1; then
            if [ "${required}" = "yes" ]; then
                echo "agentops image stock failed: ${ref} unavailable (srcs: ${srcs}, no k8s.io cache)" >&2
                exit 1
            fi
            echo "  WARN: ${ref} not stocked, continuing." >&2
            return 0
        fi
    fi
    mkdir -p "$(dirname "${tarpath}")"
    sdp_save "${ref}" "${tarpath}"
    if [ -f "${tarpath}" ]; then
        echo "  stocked: ${tarpath}"
    else
        echo "  stock failed: ${tarpath} missing"
        [ "${required}" = "yes" ] && exit 1
    fi
}

# vendored kubectl 二进制三档解析（与 runner build.sh vendor_tool_bin 同机制、
# 同缓存目录与文件名约定）：显式指定 SDP_KUBECTL_BIN → 节点缓存
# kubectl-<ver>-<arch> → dl.k8s.io 下载落缓存。缓存有效性 = 非空（-s），
# 半截/空文件一律清出缓存位重下。
function vendor_kubectl_bin(){
    local dest="$1" arch="$2"
    local cache_file="${SDP_TOOL_BIN_CACHE}/kubectl-${SDP_KUBECTL_VERSION}-${arch}"
    mkdir -p "$(dirname "${dest}")" "${SDP_TOOL_BIN_CACHE}"
    local explicit="${SDP_KUBECTL_BIN:-}"
    if [ -n "${explicit}" ] && [ -s "${explicit}" ]; then
        cp "${explicit}" "${dest}"
        echo "== vendored kubectl from ${explicit} =="
        return 0
    fi
    if [ -s "${cache_file}" ]; then
        cp "${cache_file}" "${dest}"
        echo "== vendored kubectl from cache (${cache_file}) =="
        return 0
    fi
    rm -f "${cache_file}"
    echo "== fetching kubectl ${SDP_KUBECTL_VERSION} linux/${arch} into cache (${cache_file}) ==" >&2
    local tmp="${cache_file}.part"
    curl -fSLo "${tmp}" \
        "${SDP_KUBECTL_BASE_URL:-https://dl.k8s.io}/release/${SDP_KUBECTL_VERSION}/bin/linux/${arch}/kubectl" \
        || { rm -f "${tmp}"; echo "ERROR: kubectl ${SDP_KUBECTL_VERSION} 下载失败（受限网络请设 SDP_KUBECTL_BIN 或预置 ${cache_file}）" >&2; exit 1; }
    if [ ! -s "${tmp}" ]; then
        rm -f "${tmp}"
        echo "ERROR: kubectl 下载产物为空，拒绝入缓存" >&2
        exit 1
    fi
    mv "${tmp}" "${cache_file}"
    chmod +x "${cache_file}"
    cp "${cache_file}" "${dest}"
}

# kubectl 镜像本地构建（vendored，零 registry 访问）：本地已有目标引用时直接
# save；否则以本地 busybox 为基座，run + cp + commit 纯本地组合出 kubectl 镜像
# 再 save。不走 buildkit —— buildkit 对 FROM 引用一律向 registry 解析元数据，
# harbor 自签证书会直接失败且不回退本地镜像。
function build_agentop_kubectl_image(){
    local tarpath="$1"
    echo "== build agentops kubectl image: ${AGENTOPS_KUBECTL_REF} (vendored binary, local compose) =="
    if [ -f "${tarpath}" ]; then
        echo "  tar already present, skip."
        return 0
    fi
    if ! sdp_inspect "${AGENTOPS_KUBECTL_REF}" > /dev/null 2>&1; then
        if ! sdp_inspect "${AGENTOPS_BUSYBOX_REF}" > /dev/null 2>&1; then
            echo "agentops kubectl image build failed: base image ${AGENTOPS_BUSYBOX_REF} not present (busybox stocking must run first)" >&2
            exit 1
        fi
        local ctx
        ctx="$(mktemp -d)"
        mkdir -p "${ctx}/.bin"
        vendor_kubectl_bin "${ctx}/.bin/kubectl" "${arch}"
        local cid="sdp-kubectl-build-$$"
        # --net=none：组合容器不需要网络，且本节点 CNI bridge 插件缺位
        # （镜像历来走 buildkit 构建，本地从未 run 过）；kubectl 二进制经只读
        # 卷挂载进容器，容器内 cp 落 rw 层，commit 即成目标镜像。
        sdp_run --net=none --name "${cid}" -v "${ctx}:/mnt:ro" "${AGENTOPS_BUSYBOX_REF}" \
            sh -c "mkdir -p /usr/local/bin && cp /mnt/.bin/kubectl /usr/local/bin/kubectl && chmod +x /usr/local/bin/kubectl"
        sdp_commit "${cid}" "${AGENTOPS_KUBECTL_REF}"
        sdp_rm "${cid}"
        rm -rf "${ctx}"
        if ! sdp_inspect "${AGENTOPS_KUBECTL_REF}" > /dev/null 2>&1; then
            echo "agentops kubectl image build failed: ${AGENTOPS_KUBECTL_REF} unavailable after compose" >&2
            exit 1
        fi
    fi
    mkdir -p "$(dirname "${tarpath}")"
    sdp_save "${AGENTOPS_KUBECTL_REF}" "${tarpath}"
    if [ -f "${tarpath}" ]; then
        echo "  stocked: ${tarpath}"
    else
        echo "  stock failed: ${tarpath} missing"
        exit 1
    fi
}

resolve_runtime; echo "== container runtime: ${SDP_RUNTIME} =="

function build_hub_docker_image(){
    pushd "${OUTPUTDIR}/images" > /dev/null
    echo "== build ${component}:${imageTag} (linux/${arch}, runtime=${SDP_RUNTIME}) =="
    sdp_build . "${component}:${imageTag}" --platform "linux/${arch}"
    sdp_save "${component}:${imageTag}" "${OUTPUTDIR}/images/${component}-${imageTag}.tar"
    if [ -f "${OUTPUTDIR}/images/${component}-${imageTag}.tar" ]; then
        echo "${component} build image successfully."
    else
        echo "${component} build image failed."
        exit 1
    fi
    popd > /dev/null
}

function charts_pack(){
    pushd "${OUTPUTDIR}/charts" > /dev/null
    COPYFILE_DISABLE=1 tar --exclude '._*' --exclude '.DS_Store' -zcvf "${component}-${version}.tgz" "${component}"
    if [ -f "${component}-${version}.tgz" ]; then
        echo "${component} charts pack successfully."
    else
        echo "${component} charts pack failed."
        exit 1
    fi
    popd > /dev/null
}

function pack(){
    pushd "${OUTPUTDIR}" > /dev/null
    # 交付包名规范见 docs 仓 shared/VERSIONING.md；构建入口已由 resolve_pkg_identity 校验生成
    COPYFILE_DISABLE=1 tar --exclude '._*' --exclude '.DS_Store' -zcvf "${pkgName}" charts images
    if [ -f "${pkgName}" ]; then
        echo "${component} pack successfully: ${pkgName}"
    else
        echo "${component} pack failed."
        exit 1
    fi
    popd > /dev/null
}

prepare_go_mod
prepare_build_file
resolve_pkg_identity
resolve_versions
render_chart_version
render_package_versions
build_hub
build_hub_docker_image
pull_keycloak_image
stock_agentop_image yes "${AGENTOPS_BUSYBOX_REF}" "${SDP_AGENT_BUSYBOX_IMAGE}" "${OUTPUTDIR}/images/sdp/busybox-1.36.tar"
build_agentop_kubectl_image "${OUTPUTDIR}/images/sdp/kubectl-1.30.tar"
charts_pack
pack

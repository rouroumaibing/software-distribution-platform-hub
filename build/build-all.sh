#!/bin/bash
# 串行编排本仓两个镜像的构建：执行镜像（build/runner）→ hub（build/hub）。
# 为什么要串行：两个 build.sh 共用仓根 output/，任一 build.sh 启动时会清掉
# output/{staging,charts,images} 工作区；并行时后启动者会破坏先启动者的中间产物。
# 本脚本把「先 runner 后 hub」的顺序固化，避免靠人记忆。
# console 属于另一个仓（output/ 独立），不在本脚本范围。
# 只做构建：gofmt / go test / swagger-sync 等 gate 由构建前按需手动执行。
# 用法: ./build-all.sh [version] [--amd64|--arm64]    参数透传给两个 build.sh
#       ./build-all.sh clean                          依次调用两个 build.sh clean
# 例:   ./build-all.sh 26.12.0 --arm64
set -e

BUILD_ROOT=$(cd "$(dirname "$0")"; pwd)
# 顺序即构建顺序：runner 在前（无 chart 段、产物较少），hub 在后
COMPONENTS="runner hub"

function usage(){
    cat <<EOF
用法: $(basename "${0}") [version] [--amd64|--arm64]
  version   SemVer 版本号，透传给 build/runner/build.sh 与 build/hub/build.sh
  --amd64   构建 x86_64（默认）
  --arm64   构建 arm64
  clean     清理 output/
EOF
}

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
    usage
    exit 0
fi

# clean 是 build.sh 的子命令（整个 output/ 一起删），只需调用一次
if [ "${1:-}" = "clean" ]; then
    bash "${BUILD_ROOT}/hub/build.sh" clean
    exit 0
fi

for comp in ${COMPONENTS}; do
    script="${BUILD_ROOT}/${comp}/build.sh"
    if [ ! -x "${script}" ]; then
        echo "ERROR: 构建脚本不存在或不可执行: ${script}" >&2
        exit 1
    fi
    echo "===== [build-all] ${comp}: ${script} $* ====="
    bash "${script}" "$@"
    echo "===== [build-all] ${comp} done ====="
done

echo "===== [build-all] all done ====="
# 列出本次产出的交付包（output/ 根目录的不可变交付物，累积保留）
ls -1t "${BUILD_ROOT}/../output"/runner_*.tar.gz 2>/dev/null | head -n 1 || true
ls -1t "${BUILD_ROOT}/../output"/hub_*.tar.gz 2>/dev/null | head -n 1 || true

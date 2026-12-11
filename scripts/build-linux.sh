#!/usr/bin/env bash
# 构建 Linux 版 pwnbox（Wails app + 对应架构的 runtime）。
#
# 用法：
#   scripts/build-linux.sh 0.1.3 --arch amd64
#   scripts/build-linux.sh 0.1.3 --arch arm64
#   scripts/build-linux.sh 0.1.3 --arch amd64 --dry-run
#   scripts/build-linux.sh 0.1.3 --arch arm64 --runtime-only
#
# Linux app 使用 CGO/Wails 原生构建；amd64/arm64 目标应在对应架构的 Linux
# 构建机上执行。runtime 是纯 Go，可用 --runtime-only 交叉编译另一种架构。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

usage() {
  cat <<'EOF'
用法：scripts/build-linux.sh VERSION [选项]

选项：
  --arch ARCH       目标架构：amd64 或 arm64（默认使用 GOARCH 或 host 架构）
  --target-os OS    目标 OS，仅接受 linux
  --runtime-only    只编 runtime；允许 host 与 target 架构不同
  --dry-run         只打印 Python/Go/Wails 命令，不检查工具、不写产物
  -h, --help        显示帮助

示例：
  scripts/build-linux.sh 0.1.3 --arch amd64
  scripts/build-linux.sh 0.1.3 --arch arm64
  scripts/build-linux.sh 0.1.3 --arch amd64 --dry-run
EOF
}

fail() {
  echo "错误：$*" >&2
  exit 1
}

VERSION=""
ARCH=""
RUNTIME_ONLY=0
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --runtime-only)
      RUNTIME_ONLY=1
      shift
      ;;
    --arch|--target-arch)
      [[ $# -ge 2 ]] || fail "$1 需要 amd64 或 arm64"
      ARCH="$2"
      shift 2
      ;;
    --arch=*|--target-arch=*)
      ARCH="${1#*=}"
      shift
      ;;
    --target-os)
      [[ $# -ge 2 && "$2" == linux ]] || fail "--target-os 只能是 linux"
      shift 2
      ;;
    --target-os=*)
      [[ "${1#*=}" == linux ]] || fail "--target-os 只能是 linux"
      shift
      ;;
    --version)
      [[ $# -ge 2 ]] || fail "--version 需要版本号"
      VERSION="$2"
      shift 2
      ;;
    --version=*)
      VERSION="${1#*=}"
      shift
      ;;
    --)
      shift
      while [[ $# -gt 0 ]]; do
        [[ -z "$VERSION" ]] || fail "只能提供一个版本号"
        VERSION="$1"
        shift
      done
      ;;
    -*)
      fail "未知选项：$1（用 --help 查看用法）"
      ;;
    *)
      [[ -z "$VERSION" ]] || fail "只能提供一个版本号"
      VERSION="$1"
      shift
      ;;
  esac
done

[[ -n "$VERSION" ]] || { usage >&2; fail "缺少版本号"; }

case "$(uname -s)" in
  Linux) HOST_OS=linux ;;
  Darwin) HOST_OS=darwin ;;
  MINGW*|MSYS*|CYGWIN*) HOST_OS=windows ;;
  *) fail "不支持的 host OS：$(uname -s)" ;;
esac

case "$(uname -m)" in
  x86_64|amd64|x64) HOST_ARCH=amd64 ;;
  arm64|aarch64) HOST_ARCH=arm64 ;;
  *) fail "不支持的 host arch：$(uname -m)（仅支持 amd64/arm64）" ;;
esac

if [[ -n "${GOOS:-}" && "$GOOS" != linux ]]; then
  fail "GOOS 必须为 linux（当前 GOOS=$GOOS）"
fi
if [[ -z "$ARCH" ]]; then
  ARCH="${GOARCH:-$HOST_ARCH}"
fi
case "$ARCH" in
  amd64|x86_64|x64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *) fail "不支持的 target arch：$ARCH（仅支持 amd64/arm64）" ;;
esac

if [[ "$DRY_RUN" -eq 0 && "$HOST_OS" != linux ]]; then
  fail "Linux app 需要 Linux host；当前为 $HOST_OS/$HOST_ARCH。可先用 --dry-run 检查命令"
fi
if [[ "$DRY_RUN" -eq 0 && "$RUNTIME_ONLY" -eq 0 && "$HOST_ARCH" != "$ARCH" ]]; then
  fail "Wails app 是 CGO 原生构建，host=$HOST_OS/$HOST_ARCH 与 target=linux/$ARCH 不同；请换对应 Linux host，或使用 --runtime-only"
fi

PYTHON_BIN="${PYTHON:-python3}"
command -v "$PYTHON_BIN" >/dev/null 2>&1 || fail "找不到 Python 3：$PYTHON_BIN"
PYTHON_ARGS=(
  scripts/build.py
  runtime
  --host-os "$HOST_OS"
  --host-arch "$HOST_ARCH"
  --target-os linux
  --target-arch "$ARCH"
)
if [[ "$DRY_RUN" -eq 1 ]]; then
  PYTHON_ARGS+=(--dry-run)
fi

echo "==> Linux runtime ($ARCH)"
"$PYTHON_BIN" "${PYTHON_ARGS[@]}"

if [[ "$RUNTIME_ONLY" -eq 1 ]]; then
  echo "完成：out/stage/runtime_linux_${ARCH}"
  exit 0
fi

APP_ARGS=(
  scripts/build.py
  app
  --version "$VERSION"
  --host-os "$HOST_OS"
  --host-arch "$HOST_ARCH"
  --target-os linux
  --target-arch "$ARCH"
)
if [[ "$DRY_RUN" -eq 1 ]]; then
  APP_ARGS+=(--dry-run)
fi

echo "==> Linux app ($ARCH, WebKitGTK 4.1)"
"$PYTHON_BIN" "${APP_ARGS[@]}"
echo "完成：out/stage/pwnbox_linux_${ARCH} 与 out/stage/runtime_linux_${ARCH}"

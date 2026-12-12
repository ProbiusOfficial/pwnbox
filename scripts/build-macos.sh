#!/usr/bin/env bash
# 构建 macOS 版 pwnbox（.app + 同架构 runtime）。
#
# 依赖：go.mod 指定的 Go toolchain / Wails CLI、Xcode Command Line Tools。
#   Wails 版本由 app/go.mod 派生，可用 python3 scripts/toolchain.py wails-version 查看。
#
# 用法：scripts/build-macos.sh [版本号]
#   GOARCH=amd64 scripts/build-macos.sh 0.1.2
#   PWNBOX_QEMU_PAYLOAD_DIR=out/qemu PWNBOX_ASSETS_PAYLOAD_DIR=out/assets scripts/build-macos.sh 0.1.2
#   CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)" scripts/build-macos.sh 0.1.2
set -euo pipefail
shopt -s nullglob

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$ROOT"

usage() {
  cat <<'EOF'
用法：scripts/build-macos.sh [版本号]

版本号接受 1～3 段数字，可有 v/V 前缀以及 SemVer 风格的 -预发布 / +构建后缀；
缺省的 minor/patch 段按 0 写入 Info.plist。默认版本为 0.1.2-dev。

环境变量：
  GOARCH=arm64|amd64                 目标架构（默认宿主机架构）
  PWNBOX_MACOS_OUTPUT_DIR=目录       架构化 .app 的输出/暂存目录
  PWNBOX_OUT=目录                    未设专用目录时使用其 stage/ 子目录
  WAILS_BIN=路径                     Wails CLI（默认 wails，版本须匹配 app/go.mod）
  CODESIGN_IDENTITY=-               签名身份，- 表示 ad-hoc（默认）
  CODESIGN_ENTITLEMENTS=文件         可选，主程序/app 的 entitlements
  CODESIGN_RUNTIME_ENTITLEMENTS=文件 可选，runtime 的 entitlements
  PWNBOX_QEMU_PAYLOAD_DIR=目录       可选，stage-qemu.py 输出根（直接含 bin/lib/share）
  PWNBOX_ASSETS_PAYLOAD_DIR=目录     可选，直接含 amd64 boot pair 和唯一 *.oci.tar 的根

两个 PWNBOX_*_PAYLOAD_DIR 必须同时提供；提供后构建 full .app，均不提供时保持 thin 构建。
full 的 LSMinimumSystemVersion 取 macOS 13.0 与 QEMU Mach-O 最大最低系统版本中的较高者。

默认输出：
  app/build/bin/pwnbox-arm64.app 或 app/build/bin/pwnbox-amd64.app
  app/build/bin/pwnbox.app 是指向最近一次默认构建的兼容入口。
EOF
}

die() {
  printf '错误：%s\n' "$*" >&2
  exit 1
}

normalize_version_part() {
  local value="$1"
  while [[ ${#value} -gt 1 && ${value:0:1} == "0" ]]; do
    value="${value:1}"
  done
  printf '%s\n' "$value"
}

assert_thin_macho() {
  local path="$1"
  local expected="$2"
  local label="$3"
  local actual
  local expected_macho

  if [[ ! -f "$path" ]]; then
    die "$label 不存在：$path"
  fi
  if ! actual="$("$LIPO" -archs "$path" 2>/dev/null)"; then
    die "$label 不是可识别的 Mach-O：$path"
  fi
  case "$expected" in
    arm64) expected_macho=arm64 ;;
    amd64) expected_macho=x86_64 ;;
    *) die "内部错误：未知目标架构 $expected" ;;
  esac
  if [[ "$actual" != "$expected_macho" ]]; then
    die "$label 架构不匹配：期望 ${expected_macho}，实际 ${actual}（${path}）"
  fi
}

assert_macos_13() {
  local path="$1"
  local label="$2"
  local build_info
  build_info="$("$VTOOL" -show-build "$path" 2>/dev/null)" || die "$label 缺少 Mach-O build version"
  grep -Eq '(^|[[:space:]])(minos|version)[[:space:]]+13\.0([[:space:]]|$)' <<<"$build_info" \
    || die "$label 最低系统版本不是 macOS 13.0"
}

normalize_macos_system_version() {
  local value="$1"
  local major
  local minor
  local patch

  if [[ ! "$value" =~ ^([0-9]+)(\.([0-9]+))?(\.([0-9]+))?$ ]]; then
    return 1
  fi
  major="$(normalize_version_part "${BASH_REMATCH[1]}")"
  minor="$(normalize_version_part "${BASH_REMATCH[3]:-0}")"
  patch="$(normalize_version_part "${BASH_REMATCH[5]:-0}")"
  printf '%s.%s.%s\n' "$major" "$minor" "$patch"
}

macos_system_version_is_greater() {
  local left
  local right
  local left_major
  local left_minor
  local left_patch
  local right_major
  local right_minor
  local right_patch

  left="$(normalize_macos_system_version "$1")" || return 1
  right="$(normalize_macos_system_version "$2")" || return 1
  IFS=. read -r left_major left_minor left_patch <<<"$left"
  IFS=. read -r right_major right_minor right_patch <<<"$right"

  if (( left_major > right_major )); then
    return 0
  elif (( left_major < right_major )); then
    return 1
  fi
  if (( left_major == right_major && left_minor > right_minor )); then
    return 0
  elif (( left_major == right_major && left_minor < right_minor )); then
    return 1
  fi
  (( left_patch > right_patch ))
}

is_macho() {
  local path="$1"
  "$LIPO" -archs "$path" >/dev/null 2>&1
}

macho_min_system_version() {
  local path="$1"
  local build_info
  local key
  local value
  local candidate
  local normalized
  local maximum=""
  local old_version_command=0

  build_info="$("$VTOOL" -show-build "$path" 2>/dev/null)" || return 1
  while read -r key value _; do
    candidate=""
    case "$key" in
      cmd)
        old_version_command=0
        if [[ "$value" == "LC_VERSION_MIN_MACOSX" ]]; then
          old_version_command=1
        fi
        ;;
      minos)
        candidate="$value"
        ;;
      version)
        if [[ "$old_version_command" -eq 1 ]]; then
          candidate="$value"
          old_version_command=0
        fi
        ;;
    esac
    if [[ -z "$candidate" ]]; then
      continue
    fi
    normalized="$(normalize_macos_system_version "$candidate")" || return 1
    if [[ -z "$maximum" ]] || macos_system_version_is_greater "$normalized" "$maximum"; then
      maximum="$normalized"
    fi
  done <<<"$build_info"

  [[ -n "$maximum" ]] || return 1
  printf '%s\n' "$maximum"
}

derive_full_min_system_version() {
  local qemu_root="$1"
  local subtree
  local path
  local version
  local maximum="13.0.0"
  local qemu_system_seen=0
  local qemu_img_seen=0

  for subtree in bin lib plugins; do
    [[ -d "$qemu_root/$subtree" ]] || continue
    while IFS= read -r -d '' path; do
      if ! is_macho "$path"; then
        continue
      fi
      if ! version="$(macho_min_system_version "$path")"; then
        if [[ "$path" == "$qemu_root/bin/qemu-system-x86_64" ||
          "$path" == "$qemu_root/bin/qemu-img" ]]; then
          die "QEMU 关键二进制缺少可解析的 Mach-O 最低系统版本：$path"
        fi
        continue
      fi
      if [[ "$path" == "$qemu_root/bin/qemu-system-x86_64" ]]; then
        qemu_system_seen=1
      elif [[ "$path" == "$qemu_root/bin/qemu-img" ]]; then
        qemu_img_seen=1
      fi
      if macos_system_version_is_greater "$version" "$maximum"; then
        maximum="$version"
      fi
    done < <(/usr/bin/find -s "$qemu_root/$subtree" -type f -print0)
  done

  if [[ "$qemu_system_seen" -ne 1 || "$qemu_img_seen" -ne 1 ]]; then
    die "QEMU 关键二进制必须是具有可解析最低系统版本的 Mach-O"
  fi
  printf '%s\n' "$maximum"
}

assert_macho_min_system_at_most() {
  local path="$1"
  local maximum="$2"
  local label="$3"
  local actual

  actual="$(macho_min_system_version "$path")" || die "$label 缺少可解析的 Mach-O 最低系统版本：$path"
  if macos_system_version_is_greater "$actual" "$maximum"; then
    die "$label 最低系统版本高于 Info.plist：${actual} > ${maximum}"
  fi
}

assert_plist_version() {
  local plist="$1"
  local short_version
  local build_version

  if ! short_version="$("$PLISTBUDDY" -c 'Print :CFBundleShortVersionString' "$plist" 2>/dev/null)" ||
    ! build_version="$("$PLISTBUDDY" -c 'Print :CFBundleVersion' "$plist" 2>/dev/null)"; then
    die "Info.plist 缺少版本字段：${plist}"
  fi
  if [[ "$short_version" != "$BUNDLE_VERSION" || "$build_version" != "$BUNDLE_VERSION" ]]; then
    die "Info.plist 版本校验失败：期望 ${BUNDLE_VERSION}，实际 ${short_version}/${build_version}"
  fi
}

assert_plist_min_system_version() {
  local plist="$1"
  local expected="$2"
  local actual

  actual="$("$PLISTBUDDY" -c 'Print :LSMinimumSystemVersion' "$plist" 2>/dev/null)" \
    || die "Info.plist 缺少 LSMinimumSystemVersion：$plist"
  [[ "$actual" == "$expected" ]] \
    || die "Info.plist 最低系统版本校验失败：期望 ${expected}，实际 ${actual}"
}

resolve_file() {
  local path="$1"
  if [[ "$path" = /* ]]; then
    printf '%s\n' "$path"
  else
    printf '%s\n' "$ROOT/$path"
  fi
}

resolve_payload_dir() {
  local path="$1"
  local label="$2"
  local resolved

  path="$(resolve_file "$path")"
  [[ -d "$path" ]] || die "$label 不存在或不是目录：$path"
  resolved="$(cd "$path" 2>/dev/null && pwd -P)" || die "无法解析 $label：$path"
  printf '%s\n' "$resolved"
}

validate_full_payloads() {
  local qemu_root="$1"
  local assets_root="$2"

  "$PYTHON_BIN" - "$qemu_root" "$assets_root" <<'PY'
import os
import re
import stat
import sys
from pathlib import Path

BOOT_VERSION_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+-]*")
QEMU_REQUIRED = (
    "bin/qemu-system-x86_64",
    "bin/qemu-img",
    "share/qemu/bios-256k.bin",
)
QEMU_EXECUTABLES = (
    "bin/qemu-system-x86_64",
    "bin/qemu-img",
)


def fail(message):
    print("full payload 校验失败：" + message, file=sys.stderr)
    raise SystemExit(1)


def scan_root(raw, label):
    root = Path(raw)
    try:
        root_info = root.lstat()
    except OSError as exc:
        fail(f"{label} 无法读取：{root}: {exc}")
    if stat.S_ISLNK(root_info.st_mode) or not stat.S_ISDIR(root_info.st_mode):
        fail(f"{label} 必须是无 symlink 的目录：{root}")

    files = {}

    def walk(directory, prefix):
        try:
            with os.scandir(directory) as iterator:
                entries = sorted(iterator, key=lambda entry: entry.name)
        except OSError as exc:
            fail(f"无法读取 {label}：{directory}: {exc}")
        for entry in entries:
            relative = entry.name if not prefix else prefix + "/" + entry.name
            try:
                info = entry.stat(follow_symlinks=False)
            except OSError as exc:
                fail(f"无法检查 {label} 条目：{entry.path}: {exc}")
            if stat.S_ISLNK(info.st_mode):
                fail(f"{label} 不得含 symlink：{relative}")
            if stat.S_ISDIR(info.st_mode):
                walk(Path(entry.path), relative)
            elif stat.S_ISREG(info.st_mode):
                files[relative] = stat.S_IMODE(info.st_mode)
            else:
                fail(f"{label} 含非普通文件：{relative}")

    walk(root, "")
    return files


qemu_files = scan_root(Path(sys.argv[1]), "QEMU payload")
assets_files = scan_root(Path(sys.argv[2]), "assets payload")

for relative in QEMU_REQUIRED:
    if relative not in qemu_files:
        fail(f"QEMU payload 缺少普通文件：{relative}")
for relative in QEMU_EXECUTABLES:
    if not qemu_files[relative] & stat.S_IXUSR:
        fail(f"QEMU payload 缺少 owner execute 位：{relative}")

initramfs = []
kernels = []
for relative in sorted(assets_files):
    name = relative.rsplit("/", 1)[-1]
    if name.startswith("initramfs-") and name.endswith("-amd64.img"):
        version = name[len("initramfs-"):-len("-amd64.img")]
        if BOOT_VERSION_RE.fullmatch(version) is None:
            fail(f"amd64 initramfs 文件名无效：{relative}")
        initramfs.append((version, relative))
    elif name.startswith("vmlinuz-") and name.endswith("-amd64"):
        version = name[len("vmlinuz-"):-len("-amd64")]
        if BOOT_VERSION_RE.fullmatch(version) is None:
            fail(f"amd64 vmlinuz 文件名无效：{relative}")
        kernels.append((version, relative))

if len(initramfs) != 1 or len(kernels) != 1:
    fail(
        "assets payload 必须恰有一对 amd64 initramfs/vmlinuz："
        f"initramfs={len(initramfs)}, vmlinuz={len(kernels)}"
    )
if initramfs[0][0] != kernels[0][0]:
    fail(
        "assets payload 的 amd64 initramfs/vmlinuz 版本不一致："
        f"{initramfs[0][0]} != {kernels[0][0]}"
    )
if "/" in initramfs[0][1] or "/" in kernels[0][1]:
    fail("assets payload 的 amd64 boot pair 必须直接位于源根")

images = [relative for relative in assets_files if relative.endswith(".oci.tar")]
if len(images) != 1:
    fail(f"assets payload 必须恰有一个 *.oci.tar：{len(images)}")
if "/" in images[0]:
    fail("assets payload 的 *.oci.tar 必须直接位于源根")
PY
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi
if (( $# > 1 )); then
  usage >&2
  exit 2
fi

VERSION="${1:-0.1.2-dev}"
# 允许可选 v/V、1～3 段数字，以及标准预发布和 build 后缀；拒绝空段、路径和空白。
VERSION_RE='^[vV]?([0-9]+)(\.([0-9]+))?(\.([0-9]+))?(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?|\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
if [[ ! "$VERSION" =~ $VERSION_RE ]]; then
  die "无效版本号 '$VERSION'；示例：0.1.2、v0.1.2-dev 或 0.1.2+local"
fi
VERSION_MAJOR="$(normalize_version_part "${BASH_REMATCH[1]}")"
VERSION_MINOR="$(normalize_version_part "${BASH_REMATCH[3]:-0}")"
VERSION_PATCH="$(normalize_version_part "${BASH_REMATCH[5]:-0}")"
BUNDLE_VERSION="$VERSION_MAJOR.$VERSION_MINOR.$VERSION_PATCH"

PYTHON_BIN="${PYTHON:-python3}"
if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  die "未找到 Python 3：$PYTHON_BIN"
fi
if ! EXPECTED_GO_VERSION="$("$PYTHON_BIN" scripts/toolchain.py go-version 2>&1)"; then
  die "无法从 go.mod 读取 Go toolchain：$EXPECTED_GO_VERSION"
fi
if ! EXPECTED_WAILS_VERSION="$("$PYTHON_BIN" scripts/toolchain.py wails-version 2>&1)"; then
  die "无法从 app/go.mod 读取 Wails 版本：$EXPECTED_WAILS_VERSION"
fi
if ! command -v go >/dev/null 2>&1; then
  die "未找到 go"
fi
if ! "$PYTHON_BIN" scripts/toolchain.py check-go --module app --binary go >/dev/null; then
  die "Go toolchain 必须精确为 go${EXPECTED_GO_VERSION}（go.mod）"
fi
HOST_GOOS="$(go env GOHOSTOS)"
HOST_GOARCH="$(go env GOHOSTARCH)"
TARGET_ARCH="${GOARCH:-$HOST_GOARCH}"
if [[ "$HOST_GOOS" != "darwin" ]]; then
  die "build-macos.sh 需要 macOS 主机（当前主机 GOHOSTOS=${HOST_GOOS}）"
fi
if [[ -n "${GOOS:-}" && "$GOOS" != "darwin" ]]; then
  die "GOOS 必须为 darwin（当前 GOOS=${GOOS}）"
fi
if [[ "$TARGET_ARCH" != "arm64" && "$TARGET_ARCH" != "amd64" ]]; then
  die "不支持的目标架构 GOARCH=${TARGET_ARCH}（仅支持 arm64 / amd64）"
fi
export MACOSX_DEPLOYMENT_TARGET="13.0"
export CGO_CFLAGS="${CGO_CFLAGS:+$CGO_CFLAGS }-mmacosx-version-min=$MACOSX_DEPLOYMENT_TARGET"
export CGO_CXXFLAGS="${CGO_CXXFLAGS:+$CGO_CXXFLAGS }-mmacosx-version-min=$MACOSX_DEPLOYMENT_TARGET"
export CGO_LDFLAGS="${CGO_LDFLAGS:+$CGO_LDFLAGS }-mmacosx-version-min=$MACOSX_DEPLOYMENT_TARGET"
PLIST_MIN_SYSTEM_VERSION="13.0.0"

WAILS_BIN="${WAILS_BIN:-wails}"
if ! command -v "$WAILS_BIN" >/dev/null 2>&1; then
  die "未找到 Wails CLI；安装：go install github.com/wailsapp/wails/v2/cmd/wails@v${EXPECTED_WAILS_VERSION}"
fi
if ! "$PYTHON_BIN" scripts/toolchain.py check-wails --binary "$WAILS_BIN" >/dev/null; then
  die "Wails CLI 版本必须匹配 app/go.mod 的 v${EXPECTED_WAILS_VERSION}"
fi
WAILS_PATH="$(command -v "$WAILS_BIN")"
if [[ "$WAILS_PATH" == */* && "$WAILS_PATH" != /* ]]; then
  WAILS_PATH="$ROOT/${WAILS_PATH#./}"
fi
WAILS_BIN="$WAILS_PATH"

CODESIGN="$(command -v codesign || true)"
LIPO="$(command -v lipo || true)"
VTOOL="$(command -v vtool || true)"
PLUTIL="$(command -v plutil || true)"
PLISTBUDDY="/usr/libexec/PlistBuddy"
if [[ -z "$CODESIGN" || -z "$LIPO" || -z "$VTOOL" || -z "$PLUTIL" || ! -x "$PLISTBUDDY" ]]; then
  die "需要 Xcode Command Line Tools（codesign、lipo、vtool、plutil、PlistBuddy）"
fi

SIGN_IDENTITY="${CODESIGN_IDENTITY:--}"
APP_ENTITLEMENTS="${CODESIGN_ENTITLEMENTS:-}"
RUNTIME_ENTITLEMENTS="${CODESIGN_RUNTIME_ENTITLEMENTS:-}"
if [[ -n "$APP_ENTITLEMENTS" ]]; then
  APP_ENTITLEMENTS="$(resolve_file "$APP_ENTITLEMENTS")"
  [[ -f "$APP_ENTITLEMENTS" ]] || die "找不到 app entitlements：$APP_ENTITLEMENTS"
  "$PLUTIL" -lint "$APP_ENTITLEMENTS" >/dev/null || die "app entitlements 不是有效 plist：$APP_ENTITLEMENTS"
fi
if [[ -n "$RUNTIME_ENTITLEMENTS" ]]; then
  RUNTIME_ENTITLEMENTS="$(resolve_file "$RUNTIME_ENTITLEMENTS")"
  [[ -f "$RUNTIME_ENTITLEMENTS" ]] || die "找不到 runtime entitlements：$RUNTIME_ENTITLEMENTS"
  "$PLUTIL" -lint "$RUNTIME_ENTITLEMENTS" >/dev/null || die "runtime entitlements 不是有效 plist：$RUNTIME_ENTITLEMENTS"
fi

QEMU_PAYLOAD_INPUT="${PWNBOX_QEMU_PAYLOAD_DIR:-}"
ASSETS_PAYLOAD_INPUT="${PWNBOX_ASSETS_PAYLOAD_DIR:-}"
if [[ -n "$QEMU_PAYLOAD_INPUT" && -z "$ASSETS_PAYLOAD_INPUT" ]]; then
  die "PWNBOX_QEMU_PAYLOAD_DIR 与 PWNBOX_ASSETS_PAYLOAD_DIR 必须同时提供"
fi
if [[ -z "$QEMU_PAYLOAD_INPUT" && -n "$ASSETS_PAYLOAD_INPUT" ]]; then
  die "PWNBOX_QEMU_PAYLOAD_DIR 与 PWNBOX_ASSETS_PAYLOAD_DIR 必须同时提供"
fi

FULL_BUILD=0
QEMU_PAYLOAD_DIR=""
ASSETS_PAYLOAD_DIR=""
if [[ -n "$QEMU_PAYLOAD_INPUT" ]]; then
  FULL_BUILD=1
  QEMU_PAYLOAD_DIR="$(resolve_payload_dir "$QEMU_PAYLOAD_INPUT" "QEMU payload 源根")"
  ASSETS_PAYLOAD_DIR="$(resolve_payload_dir "$ASSETS_PAYLOAD_INPUT" "assets payload 源根")"
  validate_full_payloads "$QEMU_PAYLOAD_DIR" "$ASSETS_PAYLOAD_DIR"
  PLIST_MIN_SYSTEM_VERSION="$(derive_full_min_system_version "$QEMU_PAYLOAD_DIR")"
fi

APP_DIR="$ROOT/app"
BIN_DIR="$APP_DIR/build/bin"
mkdir -p "$BIN_DIR"
BIN_DIR="$(cd "$BIN_DIR" && pwd -P)"
if [[ -n "${PWNBOX_MACOS_OUTPUT_DIR:-}" ]]; then
  OUTPUT_DIR_INPUT="$PWNBOX_MACOS_OUTPUT_DIR"
elif [[ -n "${PWNBOX_OUT:-}" ]]; then
  OUTPUT_DIR_INPUT="$PWNBOX_OUT/stage"
else
  OUTPUT_DIR_INPUT="app/build/bin"
fi
if [[ "$OUTPUT_DIR_INPUT" = /* ]]; then
  OUTPUT_DIR="$OUTPUT_DIR_INPUT"
else
  OUTPUT_DIR="$ROOT/$OUTPUT_DIR_INPUT"
fi
mkdir -p "$OUTPUT_DIR"
OUTPUT_DIR="$(cd "$OUTPUT_DIR" && pwd -P)"
FINAL_APP="$OUTPUT_DIR/pwnbox-$TARGET_ARCH.app"
LEGACY_APP="$BIN_DIR/pwnbox.app"
WAILS_APP="$LEGACY_APP"
WAILS_LOOSE="$BIN_DIR/pwnbox"
RUNTIME_NAME="runtime_darwin_$TARGET_ARCH"
RUNTIME_TMP_NAME="$RUNTIME_NAME"
DEFAULT_OUTPUT=0
if [[ "$OUTPUT_DIR" == "$BIN_DIR" ]]; then
  DEFAULT_OUTPUT=1
fi

TMP_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/pwnbox-macos.XXXXXX")"
WAILS_APP_BACKUP="$TMP_ROOT/previous-pwnbox.app"
WAILS_LOOSE_BACKUP="$TMP_ROOT/previous-pwnbox"
FINAL_APP_BACKUP="$TMP_ROOT/previous-$TARGET_ARCH.app"
RUNTIME_TMP="$TMP_ROOT/$RUNTIME_TMP_NAME"
WAILS_APP_PRESENT=0
WAILS_LOOSE_PRESENT=0
PROMOTED=0
ALIAS_CREATED=0
BUILD_SUCCEEDED=0

cleanup() {
  local status=$?
  trap - EXIT

  if [[ "$BUILD_SUCCEEDED" -ne 1 ]]; then
    if [[ "$PROMOTED" -eq 1 ]]; then
      rm -rf "$FINAL_APP" || true
    fi
    if [[ -e "$FINAL_APP_BACKUP" || -L "$FINAL_APP_BACKUP" ]]; then
      rm -rf "$FINAL_APP" || true
      mv "$FINAL_APP_BACKUP" "$FINAL_APP" 2>/dev/null || true
    fi
    if [[ "$ALIAS_CREATED" -eq 1 ]]; then
      rm -rf "$LEGACY_APP" || true
    fi
    rm -rf "$WAILS_APP" "$WAILS_LOOSE" || true
    if [[ "$WAILS_APP_PRESENT" -eq 1 && ( -e "$WAILS_APP_BACKUP" || -L "$WAILS_APP_BACKUP" ) ]]; then
      mv "$WAILS_APP_BACKUP" "$WAILS_APP" 2>/dev/null || true
    fi
    if [[ "$WAILS_LOOSE_PRESENT" -eq 1 && ( -e "$WAILS_LOOSE_BACKUP" || -L "$WAILS_LOOSE_BACKUP" ) ]]; then
      mv "$WAILS_LOOSE_BACKUP" "$WAILS_LOOSE" 2>/dev/null || true
    fi
  fi
  rm -rf "$TMP_ROOT" || true
  exit "$status"
}
trap cleanup EXIT

if [[ -e "$WAILS_APP" || -L "$WAILS_APP" ]]; then
  mv "$WAILS_APP" "$WAILS_APP_BACKUP"
  WAILS_APP_PRESENT=1
fi
if [[ -e "$WAILS_LOOSE" || -L "$WAILS_LOOSE" ]]; then
  mv "$WAILS_LOOSE" "$WAILS_LOOSE_BACKUP"
  WAILS_LOOSE_PRESENT=1
fi

sign_path() {
  local path="$1"
  local entitlements="$2"
  local -a args
  args=(--force --sign "$SIGN_IDENTITY")
  if [[ "$SIGN_IDENTITY" != "-" ]]; then
    args+=(--options runtime --timestamp)
  fi
  if [[ -n "$entitlements" ]]; then
    args+=(--entitlements "$entitlements")
  fi
  "$CODESIGN" "${args[@]}" "$path"
}

sign_and_verify_path() {
  local path="$1"
  local entitlements="$2"

  sign_path "$path" "$entitlements"
  "$CODESIGN" --verify --strict "$path"
}

sign_macho_tree() {
  local root="$1"
  local path
  local -a macho_paths=()

  [[ -d "$root" ]] || return 0
  while IFS= read -r -d '' path; do
    if is_macho "$path"; then
      macho_paths+=("$path")
    fi
  done < <(/usr/bin/find -s "$root" -type f -print0)

  if (( ${#macho_paths[@]} > 0 )); then
    for path in "${macho_paths[@]}"; do
      sign_and_verify_path "$path" ""
    done
  fi
}

echo "==> 编译桌面端 (darwin/$TARGET_ARCH, $VERSION)"
(
  cd "$APP_DIR"
  GOOS=darwin GOARCH="$TARGET_ARCH" "$WAILS_BIN" build -clean=false -m -s -skipbindings -trimpath \
    -platform "darwin/$TARGET_ARCH" -o pwnbox \
    -ldflags "-X main.appVersion=$VERSION"
)

PLIST="$WAILS_APP/Contents/Info.plist"
if ! BUNDLE_EXECUTABLE="$("$PLISTBUDDY" -c 'Print :CFBundleExecutable' "$PLIST" 2>/dev/null)"; then
  die "Wails bundle 缺少 CFBundleExecutable：${PLIST}"
fi
if [[ "$BUNDLE_EXECUTABLE" != "pwnbox" ]]; then
  die "Wails bundle executable 必须为 pwnbox，实际为 ${BUNDLE_EXECUTABLE}"
fi
MAIN_BIN="$WAILS_APP/Contents/MacOS/$BUNDLE_EXECUTABLE"
assert_thin_macho "$MAIN_BIN" "$TARGET_ARCH" "Wails 主程序"
assert_macos_13 "$MAIN_BIN" "Wails 主程序"

echo "==> 编译 runtime ($RUNTIME_NAME)"
(
  cd "$ROOT/runtime"
  CGO_ENABLED=0 GOOS=darwin GOARCH="$TARGET_ARCH" go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w" \
    -o "$RUNTIME_TMP" ./cmd/runtime
)
assert_thin_macho "$RUNTIME_TMP" "$TARGET_ARCH" "runtime"
assert_macos_13 "$RUNTIME_TMP" "runtime"

RUNTIME_BIN="$WAILS_APP/Contents/MacOS/$RUNTIME_NAME"
runtime_candidates=("$WAILS_APP"/Contents/MacOS/runtime_darwin_*)
if (( ${#runtime_candidates[@]} > 0 )); then
  rm -f "${runtime_candidates[@]}"
fi
cp "$RUNTIME_TMP" "$RUNTIME_BIN"
chmod 755 "$RUNTIME_BIN"
assert_thin_macho "$RUNTIME_BIN" "$TARGET_ARCH" "bundle 内 runtime"
assert_macos_13 "$RUNTIME_BIN" "bundle 内 runtime"

PAYLOAD_BUNDLE_DIR="$WAILS_APP/Contents/Resources/payload"
QEMU_BUNDLE_DIR="$PAYLOAD_BUNDLE_DIR/qemu"
ASSETS_BUNDLE_DIR="$PAYLOAD_BUNDLE_DIR/assets"
LEGACY_QEMU_BUNDLE_DIR="$WAILS_APP/Contents/MacOS/qemu"
LEGACY_ASSETS_BUNDLE_DIR="$WAILS_APP/Contents/MacOS/assets"
if [[ "$FULL_BUILD" -eq 1 ]]; then
  echo "==> 复制 full QEMU 与 amd64 assets"
  validate_full_payloads "$QEMU_PAYLOAD_DIR" "$ASSETS_PAYLOAD_DIR"
  QEMU_MIN_SYSTEM_VERSION_CHECK="$(derive_full_min_system_version "$QEMU_PAYLOAD_DIR")"
  [[ "$QEMU_MIN_SYSTEM_VERSION_CHECK" == "$PLIST_MIN_SYSTEM_VERSION" ]] \
    || die "QEMU payload 最低系统版本在构建期间发生变化"
  assert_thin_macho \
    "$QEMU_PAYLOAD_DIR/bin/qemu-system-x86_64" "$TARGET_ARCH" "QEMU payload qemu-system-x86_64"
  assert_thin_macho \
    "$QEMU_PAYLOAD_DIR/bin/qemu-img" "$TARGET_ARCH" "QEMU payload qemu-img"

  rm -rf "$QEMU_BUNDLE_DIR" "$ASSETS_BUNDLE_DIR" \
    "$LEGACY_QEMU_BUNDLE_DIR" "$LEGACY_ASSETS_BUNDLE_DIR"
  mkdir -p "$QEMU_BUNDLE_DIR" "$ASSETS_BUNDLE_DIR"
  /bin/cp -R "$QEMU_PAYLOAD_DIR/." "$QEMU_BUNDLE_DIR/"
  /bin/cp -R "$ASSETS_PAYLOAD_DIR/." "$ASSETS_BUNDLE_DIR/"
  validate_full_payloads "$QEMU_BUNDLE_DIR" "$ASSETS_BUNDLE_DIR"
  assert_thin_macho \
    "$QEMU_BUNDLE_DIR/bin/qemu-system-x86_64" "$TARGET_ARCH" "bundle 内 qemu-system-x86_64"
  assert_thin_macho \
    "$QEMU_BUNDLE_DIR/bin/qemu-img" "$TARGET_ARCH" "bundle 内 qemu-img"
fi

"$PLISTBUDDY" -c "Set :CFBundleShortVersionString $BUNDLE_VERSION" "$PLIST" >/dev/null
"$PLISTBUDDY" -c "Set :CFBundleVersion $BUNDLE_VERSION" "$PLIST" >/dev/null
"$PLISTBUDDY" -c "Set :LSMinimumSystemVersion $PLIST_MIN_SYSTEM_VERSION" "$PLIST" >/dev/null
assert_plist_version "$PLIST"
assert_plist_min_system_version "$PLIST" "$PLIST_MIN_SYSTEM_VERSION"
"$PLUTIL" -lint "$PLIST" >/dev/null

echo "==> 签名并校验 (${SIGN_IDENTITY})"
# 从嵌套代码到外层逐项签名；不依赖 --deep 传递签名选项。
if [[ "$FULL_BUILD" -eq 1 ]]; then
  # Resources/payload 中的普通数据由外层 app 签名 seal，只独签其中的 Mach-O。
  sign_macho_tree "$QEMU_BUNDLE_DIR/lib"
  sign_macho_tree "$QEMU_BUNDLE_DIR/plugins"
  sign_macho_tree "$QEMU_BUNDLE_DIR/bin"
  sign_and_verify_path "$RUNTIME_BIN" "$RUNTIME_ENTITLEMENTS"
  sign_and_verify_path "$MAIN_BIN" "$APP_ENTITLEMENTS"
  sign_and_verify_path "$WAILS_APP" "$APP_ENTITLEMENTS"
  "$CODESIGN" --verify --deep --strict "$WAILS_APP"
else
  sign_path "$RUNTIME_BIN" "$RUNTIME_ENTITLEMENTS"
  sign_path "$MAIN_BIN" "$APP_ENTITLEMENTS"
  sign_path "$WAILS_APP" "$APP_ENTITLEMENTS"
  "$CODESIGN" --verify --strict "$RUNTIME_BIN"
  "$CODESIGN" --verify --strict "$MAIN_BIN"
  "$CODESIGN" --verify --deep --strict "$WAILS_APP"
fi

# 先完成全部校验，再替换已有的架构化产物。
if [[ -e "$FINAL_APP" || -L "$FINAL_APP" ]]; then
  mv "$FINAL_APP" "$FINAL_APP_BACKUP"
fi
mv "$WAILS_APP" "$FINAL_APP"
PROMOTED=1

# 默认目录保留旧入口，供现有 CI 和文档中的 open 命令使用；架构化 bundle 才是分发物。
if [[ "$DEFAULT_OUTPUT" -eq 1 ]]; then
  ln -s "pwnbox-$TARGET_ARCH.app" "$LEGACY_APP"
  ALIAS_CREATED=1
fi

# 移动到最终路径后再次检查，防止提升过程引入不完整 bundle。
FINAL_MAIN_BIN="$FINAL_APP/Contents/MacOS/$BUNDLE_EXECUTABLE"
FINAL_RUNTIME_BIN="$FINAL_APP/Contents/MacOS/$RUNTIME_NAME"
FINAL_PLIST="$FINAL_APP/Contents/Info.plist"
assert_thin_macho "$FINAL_MAIN_BIN" "$TARGET_ARCH" "最终 Wails 主程序"
assert_macos_13 "$FINAL_MAIN_BIN" "最终 Wails 主程序"
assert_thin_macho "$FINAL_RUNTIME_BIN" "$TARGET_ARCH" "最终 bundle 内 runtime"
assert_macos_13 "$FINAL_RUNTIME_BIN" "最终 bundle 内 runtime"
assert_plist_version "$FINAL_PLIST"
assert_plist_min_system_version "$FINAL_PLIST" "$PLIST_MIN_SYSTEM_VERSION"
"$PLUTIL" -lint "$FINAL_PLIST" >/dev/null
if [[ "$FULL_BUILD" -eq 1 ]]; then
  FINAL_PAYLOAD_DIR="$FINAL_APP/Contents/Resources/payload"
  FINAL_QEMU_DIR="$FINAL_PAYLOAD_DIR/qemu"
  FINAL_ASSETS_DIR="$FINAL_PAYLOAD_DIR/assets"
  validate_full_payloads "$FINAL_QEMU_DIR" "$FINAL_ASSETS_DIR"
  assert_thin_macho \
    "$FINAL_QEMU_DIR/bin/qemu-system-x86_64" "$TARGET_ARCH" "最终 bundle 内 qemu-system-x86_64"
  assert_thin_macho \
    "$FINAL_QEMU_DIR/bin/qemu-img" "$TARGET_ARCH" "最终 bundle 内 qemu-img"
  assert_macho_min_system_at_most \
    "$FINAL_QEMU_DIR/bin/qemu-system-x86_64" "$PLIST_MIN_SYSTEM_VERSION" "最终 qemu-system-x86_64"
  assert_macho_min_system_at_most \
    "$FINAL_QEMU_DIR/bin/qemu-img" "$PLIST_MIN_SYSTEM_VERSION" "最终 qemu-img"
fi
"$CODESIGN" --verify --deep --strict "$FINAL_APP"
if [[ "$DEFAULT_OUTPUT" -eq 1 ]]; then
  "$CODESIGN" --verify --deep --strict "$LEGACY_APP"
fi

# 外部暂存目录不会占用源码树的 Wails 输出；默认目录用兼容入口替代它。
if [[ "$DEFAULT_OUTPUT" -eq 0 ]]; then
  rm -rf "$WAILS_APP"
  if [[ "$WAILS_APP_PRESENT" -eq 1 && ( -e "$WAILS_APP_BACKUP" || -L "$WAILS_APP_BACKUP" ) ]]; then
    mv "$WAILS_APP_BACKUP" "$WAILS_APP"
  fi
fi

BUILD_SUCCEEDED=1
printf '\n完成：%s\n' "$FINAL_APP"
printf '架构：darwin/%s；runtime：%s\n' "$TARGET_ARCH" "$RUNTIME_NAME"
if [[ "$DEFAULT_OUTPUT" -eq 1 ]]; then
  printf '兼容入口：%s\n' "$LEGACY_APP"
fi
if [[ "$FULL_BUILD" -eq 1 ]]; then
  printf '模式：full（已内置 QEMU 与 amd64 assets）\n'
  printf '最低系统版本：macOS %s\n' "$PLIST_MIN_SYSTEM_VERSION"
else
  printf '首次启动前请确认已安装 QEMU：brew install qemu\n'
fi
printf '数据目录：~/Library/Application Support/pwnbox/data\n'
if [[ "$SIGN_IDENTITY" == "-" ]]; then
  printf '跨机器拷贝如被 Gatekeeper 拦截：xattr -dr com.apple.quarantine %s\n' "$FINAL_APP"
fi

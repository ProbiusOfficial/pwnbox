#!/usr/bin/env bash
# 构建 macOS 版 pwnbox（.app + runtime）。
#
# 依赖：Go 1.27.5+、Wails CLI v2.17.2、Xcode Command Line Tools、Homebrew QEMU（运行时用）。
#   brew install go qemu
#   go install github.com/wailsapp/wails/v2/cmd/wails@latest
#
# 用法：scripts/build-macos.sh [版本号]
#   GOARCH=amd64 scripts/build-macos.sh 0.1.2    # Apple Silicon 上交叉编 Intel 版
#   CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)" scripts/build-macos.sh 0.1.2
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${1:-0.1.2-dev}"
APP="app/build/bin/pwnbox.app"
GOOS_HOST="$(go env GOOS)"
GOARCH_HOST="${GOARCH:-$(go env GOARCH)}"
SIGN_IDENTITY="${CODESIGN_IDENTITY:--}"

if [[ "$GOOS_HOST" != "darwin" ]]; then
  echo "错误：build-macos.sh 只能在 macOS 上运行（当前 GOOS=${GOOS_HOST}）" >&2
  exit 1
fi
if [[ "$GOARCH_HOST" != "arm64" && "$GOARCH_HOST" != "amd64" ]]; then
  echo "错误：不支持的 GOARCH=${GOARCH_HOST}（仅支持 arm64 / amd64）" >&2
  exit 1
fi
if ! command -v codesign >/dev/null 2>&1; then
  echo "错误：未找到 codesign，请先安装 Xcode 命令行工具（xcode-select --install）" >&2
  exit 1
fi

echo "==> 编译桌面端 (darwin/$GOARCH_HOST, $VERSION)"
(cd app && wails build -clean -s -platform "darwin/$GOARCH_HOST" -o pwnbox \
  -ldflags "-X main.appVersion=$VERSION")

# CFBundleVersion / CFBundleShortVersionString 只接受最多三段数字，预发布后缀（如 -dev）仅保留在 main.appVersion。
BUNDLE_VERSION="$(printf '%s' "$VERSION" | sed -E 's/^v//; s/[^0-9.].*$//' \
  | awk -F. '$1 ~ /^[0-9]+$/ { printf "%s.%s.%s", $1, ($2 == "" ? 0 : $2), ($3 == "" ? 0 : $3) }')"
BUNDLE_VERSION="${BUNDLE_VERSION:-0.0.0}"
PLIST="$APP/Contents/Info.plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $BUNDLE_VERSION" "$PLIST"
/usr/libexec/PlistBuddy -c "Set :CFBundleVersion $BUNDLE_VERSION" "$PLIST"

RUNTIME_NAME="runtime_darwin_$GOARCH_HOST"
RUNTIME_BIN="$APP/Contents/MacOS/$RUNTIME_NAME"
echo "==> 编译 runtime ($RUNTIME_NAME)"
rm -f "$APP"/Contents/MacOS/runtime_darwin_*
(cd runtime && CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH_HOST" go build -trimpath -ldflags="-s -w" \
  -o "../$RUNTIME_BIN" ./cmd/runtime)

# 先签内层 runtime 再签外层 .app；无开发者证书时用 ad-hoc（-），并可用 CODESIGN_IDENTITY 覆盖。
echo "==> 签名并校验 ($SIGN_IDENTITY)"
if [[ "$SIGN_IDENTITY" == "-" ]]; then
  codesign --force --sign - "$RUNTIME_BIN"
  codesign --force --deep --sign - "$APP"
else
  codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "$RUNTIME_BIN"
  codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "$APP"
fi
codesign --verify --deep --strict "$APP"

echo
echo "完成：$APP"
echo "首次启动前请确认已安装 QEMU：brew install qemu"
echo "数据目录：~/Library/Application Support/pwnbox/data"
if [[ "$SIGN_IDENTITY" == "-" ]]; then
  echo "跨机器拷贝如被 Gatekeeper 拦截：xattr -dr com.apple.quarantine $APP"
fi

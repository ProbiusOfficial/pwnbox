#!/usr/bin/env bash
# 构建 macOS 版 pwnbox（.app + runtime）。
#
# 依赖：Go 1.25+、Wails CLI v2、Xcode Command Line Tools、Homebrew QEMU（运行时用）。
#   brew install go qemu
#   go install github.com/wailsapp/wails/v2/cmd/wails@latest
#
# 用法：scripts/build-macos.sh [版本号]
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${1:-0.1.2-dev}"
APP="app/build/bin/pwnbox.app"
GOOS_HOST="$(go env GOOS)"
GOARCH_HOST="$(go env GOARCH)"

echo "==> 编译桌面端 ($GOOS_HOST/$GOARCH_HOST, $VERSION)"
(cd app && wails build -clean -s -o pwnbox -ldflags "-X main.appVersion=$VERSION")

echo "==> 编译 runtime"
(cd runtime && go build -trimpath -ldflags="-s -w" \
  -o "../$APP/Contents/MacOS/runtime_${GOOS_HOST}_${GOARCH_HOST}" ./cmd/runtime)

# 未签名的 .app 在别的机器上会被 Gatekeeper 拦；本地 ad-hoc 签名能让它至少结构完整。
echo "==> ad-hoc 签名"
codesign --force --deep --sign - "$APP" >/dev/null 2>&1 || \
  echo "   (跳过：未安装 Xcode 命令行工具，或 codesign 不可用)"

echo
echo "完成：$APP"
echo "首次启动前请确认已安装 QEMU：brew install qemu"
echo "数据目录：~/Library/Application Support/pwnbox/helloctf"

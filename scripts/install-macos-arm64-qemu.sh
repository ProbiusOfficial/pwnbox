#!/usr/bin/env bash
set -euo pipefail

export HOMEBREW_NO_AUTO_UPDATE=1
formula="$RUNNER_TEMP/qemu-arm64.rb"
formula_commit="02626e3c0bf0ab4321ab0cc23363f9d507d9f64e"
formula_sha256="f2fb4d4265da6f44e633d84104159a29724e9f2d91f969dfb9d9e61ee3d229b3"
curl --fail --location --silent --show-error \
  "https://raw.githubusercontent.com/Homebrew/homebrew-core/${formula_commit}/Formula/q/qemu.rb" \
  --output "$formula"
printf '%s  %s\n' "$formula_sha256" "$formula" | shasum -a 256 -c -
python - "$formula" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
text = path.read_text(encoding="utf-8")
bottle = "  bottle do\n"
root = '    root_url "https://ghcr.io/v2/homebrew/core"\n'
if text.count(bottle) != 1:
    raise SystemExit("pinned ARM QEMU bottle formula marker changed")
path.write_text(text.replace(bottle, bottle + root, 1), encoding="utf-8")
PY
ruby -c "$formula"
tap_root="$RUNNER_TEMP/pwnbox-arm64-bottle-tap"
mkdir -p "$tap_root/Formula"
cp "$formula" "$tap_root/Formula/qemu.rb"
git -C "$tap_root" init -q
git -C "$tap_root" config user.email "release@pwnbox.invalid"
git -C "$tap_root" config user.name "pwnbox release"
git -C "$tap_root" add Formula/qemu.rb
git -C "$tap_root" commit -qm "pin ARM qemu bottle formula"
brew tap pwnbox/arm64-bottle "$tap_root"
brew install --force-bottle pwnbox/arm64-bottle/qemu
prefix="$(brew --prefix qemu)"
"$prefix/bin/qemu-system-x86_64" --version
"$prefix/bin/qemu-img" --version

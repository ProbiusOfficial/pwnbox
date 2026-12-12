#!/usr/bin/env bash
set -euo pipefail

export HOMEBREW_NO_AUTO_UPDATE=1
formula="$RUNNER_TEMP/qemu.rb"
formula_commit="4ff8918b7cc9a77c14722823070800d1759abb24"
formula_sha256="c2b2a601c24e7ad48a87b405b240e183b88aaf84e9431b3364602fdad289ff4a"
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
if text.count(bottle) != 1 or text.count("    sha256 sonoma:") != 1:
    raise SystemExit("historical QEMU bottle formula markers changed")
path.write_text(text.replace(bottle, bottle + root, 1), encoding="utf-8")
PY
ruby -c "$formula"
tap_root="$RUNNER_TEMP/pwnbox-intel-bottle-tap"
mkdir -p "$tap_root/Formula"
cp "$formula" "$tap_root/Formula/qemu.rb"
git -C "$tap_root" init -q
git -C "$tap_root" config user.email "release@pwnbox.invalid"
git -C "$tap_root" config user.name "pwnbox release"
git -C "$tap_root" add Formula/qemu.rb
git -C "$tap_root" commit -qm "pin Intel qemu bottle formula"
brew tap pwnbox/intel-bottle "$tap_root"
brew install --force-bottle --ignore-dependencies pwnbox/intel-bottle/qemu

dependency_tap="$RUNNER_TEMP/pwnbox-intel-deps-tap"
mkdir -p "$dependency_tap/Formula"
fetch_formula() {
  local name="$1" commit="$2" path="$3" sha256="$4"
  curl --fail --location --silent --show-error \
    "https://raw.githubusercontent.com/Homebrew/homebrew-core/${commit}/${path}" \
    --output "$dependency_tap/Formula/$name.rb"
  printf '%s  %s\n' "$sha256" "$dependency_tap/Formula/$name.rb" | shasum -a 256 -c -
}
fetch_formula libslirp 57c4dd9d96567b4675dd74f0c41eedead6ea2770 \
  Formula/lib/libslirp.rb 57429a84d67ffafc71629b127d94cc2f5d6cc282c2b8f2497f951ad3be346225
fetch_formula libssh e76587bc0b4e4a83f8fd3e26c49de61050e844f4 \
  Formula/lib/libssh.rb d9dc363bc023c7f82ad6626b23e9ca1696853ee8427858ad8efe7824e2db6968
fetch_formula snappy de710f27a37fea6fb9c8c12fac51bdcd2ec4d19f \
  Formula/s/snappy.rb 3fa8f4ae3b62ad2547f01b8013a4e628547d93f42b422e31a4976c0fff6fa1df
python - "$dependency_tap/Formula" <<'PY'
from pathlib import Path
import sys

for path in sorted(Path(sys.argv[1]).glob("*.rb")):
    text = path.read_text(encoding="utf-8")
    bottle = "  bottle do\n"
    root = '    root_url "https://ghcr.io/v2/homebrew/core"\n'
    if text.count(bottle) != 1 or "    sha256 cellar: :any," not in text:
        raise SystemExit(f"historical bottle formula markers changed: {path.name}")
    if path.name == "snappy.rb":
        no_autobump = "  no_autobump! because: :requires_manual_review\n\n"
        if text.count(no_autobump) != 1:
            raise SystemExit("historical snappy no_autobump marker changed")
        text = text.replace(no_autobump, "", 1)
    path.write_text(text.replace(bottle, bottle + root, 1), encoding="utf-8")
PY
ruby -c "$dependency_tap/Formula/libslirp.rb"
ruby -c "$dependency_tap/Formula/libssh.rb"
ruby -c "$dependency_tap/Formula/snappy.rb"
git -C "$dependency_tap" init -q
git -C "$dependency_tap" config user.email "release@pwnbox.invalid"
git -C "$dependency_tap" config user.name "pwnbox release"
git -C "$dependency_tap" add Formula
git -C "$dependency_tap" commit -qm "pin Intel qemu dependency bottles"
brew tap pwnbox/intel-deps "$dependency_tap"
for dependency in libslirp libssh snappy; do
  brew install --force-bottle --ignore-dependencies "pwnbox/intel-deps/$dependency"
done
brew install capstone dtc ncurses vde
prefix="$(brew --prefix qemu)"
"$prefix/bin/qemu-system-x86_64" --version
"$prefix/bin/qemu-img" --version

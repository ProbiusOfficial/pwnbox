#!/usr/bin/env python3
"""把分发包打成单文件安装器（产物进 out/release）。

产物 = pwnbox.exe 原始字节 + payload.zip + 尾部标记：
    <exe><zip>\\nPWNBOX-PAYLOAD-V1:<zip 偏移>\\n

程序启动时读尾部标记自解包到临时目录再走安装向导，不依赖 7z SFX 之类的第三方模块，
也不会被误认成自解压壳。

payload 直接从 out/stage 打包，**不再往中间目录拷一份 262MB 的副本**：
少一次全量拷贝，也没有需要清理的中间目录（只有一个 payload.zip，用完即删）。

用法：
    python scripts/make-installer.py --version 0.1.3
    python scripts/make-installer.py --version 0.1.3 --keep   # 保留 payload.zip
"""

import argparse
import hashlib
import os
import shutil
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT
DIST = paths.STAGE
OUT = paths.RELEASE

PAYLOAD_FILES = ["pwnbox.exe", "runtime_windows_amd64.exe", "LICENSE", "NOTICE"]
OPTIONAL_PAYLOAD_FILES = ["使用说明.txt"]
PAYLOAD_DIRS = ["qemu"]
ASSET_FILES = [
    "initramfs-6.12-lts-amd64.img",
    "initramfs-6.12-lts-amd64.img.build-version",
    "vmlinuz-6.12-lts-amd64",
    "vmlinuz-6.12-lts.info",
]

# 已经是压缩格式的，直接存储更省时间
STORE_EXT = (".img", ".zst", ".tar", ".gz", ".xz", ".7z")

MARKER = b"\nPWNBOX-PAYLOAD-V1:"
VERSION = "0.1.1"


def payload_entries():
    """返回 [(源文件, zip 内路径)]，直接指向 out/stage，不做中间拷贝。"""
    entries = []

    for name in PAYLOAD_FILES:
        src = os.path.join(DIST, name)
        if not os.path.isfile(src):
            raise SystemExit(f"缺少 {name}，先跑 python scripts/build.py app --version <ver> / runtime")
        entries.append((src, name))

    for name in OPTIONAL_PAYLOAD_FILES:
        src = os.path.join(DIST, name)
        if os.path.isfile(src):
            entries.append((src, name))

    for name in PAYLOAD_DIRS:
        base = os.path.join(DIST, name)
        if not os.path.isdir(base):
            raise SystemExit(f"缺少目录 {name}/，请先把分发包放进 out/stage")
        for root, dirs, files in os.walk(base):
            dirs.sort()
            for f in sorted(files):
                full = os.path.join(root, f)
                arc = os.path.relpath(full, DIST).replace(os.sep, "/")
                entries.append((full, arc))

    for name in ASSET_FILES:
        src = os.path.join(DIST, "assets", name)
        if not os.path.isfile(src):
            raise SystemExit(f"缺少 assets/{name}")
        entries.append((src, "assets/" + name))

    return entries


def build_payload_zip(entries, archive, level):
    with zipfile.ZipFile(archive, "w", zipfile.ZIP_DEFLATED, compresslevel=level) as z:
        for src, arc in entries:
            comp = zipfile.ZIP_STORED if src.lower().endswith(STORE_EXT) else zipfile.ZIP_DEFLATED
            z.write(src, arc, compress_type=comp)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default=VERSION, help=f"安装包版本号（默认 {VERSION}）")
    ap.add_argument("--level", type=int, default=6, help="zip 压缩等级 1-9（默认 6）")
    ap.add_argument("--keep", action="store_true", help="保留 out/state/payload-<ver>.zip")
    args = ap.parse_args()

    paths.ensure(OUT, paths.STATE)
    entries = payload_entries()
    total = sum(os.path.getsize(src) for src, _ in entries)
    print(f"[1/3] payload 就绪：{paths.human(total)}，{len(entries)} 个条目（已排除工具链镜像 tar）")

    base_exe = os.path.join(DIST, "pwnbox.exe")
    archive = os.path.join(paths.STATE, f"payload-{args.version}.zip")
    t0 = time.time()
    build_payload_zip(entries, archive, args.level)
    zip_mb = os.path.getsize(archive) / (1024 * 1024)
    print(f"[2/3] payload.zip：{zip_mb:.0f} MB，耗时 {time.time() - t0:.0f}s")

    setup_name = f"pwnbox-full-setup-{args.version}-win64.exe"
    setup_path = os.path.join(OUT, setup_name)
    offset = os.path.getsize(base_exe)
    with open(setup_path, "wb") as out:
        with open(base_exe, "rb") as src:
            shutil.copyfileobj(src, out, 8 << 20)
        with open(archive, "rb") as src:
            shutil.copyfileobj(src, out, 8 << 20)
        out.write(MARKER + str(offset).encode() + b"\n")

    print(f"[3/3] 单文件安装器：{paths.rel(setup_path)}  "
          f"{os.path.getsize(setup_path) / (1024 * 1024):.0f} MB（payload 偏移 {offset}）")

    sha = hashlib.sha256()
    with open(setup_path, "rb") as f:
        for chunk in iter(lambda: f.read(8 << 20), b""):
            sha.update(chunk)
    print(f"      SHA256 {sha.hexdigest()}")

    if args.keep:
        print(f"      payload.zip 保留在 {paths.rel(archive)}（--keep）")
    else:
        os.remove(archive)
        print("      中间件已清理（只删一个 payload.zip，无目录残留）")


if __name__ == "__main__":
    sys.exit(main())

#!/usr/bin/env python3
"""把分发包打成单文件安装器。

产物 = pwnbox.exe 原始字节 + payload.zip + 尾部标记：
    <exe><zip>\\nPWNBOX-PAYLOAD-V1:<zip 偏移>\\n

程序启动时读尾部标记自解包到临时目录再走安装向导，不依赖 7z SFX 之类的第三方模块，
也不会被误认成自解压壳。

用法：
    python scripts/make-installer.py                # 默认压缩等级 6
    python scripts/make-installer.py --level 9      # 更高压缩比，更慢
    python scripts/make-installer.py --keep         # 保留中间 payload.zip
"""

import argparse
import hashlib
import os
import shutil
import sys
import time
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DIST = os.path.join(ROOT, "dist", "pwnbox-sandbox")
OUT = os.path.join(ROOT, "dist")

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
# 版本号跟 Go 侧 appVersion 保持一致；改版本时两处一起改，或从这里传参
VERSION = "0.1.1"


def rm_tree(path: str) -> None:
    """逐文件删除（保留给人工清理用；打包流程本身不再整树删除）。"""
    if not os.path.isdir(path):
        return
    for root, dirs, files in os.walk(path, topdown=False):
        for f in files:
            os.remove(os.path.join(root, f))
        for d in dirs:
            os.rmdir(os.path.join(root, d))
    os.rmdir(path)


def collect(stage: str) -> int:
    """把 payload 铺到 stage。

    只做「覆盖写」不做「先删再建」：stage 复用时不再整棵树重拷，也避开部分机器上
    会拦截批量递归删除的安全策略。上一次打包的残留文件按白名单剔除。
    """
    os.makedirs(stage, exist_ok=True)
    expected = set()

    for name in PAYLOAD_FILES:
        src = os.path.join(DIST, name)
        if not os.path.exists(src):
            raise SystemExit(f"缺少 {name}，请先构建分发包")
        shutil.copy2(src, os.path.join(stage, name))
        expected.add(name)

    for name in OPTIONAL_PAYLOAD_FILES:
        src = os.path.join(DIST, name)
        if os.path.exists(src):
            shutil.copy2(src, os.path.join(stage, name))
            expected.add(name)

    for name in PAYLOAD_DIRS:
        src = os.path.join(DIST, name)
        if not os.path.isdir(src):
            raise SystemExit(f"缺少目录 {name}/，请先构建分发包")
        shutil.copytree(src, os.path.join(stage, name), dirs_exist_ok=True)
        for base, _dirs, files in os.walk(src):
            for f in files:
                rel = os.path.relpath(os.path.join(base, f), DIST).replace(os.sep, "/")
                expected.add(rel)

    assets = os.path.join(stage, "assets")
    os.makedirs(assets, exist_ok=True)
    for name in ASSET_FILES:
        src = os.path.join(DIST, "assets", name)
        if not os.path.exists(src):
            raise SystemExit(f"缺少 assets/{name}")
        shutil.copy2(src, os.path.join(assets, name))
        expected.add("assets/" + name)

    for base, _dirs, files in os.walk(stage):
        for f in files:
            full = os.path.join(base, f)
            rel = os.path.relpath(full, stage).replace(os.sep, "/")
            if rel not in expected and rel != "payload.zip":
                os.remove(full)

    total = 0
    for base, _dirs, files in os.walk(stage):
        for f in files:
            total += os.path.getsize(os.path.join(base, f))
    return total


def build_zip(stage: str, archive: str, level: int) -> None:
    with zipfile.ZipFile(archive, "w", zipfile.ZIP_DEFLATED, compresslevel=level) as z:
        for base, _dirs, files in os.walk(stage):
            for f in sorted(files):
                full = os.path.join(base, f)
                rel = os.path.relpath(full, stage).replace(os.sep, "/")
                if rel == os.path.basename(archive):
                    continue
                comp = zipfile.ZIP_STORED if f.lower().endswith(STORE_EXT) else zipfile.ZIP_DEFLATED
                z.write(full, rel, compress_type=comp)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default=VERSION, help=f"安装包版本号（默认 {VERSION}）")
    ap.add_argument("--level", type=int, default=6, help="zip 压缩等级 1-9（默认 6）")
    ap.add_argument("--keep", action="store_true", help="保留中间产物 build/installer")
    args = ap.parse_args()

    stage = os.path.join(ROOT, "build", "installer")
    payload_mb = collect(stage) / (1024 * 1024)
    print(f"[1/3] payload 就绪：{payload_mb:.0f} MB（已排除工具链镜像 tar）")

    base_exe = os.path.join(stage, "pwnbox.exe")
    archive = os.path.join(stage, "payload.zip")
    t0 = time.time()
    build_zip(stage, archive, args.level)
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

    size_mb = os.path.getsize(setup_path) / (1024 * 1024)
    print(f"[3/3] 单文件安装器：{setup_path}  {size_mb:.0f} MB（payload 偏移 {offset}）")

    sha = hashlib.sha256()
    with open(setup_path, "rb") as f:
        for chunk in iter(lambda: f.read(8 << 20), b""):
            sha.update(chunk)
    print(f"      SHA256 {sha.hexdigest()}")

    # stage 保留：下次打包覆盖写，省一次 240MB 的拷贝（要清就手动删 build/installer）
    print(f"      中间产物保留在 {stage}")


if __name__ == "__main__":
    sys.exit(main())

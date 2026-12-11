#!/usr/bin/env python3
"""打一个「离线包」：一个 zip 里装齐运行时 + QEMU + 内核 + 镜像。

导出的这个包可以直接在应用里「导入离线包」，也可以手动解压——
解压出来的目录结构与 data/ 一致，放对位置程序就认。

    python scripts/make-offline.py
    python scripts/make-offline.py --no-image --out D:/tmp/lite.zip

和 make-release.py 的区别：那个是给 Release 用的分组件资产，
这个是给「整台机器搬过去」用的单文件合并包。

**内容一律从 dist/components 里的组件 zip 复制**，不从 dist/pwnbox-sandbox
的源目录猜文件名——两处命名并不完全相同（源目录里是 vmlinuz-6.12-lts.info，
清单要的是 kernels/vmlinuz-6.12-lts.info），照源目录拼路径会静默漏文件。
"""

import argparse
import glob
import hashlib
import json
import os
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
ASSETS = os.path.join(SRC, "assets")
COMPONENTS = paths.COMPONENTS

STORE_THRESHOLD = 64 << 20  # 大文件不再压缩：tar 压不动多少，还慢
CHUNK = 8 << 20
FIXED_TIME = (1980, 1, 1, 0, 0, 0)


def human(n):
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"


def entry(name, stored):
    info = zipfile.ZipInfo(name, date_time=FIXED_TIME)
    info.compress_type = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
    info.external_attr = 0o644 << 16
    return info


def add_zip_entries(zf, src_zip):
    """把组件 zip 里的条目原样搬过来，返回 (条目数, 原始字节数)。"""
    count = 0
    total = 0
    with zipfile.ZipFile(src_zip) as zin:
        for info in zin.infolist():
            if info.is_dir():
                continue
            out = entry(info.filename, info.file_size > STORE_THRESHOLD)
            with zin.open(info) as fin, zf.open(out, "w") as fout:
                while True:
                    chunk = fin.read(CHUNK)
                    if not chunk:
                        break
                    fout.write(chunk)
            count += 1
            total += info.file_size
    return count, total


def add_file(zf, src, arc, stored=False):
    size = os.path.getsize(src)
    with open(src, "rb") as fin, zf.open(entry(arc, stored), "w") as fout:
        while True:
            chunk = fin.read(CHUNK)
            if not chunk:
                break
            fout.write(chunk)
    return size


def find_component(prefix):
    hits = sorted(glob.glob(os.path.join(COMPONENTS, f"pwnbox-{prefix}-*.zip")))
    return hits[-1] if hits else ""


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(CHUNK), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="0.1.1")
    ap.add_argument("--no-image", action="store_true", help="不打镜像（体积小很多，但不能做题）")
    ap.add_argument("--out", default="", help="输出路径，默认 out/bundle/pwnbox-offline-<ver>-win64.zip")
    args = ap.parse_args()

    manifest_path = os.path.join(COMPONENTS, "manifest.json")
    if not os.path.exists(manifest_path):
        sys.exit("缺少 out/components/manifest.json，先跑 make-release.py")
    paths.ensure(paths.BUNDLE)
    with open(manifest_path, encoding="utf-8") as f:
        manifest = json.load(f)

    out = args.out or os.path.join(
        paths.BUNDLE, f"pwnbox-offline-{args.version}-win64{'-noimage' if args.no_image else ''}.zip")
    t0 = time.time()
    print(f"输出：{out}")

    total = 0
    with zipfile.ZipFile(out, "w") as zf:
        for prefix, label in (("runtime", "运行时"), ("qemu", "QEMU"), ("kernel", "内核与 initramfs")):
            zp = find_component(prefix)
            if not zp:
                sys.exit(f"缺少组件包 {prefix}，先跑 make-release.py")
            n, size = add_zip_entries(zf, zp)
            total += size
            print(f"  {label:<12}{human(size):>10}  （{n} 个文件，来自 {os.path.basename(zp)}）")

        tar = os.path.join(ASSETS, "pwnbox-pwn-ubuntu24.oci.tar")
        if args.no_image:
            print("  工具链镜像      跳过（--no-image）")
        elif os.path.exists(tar):
            # 落地名要和 image 组件的 files[0].path 一致
            img = next((c for c in manifest["components"] if c["id"] == "image"), None)
            arc = "incoming/" + (img["files"][0]["path"] if img else "pwnbox-pwn-ubuntu24.oci.tar")
            total += add_file(zf, tar, arc, stored=True)
            print(f"  工具链镜像    {human(os.path.getsize(tar)):>10}")

    # 自检：清单里每个 zip 组件要求的文件都必须在包里，少一个就报错
    with zipfile.ZipFile(out) as zf:
        names = set(zf.namelist())
    missing = []
    for comp in manifest["components"]:
        if comp["kind"] != "zip":
            continue
        for f in comp["files"]:
            if f["path"] not in names:
                missing.append(f"{comp['id']}: {f['path']}")
    if missing:
        print("\n!! 离线包缺文件（清单要求但没打进包）：")
        for m in missing:
            print("   -", m)
        sys.exit(1)

    size = os.path.getsize(out)
    print("-" * 46)
    print(f"原始合计 {human(total)} → 压缩后 {human(size)}，耗时 {time.time() - t0:.0f}s")
    print(f"条目 {len(names)} 个，清单要求的文件全部在内（自检通过）")
    print(f"SHA256  {sha256(out)}")


if __name__ == "__main__":
    main()

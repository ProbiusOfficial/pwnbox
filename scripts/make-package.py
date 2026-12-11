#!/usr/bin/env python3
"""把 out/stage 打成学员分发包 zip（输出到 out/bundle/）。

- 顶层带 pwnbox-sandbox/ 目录，解压出来是一个干净文件夹（不会把文件洒在当前目录）
- 已经压缩过的格式（.img/.tar/.gz/.zst/.7z）直接 STORE，省时间也不增大体积
- 中文文件名走 UTF-8 标志位，避免 Windows 资源管理器解压出乱码

用法：
    python scripts/make-package.py            # 默认压缩等级 6
    python scripts/make-package.py --level 9
"""

import argparse
import hashlib
import os
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
OUT = os.path.join(paths.BUNDLE, "pwnbox-sandbox-win64.zip")
TOP = "pwnbox-sandbox"

STORE_EXT = (".img", ".tar", ".zst", ".gz", ".xz", ".7z", ".zip")


def sha256(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(8 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--level", type=int, default=6, help="deflate 压缩等级 1-9（默认 6）")
    args = ap.parse_args()

    if not os.path.isdir(SRC):
        sys.exit("缺少 " + SRC + "（先跑 python scripts/build.py runtime / app）")
    paths.ensure(paths.BUNDLE)

    files = []
    for base, dirs, names in os.walk(SRC):
        dirs.sort()
        for name in sorted(names):
            full = os.path.join(base, name)
            rel = os.path.relpath(full, SRC).replace(os.sep, "/")
            files.append((full, rel))

    t0 = time.time()
    with zipfile.ZipFile(OUT, "w", zipfile.ZIP_DEFLATED, compresslevel=args.level) as z:
        for full, rel in files:
            arc = TOP + "/" + rel
            ext = os.path.splitext(full)[1].lower()
            comp = zipfile.ZIP_STORED if ext in STORE_EXT else zipfile.ZIP_DEFLATED
            z.write(full, arc, compress_type=comp)

    size = os.path.getsize(OUT)
    print(f"[1/2] {OUT}\n      {len(files)} 个文件  {size/1048576:.0f} MB  耗时 {time.time()-t0:.0f}s")
    print(f"[2/2] SHA256 {sha256(OUT)}")


if __name__ == "__main__":
    main()

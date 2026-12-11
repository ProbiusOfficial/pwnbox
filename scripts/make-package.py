#!/usr/bin/env python3
"""把 out/stage 打成学员分发包 zip（输出到 out/bundle/）。

- 顶层带 pwnbox-sandbox/ 目录，解压出来是一个干净文件夹（不会把文件洒在当前目录）
- 已经压缩过的格式（.img/.tar/.gz/.zst/.7z）直接 STORE，省时间也不增大体积
- 中文文件名走 UTF-8 标志位，避免 Windows 资源管理器解压出乱码
- ZIP 元数据固定，重复构建得到相同字节；内容没变时直接复用已有包

用法：
    python scripts/make-package.py            # 默认压缩等级 6
    python scripts/make-package.py --level 9
"""

import argparse
import os
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
OUT = os.path.join(paths.BUNDLE, "pwnbox-sandbox-win64.zip")
TOP = "pwnbox-sandbox"

STORE_EXT = (".img", ".tar", ".zst", ".gz", ".xz", ".7z", ".zip")
TARGET_PLATFORM = "windows"
TARGET_ARCH = "amd64"


def sha256(path):
    return au.sha256_file(path)


def _validate_level(value):
    try:
        value = int(value)
    except (TypeError, ValueError):
        raise argparse.ArgumentTypeError("压缩等级必须在 1-9 之间")
    if value < 1 or value > 9:
        raise argparse.ArgumentTypeError("压缩等级必须在 1-9 之间")
    return value


def _content_records(files, hasher):
    records = []
    for full, rel in files:
        records.append({
            "path": rel,
            "size": os.path.getsize(full),
            "sha256": hasher.digest(full),
        })
    return records


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--level", type=_validate_level, default=6,
                    help="deflate 压缩等级 1-9（默认 6）")
    args = ap.parse_args()

    if not os.path.isdir(SRC):
        sys.exit("缺少 " + SRC + "（先跑 python scripts/build.py runtime / app）")
    paths.ensure(paths.BUNDLE, paths.STATE)

    files = au.iter_files(SRC)
    hasher = au.HashCache.load(paths.HASH_CACHE, root=ROOT,
                               platform=TARGET_PLATFORM,
                               arch=TARGET_ARCH)
    records = _content_records(files, hasher)
    records, removed = au.deduplicate_qemu_share(records, path_field="path")
    if removed:
        removed_paths = {item["path"] for item in removed}
        files = [(full, rel) for full, rel in files if rel not in removed_paths]
        print(f"      QEMU 固件去重：移除 {len(removed)} 个嵌套重复项，保留 qemu/share 根副本")
    key = au.artifact_key(
        "package",
        records,
        options={"level": args.level, "top": TOP, "format": 3},
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )
    cache = au.ArtifactCache(paths.ARTIFACT_CACHE, root=ROOT,
                             platform=TARGET_PLATFORM, arch=TARGET_ARCH)
    cached = cache.get("package", key, OUT, hasher=hasher.digest)
    if cached:
        hasher.save(paths.HASH_CACHE)
        print(f"[1/2] {OUT}\n      复用 {len(files)} 个文件  "
              f"{cached['size']/1048576:.0f} MB（内容键 {key[-12:]}）")
        print(f"[2/2] SHA256 {cached['sha256']}")
        return

    t0 = time.time()
    with au.atomic_zipfile(OUT, zipfile.ZIP_DEFLATED, args.level) as archive:
        for full, rel in files:
            arc = TOP + "/" + rel
            stored = os.path.splitext(full)[1].lower() in STORE_EXT
            au.write_zip_file(archive, full, arc, level=args.level, stored=stored)

    digest = hasher.digest(OUT)
    cache.put("package", key, OUT, digest)
    cache.save()
    hasher.save(paths.HASH_CACHE)
    size = os.path.getsize(OUT)
    print(f"[1/2] {OUT}\n      {len(files)} 个文件  {size/1048576:.0f} MB  耗时 {time.time()-t0:.0f}s")
    print(f"[2/2] SHA256 {digest}")


if __name__ == "__main__":
    main()

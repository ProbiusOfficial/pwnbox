#!/usr/bin/env python3
"""打一个「离线包」：一个 zip 里装齐运行时 + QEMU + 内核 + 镜像。

导出的这个包可以直接在应用里「导入离线包」，也可以手动解压——
解压出来的目录结构与 data/ 一致，放对位置程序就认。

    python scripts/make-offline.py
    python scripts/make-offline.py --no-image --out D:/tmp/lite.zip

和 make-release.py 的区别：那个是给 Release 用的分组件资产，
这个是给「整台机器搬过去」用的单文件合并包。
"""

import argparse
import os
import sys
import time
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "dist", "pwnbox-sandbox")
ASSETS = os.path.join(SRC, "assets")

# 大文件不再压缩：镜像 tar 内部已经是打包好的层，压不动多少，还慢
STORE_THRESHOLD = 64 << 20
CHUNK = 8 << 20


def human(n):
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"


def add_file(zf, src, arc, stored=False):
    """把一个文件写进 zip，返回字节数。"""
    mode = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
    info = zipfile.ZipInfo(arc, date_time=(1980, 1, 1, 0, 0, 0))
    info.compress_type = mode
    info.external_attr = 0o644 << 16
    size = os.path.getsize(src)
    with open(src, "rb") as fin, zf.open(info, "w") as fout:
        while True:
            chunk = fin.read(CHUNK)
            if not chunk:
                break
            fout.write(chunk)
    return size


def add_tree(zf, base, arcbase):
    count = 0
    for dirpath, _, files in os.walk(base):
        for name in sorted(files):
            src = os.path.join(dirpath, name)
            rel = os.path.relpath(src, base).replace("\\", "/")
            arc = f"{arcbase}/{rel}"
            stored = os.path.getsize(src) > STORE_THRESHOLD
            add_file(zf, src, arc, stored)
            count += 1
    return count


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="0.1.1")
    ap.add_argument("--no-image", action="store_true", help="不打镜像（体积小很多，但不能做题）")
    ap.add_argument("--out", default="", help="输出路径，默认 dist/pwnbox-offline-<ver>-win64.zip")
    args = ap.parse_args()

    for need in ("qemu", "assets"):
        if not os.path.isdir(os.path.join(SRC, need)):
            sys.exit(f"缺少源目录：{os.path.join(SRC, need)}（先跑一次 make-package.py）")

    out = args.out or os.path.join(
        ROOT, "dist", f"pwnbox-offline-{args.version}-win64{'-noimage' if args.no_image else ''}.zip")
    t0 = time.time()
    print(f"输出：{out}")

    total = 0
    with zipfile.ZipFile(out, "w") as zf:
        # 1. 运行时放根目录，导入时会自动挪进安装目录
        rt = os.path.join(SRC, "runtime_windows_amd64.exe")
        if os.path.exists(rt):
            n = add_file(zf, rt, "runtime_windows_amd64.exe")
            total += n
            print(f"  运行时        {human(n):>10}")
        else:
            print("  运行时        跳过（源目录里没有）")

        # 2. QEMU 整棵树
        n = add_tree(zf, os.path.join(SRC, "qemu"), "qemu")
        qsize = sum(os.path.getsize(os.path.join(d, f))
                    for d, _, fs in os.walk(os.path.join(SRC, "qemu")) for f in fs)
        total += qsize
        print(f"  QEMU          {human(qsize):>10}  （{n} 个文件）")

        # 3. 内核：文件名要改成程序认的目录结构
        img = os.path.join(ASSETS, "initramfs-6.12-lts-amd64.img")
        kv = os.path.join(ASSETS, "vmlinuz-6.12-lts-amd64")
        if os.path.exists(img):
            total += add_file(zf, img, "initramfs/initramfs-6.12-lts-amd64.img",
                              os.path.getsize(img) > STORE_THRESHOLD)
            bv = img + ".build-version"
            if os.path.exists(bv):
                add_file(zf, bv, "initramfs/initramfs-6.12-lts-amd64.img.build-version")
        if os.path.exists(kv):
            total += add_file(zf, kv, "kernels/vmlinuz-6.12-lts-amd64",
                              os.path.getsize(kv) > STORE_THRESHOLD)
            info = kv + ".info"
            if os.path.exists(info):
                add_file(zf, info, "kernels/vmlinuz-6.12-lts.info")
        # kernels/current 决定默认内核，缺了程序不知道用哪个
        cur = zipfile.ZipInfo("kernels/current", date_time=(1980, 1, 1, 0, 0, 0))
        cur.compress_type = zipfile.ZIP_STORED
        cur.external_attr = 0o644 << 16
        zf.writestr(cur, "6.12-lts")
        ksize = (os.path.getsize(img) if os.path.exists(img) else 0) + \
                (os.path.getsize(kv) if os.path.exists(kv) else 0)
        print(f"  内核与 initramfs {human(ksize):>10}")

        # 4. 镜像：最大的一块，压不动，直接 store
        tar = os.path.join(ASSETS, "pwnbox-pwn-ubuntu24.oci.tar")
        if args.no_image:
            print("  工具链镜像     跳过（--no-image）")
        elif os.path.exists(tar):
            total += add_file(zf, tar, "incoming/pwnbox-pwn-ubuntu24.oci.tar", stored=True)
            print(f"  工具链镜像    {human(os.path.getsize(tar)):>10}")
        else:
            print("  工具链镜像     缺失，导入后仍要做题前补装")

    size = os.path.getsize(out)
    print("-" * 46)
    print(f"原始合计 {human(total)} → 压缩后 {human(size)}，耗时 {time.time() - t0:.0f}s")
    print(f"SHA256  {hash_sha256(out)}")


def hash_sha256(path):
    import hashlib
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(CHUNK), b""):
            h.update(chunk)
    return h.hexdigest()


if __name__ == "__main__":
    main()

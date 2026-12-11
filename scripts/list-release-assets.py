# -*- coding: utf-8 -*-
"""列出要上传到 GitHub Release 的资产（每行一个路径，绝对路径）。

唯一来源是 out/state/artifacts.json（由 gen-sums.py 生成）——
以前这里和 upload-release.py 各维护一张文件名表，三处一改就漏资产。

    python scripts/list-release-assets.py --version 0.1.3
"""
import argparse
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT


def load_index():
    p = os.path.join(paths.STATE, "artifacts.json")
    if not os.path.isfile(p):
        sys.exit("缺少 out/state/artifacts.json，先跑 python scripts/build.py release <版本>")
    with open(p, encoding="utf-8") as f:
        idx = json.load(f)
    return idx.get("files", [])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="", help="只做标签提示，资产以 artifacts.json 为准")
    ap.add_argument("--with-bundle", action="store_true", help="顺带列出 out/bundle 里的离线包")
    args = ap.parse_args()

    items = load_index()
    if not items:
        sys.exit("artifacts.json 里没有资产")

    missing = []
    for it in items:
        p = it.get("path", "")
        if not os.path.isfile(p):
            missing.append(p)
            continue
        # 输出仓库相对路径（out/release/...），调用方（workflow 的 Test-Path / gh）
        # 都以仓库根为工作目录；绝对路径 gh 也收，但相对路径更好读。
        print(os.path.relpath(p, ROOT).replace(os.sep, "/"))

    if args.with_bundle:
        bdir = paths.BUNDLE
        if os.path.isdir(bdir):
            for name in sorted(os.listdir(bdir)):
                p = os.path.join(bdir, name)
                if os.path.isfile(p) and name.endswith(".zip"):
                    print(os.path.relpath(p, ROOT).replace(os.sep, "/"))

    for p in missing:
        print(f"warning: 缺少资产 {p}", file=sys.stderr)


if __name__ == "__main__":
    main()

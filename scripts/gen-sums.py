#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""生成 out/release/SHA256SUMS.txt 与 out/state/artifacts.json。

约定：**上传集合 = out/release/ 里的文件 + 工具链镜像**。
镜像 545MB 不复制，只在 manifest 里登记 source，这里按 source 补进索引。

artifacts.json 是唯一的上传索引 —— upload-release.py、list-release-assets.py、
CI 都读它，不再靠脚本里各写一张文件名表（以前三处表一改就漏资产）。

    python scripts/gen-sums.py --version 0.1.3
"""

import argparse
import hashlib
import io
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

SUMS_NAME = "SHA256SUMS.txt"


def sha(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for c in iter(lambda: f.read(8 << 20), b""):
            h.update(c)
    return h.hexdigest()


def kind_of(name, manifest):
    """按 manifest 归类；没登记的按后缀兜底。"""
    if name == "manifest.json":
        return "manifest"
    for comp in (manifest or {}).get("components", []):
        if comp.get("asset") == name:
            return "image" if comp.get("kind") == "file" else "component"
    for p in (manifest or {}).get("app", {}).get("patches", []):
        if p.get("asset") == name:
            return "patch"
    if name == (manifest or {}).get("app", {}).get("asset"):
        return "app"
    if "setup" in name:
        return "installer"
    return "file"


def collect(version):
    manifest = {}
    mp = os.path.join(paths.COMPONENTS, "manifest.json")
    if os.path.isfile(mp):
        with open(mp, encoding="utf-8") as f:
            manifest = json.load(f)

    paths.ensure(paths.RELEASE, paths.STATE)

    items = []
    for name in sorted(os.listdir(paths.RELEASE)):
        p = os.path.join(paths.RELEASE, name)
        if not os.path.isfile(p) or name == SUMS_NAME:
            continue
        items.append({
            "name": name,
            "path": p.replace(os.sep, "/"),
            "size": os.path.getsize(p),
            "sha256": sha(p),
            "kind": kind_of(name, manifest),
        })

    # 组件 zip 与差分补丁留在 out/components，不复制进 release（合计 130MB+）
    known = {it["name"] for it in items}
    for comp in manifest.get("components", []):
        if comp.get("kind") == "file":
            continue
        name = comp.get("asset") or ""
        p = os.path.join(paths.COMPONENTS, name)
        if not name or name in known or not os.path.isfile(p):
            continue
        items.append({
            "name": name,
            "path": p.replace(os.sep, "/"),
            "size": os.path.getsize(p),
            "sha256": comp.get("sha256") or sha(p),
            "kind": "component",
        })
        known.add(name)

    for patch in manifest.get("app", {}).get("patches", []):
        name = patch.get("asset") or ""
        p = os.path.join(paths.COMPONENTS, name)
        if not name or name in known or not os.path.isfile(p):
            continue
        items.append({
            "name": name,
            "path": p.replace(os.sep, "/"),
            "size": os.path.getsize(p),
            "sha256": patch.get("sha256") or sha(p),
            "kind": "patch",
        })
        known.add(name)

    # 工具链镜像：只登记 source，不复制（release 里没有它）
    for comp in manifest.get("components", []):
        if comp.get("kind") != "file":
            continue
        src = comp.get("source") or os.path.join(paths.STAGE, "assets", comp.get("asset", ""))
        src = src.replace("/", os.sep)
        if not os.path.isfile(src):
            print(f"      ! 镜像不在位：{comp.get('asset')}（{src}）")
            continue
        items.append({
            "name": comp.get("asset"),
            "path": src.replace(os.sep, "/"),
            "size": os.path.getsize(src),
            "sha256": comp.get("sha256") or sha(src),
            "kind": "image",
        })

    return items, manifest


def main():
    ap = argparse.ArgumentParser(description="生成 out/release/SHA256SUMS.txt 与上传索引")
    ap.add_argument("--version", default="", help="版本号（写进 artifacts.json）")
    args = ap.parse_args()

    items, manifest = collect(args.version)
    if not items:
        sys.exit("out/release 里没有可上传的资产，先跑 make-release.py / make-installer.py")

    lines = [f"{it['sha256']}  {it['name']}" for it in items]
    sums = os.path.join(paths.RELEASE, SUMS_NAME)
    io.open(sums, "w", encoding="utf-8", newline="\n").write("\n".join(lines) + "\n")

    # 校验清单本身也是上传资产（它不把自己写进自己）
    items.append({
        "name": SUMS_NAME,
        "path": sums.replace(os.sep, "/"),
        "size": os.path.getsize(sums),
        "sha256": sha(sums),
        "kind": "checksum",
    })

    idx = {
        "version": args.version or (manifest.get("app", {}) or {}).get("version", ""),
        "generated": manifest.get("generated", ""),
        "files": items,
    }
    idx_path = os.path.join(paths.STATE, "artifacts.json")
    with io.open(idx_path, "w", encoding="utf-8", newline="\n") as f:
        json.dump(idx, f, ensure_ascii=False, indent=2)
        f.write("\n")

    total = sum(it["size"] for it in items)
    print(f"上传集合：{len(items)} 个资产，共 {paths.human(total)}")
    for it in items:
        print(f"  {it['kind']:<10} {paths.human(it['size']):>9}  {it['name']}")
    print(f"\n校验清单 → {paths.rel(sums)}")
    print(f"上传索引 → {paths.rel(idx_path)}")


if __name__ == "__main__":
    main()

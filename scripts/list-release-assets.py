# -*- coding: utf-8 -*-
"""列出要上传到 GitHub Release 的资产（每行一个相对 dist/ 的路径）。

为什么单独成脚本：之前这段逻辑是塞在 release.yml 的 PowerShell here-string 里的，
而 `@'` 的内容顶格写会截断 YAML 的 `run: |` 块，导致工作流**语法错误**、
一触发就以 startup_failure 失败（run 里没有任何 job）。放到脚本里，
YAML 只剩一行调用，不会再被缩进坑到。
"""
import argparse
import json
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_DIST = os.path.join(ROOT, "dist")


def collect(dist, version):
    out = []
    manifest_path = os.path.join(dist, "components", "manifest.json")
    out.append(os.path.join("components", "manifest.json"))
    out.append(os.path.join("pwnbox-sandbox", "pwnbox.exe"))

    if os.path.isfile(manifest_path):
        with open(manifest_path, "r", encoding="utf-8") as f:
            m = json.load(f)
        for p in m.get("app", {}).get("patches", []):
            asset = p.get("asset")
            if asset:
                out.append(os.path.join("components", asset))
        for comp in m.get("components", []):
            asset = comp.get("asset")
            if not asset:
                continue
            if comp.get("kind") == "file":
                out.append(os.path.join("pwnbox-sandbox", "assets", asset))
            else:
                out.append(os.path.join("components", asset))
    else:
        print(f"warning: {manifest_path} 不存在，只上传主程序与安装器", file=sys.stderr)

    out.append(f"pwnbox-full-setup-{version}-win64.exe")
    out.append("SHA256SUMS.txt")
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", required=True)
    ap.add_argument("--dist", default=DEFAULT_DIST)
    args = ap.parse_args()

    missing = []
    for rel in collect(args.dist, args.version):
        path = os.path.join(args.dist, rel)
        if not os.path.exists(path):
            missing.append(rel)
            continue
        # 统一输出正斜杠，PowerShell 的 Test-Path 同样认
        print(rel.replace(os.sep, "/"))
    for rel in missing:
        print(f"warning: 缺少资产 {rel}", file=sys.stderr)


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 v0.1.1 的资产传到 GitHub Release。

token 从环境变量 GITHUB_TOKEN / GH_TOKEN 读，或用 --token-file 指向一个文件
（用完请自行删除，别提交进仓库）。

    python scripts/upload-release.py --version 0.1.1 --dry-run     # 只列清单
    python scripts/upload-release.py --version 0.1.1               # 真传

会做三件事：
  1. 没有该 tag 的 Release 就建一个（draft=False）
  2. 逐个上传资产，已存在同名且大小一致就跳过（可重复运行）
  3. 上传后回读 /releases 复核每个资产的 size
"""

import argparse
import hashlib
import json
import os
import sys
import time

try:
    import requests
except ImportError:
    sys.exit("需要 requests：pip install requests")

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = "ProbiusOfficial/pwnbox"
API = f"https://api.github.com/repos/{REPO}"

# (本地路径, Release 里的资产名) —— 资产名不能改，客户端按固定规则拼 URL
def collect_assets(version):
    manifest_path = os.path.join(ROOT, "dist", "components", "manifest.json")
    if not os.path.isfile(manifest_path):
        sys.exit("缺少 dist/components/manifest.json，请先运行 scripts/make-release.py")
    with open(manifest_path, "r", encoding="utf-8") as f:
        m = json.load(f)

    assets = [
        ("dist/components/manifest.json", "manifest.json"),
        ("dist/pwnbox-sandbox/pwnbox.exe", "pwnbox.exe"),
    ]
    for p in m.get("app", {}).get("patches", []):
        asset = p.get("asset", "")
        if asset:
            assets.append((f"dist/components/{asset}", asset))
    for comp in m.get("components", []):
        asset = comp.get("asset", "")
        if not asset:
            continue
        if comp.get("kind") == "file":
            assets.append((f"dist/pwnbox-sandbox/assets/{asset}", asset))
        else:
            assets.append((f"dist/components/{asset}", asset))

    assets.extend([
        (f"dist/pwnbox-full-setup-{version}-win64.exe", f"pwnbox-full-setup-{version}-win64.exe"),
        ("dist/SHA256SUMS.txt", "SHA256SUMS.txt"),
    ])
    optional = [
        (f"dist/pwnbox-offline-{version}-win64.zip", f"pwnbox-offline-{version}-win64.zip"),
    ]
    return assets, optional


def human(n):
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"


def token_from(args):
    if args.token_file:
        with open(args.token_file, encoding="utf-8") as f:
            return f.read().strip()
    for key in ("GITHUB_TOKEN", "GH_TOKEN"):
        if os.environ.get(key):
            return os.environ[key].strip()
    return ""


def session(tok):
    s = requests.Session()
    s.headers.update({
        "Authorization": f"Bearer {tok}",
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "User-Agent": "pwnbox-release-uploader",
    })
    return s


def ensure_release(s, version, notes):
    tag = f"v{version}"
    r = s.get(f"{API}/releases/tags/{tag}", timeout=30)
    if r.status_code == 200:
        rel = r.json()
        print(f"复用已有 Release {tag}（id {rel['id']}）")
        return rel
    if r.status_code != 404:
        sys.exit(f"查询 Release 失败：{r.status_code} {r.text[:200]}")

    body = {
        "tag_name": tag,
        "name": tag,
        "target_commitish": "main",
        "draft": False,
        "prerelease": False,
        "body": notes,
    }
    r = s.post(f"{API}/releases", json=body, timeout=60)
    if r.status_code not in (200, 201):
        sys.exit(f"创建 Release 失败：{r.status_code} {r.text[:300]}")
    rel = r.json()
    print(f"已创建 Release {tag}（id {rel['id']}）")
    return rel


def existing_assets(s, rel):
    r = s.get(f"{API}/releases/{rel['id']}/assets", timeout=30)
    if r.status_code != 200:
        return {}
    return {a["name"]: a for a in r.json()}


def sha_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for c in iter(lambda: f.read(8 << 20), b""):
            h.update(c)
    return h.hexdigest()


# 只比大小是会漏的：改几个字节但总长不变的 manifest/SHA256SUMS 会被误判为"已存在"，
# 于是新清单永远传不上去。有 digest 就按哈希比。
def same_content(asset, path):
    if asset["size"] != os.path.getsize(path):
        return False
    digest = (asset.get("digest") or "")
    if not digest.startswith("sha256:"):
        return True
    return digest.split(":", 1)[1].lower() == sha_file(path)


def upload(s, rel, path, name):
    size = os.path.getsize(path)
    url = rel["upload_url"].split("{")[0]
    with open(path, "rb") as f:
        r = s.post(url, params={"name": name}, data=f,
                   headers={"Content-Type": "application/octet-stream"},
                   timeout=3600)
    if r.status_code not in (200, 201):
        return False, f"{r.status_code} {r.text[:200]}"
    got = r.json().get("size", -1)
    if got != size:
        return False, f"上传后大小不一致：{got} != {size}"
    return True, ""


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="0.1.1")
    ap.add_argument("--token-file", default="")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--with-offline", action="store_true", help="顺带传 679MB 的离线整包")
    args = ap.parse_args()

    assets, optional = collect_assets(args.version)
    todo = list(assets)
    if args.with_offline:
        todo += optional

    missing = [p for p, _ in todo if not os.path.exists(os.path.join(ROOT, p))]
    if missing:
        sys.exit("缺文件：\n  " + "\n  ".join(missing))

    total = sum(os.path.getsize(os.path.join(ROOT, p)) for p, _ in todo)
    print(f"仓库 {REPO}，版本 v{args.version}，{len(todo)} 个资产，合计 {human(total)}")
    for p, n in todo:
        print(f"  {human(os.path.getsize(os.path.join(ROOT, p))):>10}  {n}")
    if args.dry_run:
        return

    tok = token_from(args)
    if not tok:
        sys.exit("没有 token：请设置 GITHUB_TOKEN，或用 --token-file 指定文件")

    s = session(tok)
    who = s.get("https://api.github.com/user", timeout=30)
    if who.status_code != 200:
        sys.exit(f"token 无效：{who.status_code} {who.text[:200]}")
    print(f"token 身份：{who.json().get('login')}")

    notes = (
        "程序本体与运行环境解耦，改界面只需约 0.8 MB 的差分补丁。\n\n"
        "- 只下主程序：`pwnbox.exe`（13 MB），首启在向导里按需下载组件\n"
        "- 全量安装器：`pwnbox-full-setup-0.1.1-win64.exe`（152 MB）\n"
        "- 组件：运行时 / QEMU / 内核 / 镜像，各自独立版本，可单独更新\n\n"
        "更新走 `manifest.json`（schema 3），资产名不要改。"
    )
    rel = ensure_release(s, args.version, notes)
    have = existing_assets(s, rel)

    ok = fail = skip = 0
    for p, name in todo:
        full = os.path.join(ROOT, p)
        size = os.path.getsize(full)
        if name in have and same_content(have[name], full):
            print(f"  跳过（远端内容已一致）    {name}")
            skip += 1
            continue
        if name in have:
            print(f"  删掉旧资产后重传  {name}")
            s.delete(f"{API}/releases/assets/{have[name]['id']}", timeout=30)
        print(f"  上传 {name}  {human(size)} …", end="", flush=True)
        t0 = time.time()
        good, err = upload(s, rel, full, name)
        if good:
            print(f" 完成（{time.time() - t0:.0f}s）")
            ok += 1
        else:
            print(f" 失败：{err}")
            fail += 1

    print("-" * 50)
    print(f"上传 {ok}，跳过 {skip}，失败 {fail}")
    print(f"https://github.com/{REPO}/releases/tag/v{args.version}")
    if fail:
        print("可以重复运行本脚本，已传的会跳过")
        sys.exit(1)


if __name__ == "__main__":
    main()

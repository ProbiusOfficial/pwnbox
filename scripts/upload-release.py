#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 out/release 的资产传到 GitHub Release。

资产清单读 out/state/artifacts.json（gen-sums.py 生成），不再由本脚本另维护一张表。

token 从环境变量 GITHUB_TOKEN / GH_TOKEN 读，或用 --token-file 指向一个文件
（用完请自行删除，别提交进仓库）。

    python scripts/upload-release.py --version 0.1.3 --dry-run     # 只列清单
    python scripts/upload-release.py --version 0.1.3               # 真传
"""

import argparse
import json
import os
import re
import sys
import time

try:
    import requests
except ImportError:  # dry-run 只需要标准库
    requests = None

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT
REPO = "ProbiusOfficial/pwnbox"
API = f"https://api.github.com/repos/{REPO}"


def _absolute_path(value):
    path = os.fspath(value)
    if not os.path.isabs(path):
        path = os.path.join(ROOT, path)
    return os.path.abspath(path)


def load_index(with_index=False):
    path = os.path.join(paths.STATE, "artifacts.json")
    if not os.path.isfile(path):
        sys.exit("缺少 out/state/artifacts.json，先跑 python scripts/build.py release <版本>")
    try:
        with open(path, "r", encoding="utf-8") as stream:
            index = json.load(stream)
    except (OSError, ValueError, TypeError) as exc:
        sys.exit("artifacts.json 无法解析：{}".format(exc))
    files = index.get("files", []) if isinstance(index, dict) else []
    if not isinstance(files, list) or not files:
        sys.exit("artifacts.json 里没有资产")
    result = []
    seen = set()
    for item in files:
        if not isinstance(item, dict) or not item.get("name") or not item.get("path"):
            sys.exit("artifacts.json 含有无效资产记录")
        try:
            name = au.normalize_rel(str(item["name"]))
        except ValueError as exc:
            sys.exit("artifacts.json 资产名非法：{}".format(exc))
        if name in seen:
            sys.exit("artifacts.json 资产重名：" + name)
        seen.add(name)
        record = dict(item)
        record["name"] = name
        result.append(record)
    return (result, index) if with_index else result


def optional_bundle(version):
    path = os.path.join(paths.BUNDLE, f"pwnbox-offline-{version}-win64.zip")
    if not os.path.isfile(path):
        return []
    digest = au.sha256_file(path)
    return [{
        "name": os.path.basename(path),
        "path": path,
        "size": os.path.getsize(path),
        "sha256": digest,
        "kind": "bundle",
    }]


def human(n):
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"


def token_from(args):
    if args.token_file:
        with open(args.token_file, encoding="utf-8") as stream:
            return stream.read().strip()
    for key in ("GITHUB_TOKEN", "GH_TOKEN"):
        if os.environ.get(key):
            return os.environ[key].strip()
    return ""


def session(token):
    if requests is None:
        sys.exit("需要 requests：pip install requests")
    client = requests.Session()
    client.headers.update({
        "Authorization": f"Bearer {token}",
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "User-Agent": "pwnbox-release-uploader",
    })
    return client


def ensure_release(client, version, notes):
    tag = f"v{version}"
    response = client.get(f"{API}/releases/tags/{tag}", timeout=30)
    if response.status_code == 200:
        release = response.json()
        print(f"复用已有 Release {tag}（id {release['id']}）")
        return release
    if response.status_code != 404:
        sys.exit(f"查询 Release 失败：{response.status_code} {response.text[:200]}")

    body = {
        "tag_name": tag,
        "name": tag,
        "target_commitish": "main",
        "draft": False,
        "prerelease": False,
        "body": notes,
    }
    response = client.post(f"{API}/releases", json=body, timeout=60)
    if response.status_code not in (200, 201):
        sys.exit(f"创建 Release 失败：{response.status_code} {response.text[:300]}")
    release = response.json()
    print(f"已创建 Release {tag}（id {release['id']}）")
    return release


def existing_assets(client, release):
    response = client.get(f"{API}/releases/{release['id']}/assets", timeout=30)
    if response.status_code != 200:
        return {}
    return {asset["name"]: asset for asset in response.json()}


def sha_file(path):
    return au.sha256_file(path)


# GitHub 未返回 digest 时不能只凭大小跳过；重新上传比静默保留旧内容安全。
def same_content(asset, path, local_digest=None):
    if asset["size"] != os.path.getsize(path):
        return False
    digest = (asset.get("digest") or "")
    if not digest.startswith("sha256:"):
        return False
    local = local_digest or sha_file(path)
    return digest.split(":", 1)[1].lower() == local.lower()


def upload(client, release, path, name):
    size = os.path.getsize(path)
    url = release["upload_url"].split("{")[0]
    with open(path, "rb") as stream:
        response = client.post(
            url,
            params={"name": name},
            data=stream,
            headers={"Content-Type": "application/octet-stream"},
            timeout=3600,
        )
    if response.status_code not in (200, 201):
        return False, f"{response.status_code} {response.text[:200]}"
    got = response.json().get("size", -1)
    if got != size:
        return False, f"上传后大小不一致：{got} != {size}"
    return True, ""


def _validate_items(items, version):
    validated = []
    seen = set()
    expected_installers = {
        "pwnbox-full-setup-{}-win64.exe".format(version),
        "pwnbox-full-setup-{}-darwin-amd64.zip".format(version),
        "pwnbox-full-setup-{}-darwin-arm64.zip".format(version),
        "pwnbox-full-setup-{}-linux-amd64.tar.gz".format(version),
    }
    for item in items:
        if not isinstance(item, dict):
            raise SystemExit("上传索引含有非对象资产")
        try:
            name = au.normalize_rel(str(item.get("name") or ""))
        except ValueError as exc:
            raise SystemExit("上传资产名无效：{}".format(exc))
        if name in seen:
            raise SystemExit("上传资产名重复：" + name)
        if item.get("kind") == "installer" and name not in expected_installers:
            raise SystemExit("上传索引含非当前版本安装器：" + name)
        seen.add(name)
        expected_size = item.get("size")
        expected_digest = str(item.get("sha256") or "").lower()
        if not isinstance(expected_size, int) or expected_size < 0:
            raise SystemExit("上传索引缺少有效 size：" + name)
        if not re.fullmatch(r"[0-9a-f]{64}", expected_digest):
            raise SystemExit("上传索引缺少有效 sha256：" + name)
        try:
            path = _absolute_path(item.get("path") or "")
            if not os.path.isfile(path):
                raise FileNotFoundError(path)
            actual_size = os.path.getsize(path)
            if expected_size is not None and int(expected_size) != actual_size:
                raise ValueError("文件大小不符")
            # Upload validation intentionally bypasses HashCache: every invocation
            # reads the current bytes before trusting the generated index.
            digest = au.sha256_file(path)
            if expected_digest and digest != expected_digest:
                raise ValueError("文件 SHA256 不符")
        except (OSError, ValueError, TypeError) as exc:
            raise SystemExit("资产 {} 无效：{}".format(name, exc))
        copy = dict(item)
        copy["name"] = name
        copy["path"] = path
        copy["size"] = actual_size
        copy["sha256"] = digest
        validated.append(copy)
    return validated


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="", help="版本号（默认使用 artifacts.json，兼容默认 0.1.1）")
    ap.add_argument("--token-file", default="")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--with-offline", action="store_true", help="顺带传 679MB 的离线整包")
    args = ap.parse_args()
    if args.version:
        try:
            au.validate_version(args.version)
        except ValueError as exc:
            ap.error(str(exc))

    index, index_data = load_index(with_index=True)
    index_version = str(index_data.get("version") or "")
    if index_version and args.version and index_version != args.version:
        sys.exit("artifacts.json 版本 {} 与 --version {} 不一致".format(
            index_version, args.version))
    version = args.version or index_version or "0.1.1"
    try:
        au.validate_version(version)
    except ValueError as exc:
        ap.error(str(exc))

    items = list(index)
    if args.with_offline:
        known_names = {str(item.get("name")) for item in items}
        for bundle in optional_bundle(version):
            if bundle["name"] not in known_names:
                items.append(bundle)
    items = _validate_items(items, version)

    total = sum(item["size"] for item in items)
    print(f"仓库 {REPO}，版本 v{version}，{len(items)} 个资产，合计 {human(total)}")
    for item in items:
        print(f"  {human(item['size']):>10}  {item['name']}")
    if args.dry_run:
        return

    token = token_from(args)
    if not token:
        sys.exit("没有 token：请设置 GITHUB_TOKEN，或用 --token-file 指定文件")

    client = session(token)
    who = client.get("https://api.github.com/user", timeout=30)
    if who.status_code != 200:
        sys.exit(f"token 无效：{who.status_code} {who.text[:200]}")
    print(f"token 身份：{who.json().get('login')}")

    notes = (
        "程序本体与运行环境解耦；Unix 瘦包用于日常更新，full setup 适合离线首装。\n\n"
        "- Windows：`pwnbox.exe` 或 `pwnbox-full-setup-<版本>-win64.exe`\n"
        "- macOS：`pwnbox-<版本>-darwin-<架构>.zip` 或对应 full setup\n"
        "- Linux：`pwnbox-<版本>-linux-amd64.tar.gz` 或对应 full setup\n"
        "- full setup 包含运行时、平台原生 QEMU、amd64 启动资产与 OCI 镜像\n"
        "- 组件仍可独立更新；全部资产以 `SHA256SUMS.txt` 校验\n\n"
        "更新走 `manifest.json`，资产名不要改。"
    )
    release = ensure_release(client, version, notes)
    have = existing_assets(client, release)

    ok = fail = skip = 0
    for item in items:
        full, name = item["path"], item["name"]
        size = item["size"]
        if name in have and same_content(have[name], full, item["sha256"]):
            print(f"  跳过（远端内容已一致）    {name}")
            skip += 1
            continue
        if name in have:
            print(f"  删掉旧资产后重传  {name}")
            response = client.delete(
                f"{API}/releases/assets/{have[name]['id']}", timeout=30
            )
            if response.status_code not in (200, 204):
                print(f"  删除失败：{response.status_code} {response.text[:120]}")
                fail += 1
                continue
        print(f"  上传 {name}  {human(size)} …", end="", flush=True)
        started = time.time()
        good, error = upload(client, release, full, name)
        if good:
            print(f" 完成（{time.time() - started:.0f}s）")
            ok += 1
        else:
            print(f" 失败：{error}")
            fail += 1

    print("-" * 50)
    print(f"上传 {ok}，跳过 {skip}，失败 {fail}")
    print(f"https://github.com/{REPO}/releases/tag/v{version}")
    if fail:
        print("可以重复运行本脚本，已传的会跳过")
        sys.exit(1)


if __name__ == "__main__":
    main()

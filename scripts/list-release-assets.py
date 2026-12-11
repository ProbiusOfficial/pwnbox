#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""列出要上传到 GitHub Release 的资产（每行一个仓库相对路径）。

唯一来源是 out/state/artifacts.json（由 gen-sums.py 生成）。索引之外的旧文件
不会被目录扫描带入；``--with-bundle`` 也只选择当前版本的精确离线包名。
"""
import argparse
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT


def load_index(with_index=False):
    path = os.path.join(paths.STATE, "artifacts.json")
    if not os.path.isfile(path):
        sys.exit("缺少 out/state/artifacts.json，先跑 python scripts/build.py release <版本>")
    try:
        with open(path, encoding="utf-8") as stream:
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


def _absolute_index_path(value):
    path = os.fspath(value)
    if not os.path.isabs(path):
        path = os.path.join(ROOT, path)
    return os.path.abspath(path)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="", help="校验 artifacts.json 的当前版本")
    ap.add_argument("--with-bundle", action="store_true", help="顺带列出当前版本的离线包")
    args = ap.parse_args()

    index, index_data = load_index(with_index=True)
    index_version = str(index_data.get("version") or "")
    if args.version and args.version != index_version:
        sys.exit("artifacts.json 版本 {} 与 --version {} 不一致".format(
            index_version, args.version))
    version = args.version or index_version
    if not version:
        sys.exit("artifacts.json 缺少 version")

    missing = []
    output = []
    emitted = set()
    for item in index:
        try:
            path = _absolute_index_path(item["path"])
        except (TypeError, ValueError, OSError):
            path = str(item.get("path") or "")
        if not path or not os.path.isfile(path):
            missing.append(path)
            continue
        expected_size = item.get("size")
        expected_digest = str(item.get("sha256") or "").lower()
        if expected_size is not None and int(expected_size) != os.path.getsize(path):
            sys.exit("资产大小已变化：" + item["name"])
        if expected_digest and au.sha256_file(path) != expected_digest:
            sys.exit("资产 SHA256 已变化：" + item["name"])
        output.append(os.path.relpath(path, ROOT).replace(os.sep, "/"))
        emitted.add(item["name"])

    if missing:
        sys.exit("缺少资产：\n  " + "\n  ".join(missing))

    if args.with_bundle and version:
        bundle_name = "pwnbox-offline-{}-win64.zip".format(version)
        bundle_path = os.path.join(paths.BUNDLE, bundle_name)
        if os.path.isfile(bundle_path) and bundle_name not in emitted:
            output.append(os.path.relpath(bundle_path, ROOT).replace(os.sep, "/"))

    for path in output:
        print(path)


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Generate SHA256SUMS.txt and the exact GitHub Release upload index.

Schema 3 is treated as the historical windows-amd64 channel. Schema 4 collects
references from every channel while retaining the top-level Windows mirror for
old clients. No release-directory glob is used.
"""

import argparse
import os
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

SUMS_NAME = "SHA256SUMS.txt"


def sha(path):
    return au.sha256_file(path)


def kind_of(name, manifest):
    for reference in au.manifest_references(manifest or {}):
        node = reference["node"]
        if node.get("asset") != name:
            continue
        if reference["type"] == "patch":
            return "patch"
        if reference["type"] == "app":
            return "app"
        if reference["type"] == "bundle":
            return "installer"
        return "image" if node.get("kind") == "file" else "component"
    return "manifest" if name == "manifest.json" else "file"


def _add(items, name, path, kind, channel, size=None, digest=None):
    name = au.normalize_rel(name)
    path = os.path.abspath(path)
    if name in items:
        old = items[name]
        if os.path.abspath(old["path"]) != path:
            raise ValueError("manifest 资产重名但路径不同: " + name)
        if kind != old["kind"]:
            raise ValueError("manifest 资产重名但类型不同: " + name)
        if size is not None and int(size) != old["size"]:
            raise ValueError("manifest 资产重名但大小不同: " + name)
        if digest and str(digest).lower() != old["sha256"].lower():
            raise ValueError("manifest 资产重名但哈希不同: " + name)
        if channel not in old["channels"]:
            old["channels"].append(channel)
            old["channels"].sort()
        return
    actual = au.verify_file(path, size=size, digest=digest)
    items[name] = {
        "name": name,
        "path": path.replace(os.sep, "/"),
        "size": os.path.getsize(path),
        "sha256": actual,
        "kind": kind,
        "channels": [channel],
    }


def _manifest_copy(path, source):
    if not os.path.isfile(path):
        raise ValueError("缺少发布清单副本: " + path)
    with open(path, "rb") as left, open(source, "rb") as right:
        if left.read() != right.read():
            raise ValueError("release/manifest.json 与组件清单不一致")
    return au.sha256_file(source), os.path.getsize(path)


def _effective_version(manifest, requested):
    versions = []
    for channel, app, _components in au.manifest_channels(manifest):
        version = str(app.get("version") or "")
        if not version:
            raise SystemExit("manifest channel {} 缺少 app.version".format(channel))
        versions.append((channel, version))
    if requested:
        mismatched = [(channel, version) for channel, version in versions
                      if version != requested]
        if mismatched:
            channel, version = mismatched[0]
            raise SystemExit(
                "--version {} 与 manifest channel {} app.version {} 不一致".format(
                    requested, channel, version
                )
            )
        return requested
    unique = sorted({version for _channel, version in versions})
    if len(unique) != 1:
        raise SystemExit("schema 4 channels 的 app.version 不一致，请显式统一发布版本")
    return unique[0]


def collect(version, with_context=False):
    manifest_path = os.path.join(paths.COMPONENTS, "manifest.json")
    manifest_available = os.path.isfile(manifest_path)
    if manifest_available:
        try:
            manifest = au.load_manifest(manifest_path)
        except (OSError, ValueError, TypeError) as exc:
            raise SystemExit("manifest.json 无法解析：{}".format(exc))
    else:
        # Legacy standalone CLI mode remains useful before make-release.py.
        manifest = {
            "schema": 3,
            "generated": "",
            "app": {"version": str(version or ""), "asset": "pwnbox.exe"},
            "components": [],
        }

    if manifest_available and int(manifest.get("schema", 0)) == 3:
        component_ids = {component.get("id")
                         for component in manifest.get("components", [])}
        if not {"runtime", "qemu", "kernel", "image"}.issubset(component_ids):
            raise SystemExit("schema 3 manifest 缺少完整 Windows 组件")

    effective_version = _effective_version(manifest, str(version or ""))
    if not effective_version and manifest_available:
        raise SystemExit("manifest 缺少 app.version，且未提供 --version")

    paths.ensure(paths.RELEASE, paths.STATE)
    items = {}
    if manifest_available:
        release_manifest = os.path.join(paths.RELEASE, "manifest.json")
        manifest_digest, manifest_size = _manifest_copy(release_manifest, manifest_path)
        items["manifest.json"] = {
            "name": "manifest.json",
            "path": os.path.abspath(release_manifest).replace(os.sep, "/"),
            "size": manifest_size,
            "sha256": manifest_digest,
            "kind": "manifest",
            "channels": [channel for channel, _app, _components
                         in au.manifest_channels(manifest)],
        }

    for reference in au.manifest_references(manifest):
        channel = reference["channel"]
        node = reference["node"]
        reference_type = reference["type"]
        asset = node.get("asset")
        try:
            if reference_type == "app":
                path = au.safe_join(paths.RELEASE, asset)
                kind = "app"
            elif reference_type == "patch":
                path = au.safe_join(paths.COMPONENTS, asset)
                kind = "patch"
            elif reference_type == "bundle":
                path = au.safe_join(paths.RELEASE, asset)
                kind = "installer"
            elif node.get("kind") == "file":
                source = node.get("source")
                path = (au.resolve_manifest_source(
                            source, os.path.join(paths.STAGE, "assets"))
                        if source else au.safe_join(
                            os.path.join(paths.STAGE, "assets"), asset
                        ))
                kind = "image"
            elif node.get("kind") == "zip":
                path = au.safe_join(paths.COMPONENTS, asset)
                kind = "component"
            else:
                raise ValueError("未知组件 kind: " + str(node.get("kind")))
            _add(items, asset, path, kind, channel,
                 size=node.get("size"), digest=node.get("sha256"))
        except (OSError, ValueError, TypeError) as exc:
            raise SystemExit("channel {} 资产 {} 无效：{}".format(
                channel, asset, exc))

    # image 组件的增量层包也是发布资产（app 用它在本地合成新镜像）。
    # 文件优先取 out/release，其次取组件/暂存目录（CI 各步骤清理口径不同）。
    layer_search_dirs = [
        paths.RELEASE,
        os.path.join(paths.OUT, "component-assets"),
        os.path.join(paths.STAGE, "assets"),
        paths.COMPONENTS,
    ]
    for channel, _app, components in au.manifest_channels(manifest):
        for node in components or []:
            inc = (node or {}).get("incremental") if isinstance(node, dict) else None
            if not isinstance(inc, dict) or not inc.get("asset"):
                continue
            layer_name = inc["asset"]
            layer_path = None
            for directory in layer_search_dirs:
                candidate = au.safe_join(directory, layer_name)
                if candidate and os.path.isfile(candidate):
                    layer_path = candidate
                    break
            if layer_path is None:
                layer_path = au.safe_join(paths.RELEASE, layer_name)
            try:
                _add(items, layer_name, layer_path, "image-layer", channel,
                     size=inc.get("size"), digest=inc.get("sha256"))
            except (OSError, ValueError, TypeError) as exc:
                raise SystemExit("channel {} 增量资产 {} 无效：{}".format(
                    channel, layer_name, exc))

    # The legacy Windows installer may have no manifest node. Select only the
    # exact current-version name; _add merges a matching bundles.full entry.
    channel_names = {channel for channel, _app, _components
                     in au.manifest_channels(manifest)}
    if "windows-amd64" in channel_names:
        installer_name = "pwnbox-full-setup-{}-win64.exe".format(effective_version)
        installer_path = os.path.join(paths.RELEASE, installer_name)
        if os.path.isfile(installer_path):
            _add(items, installer_name, installer_path, "installer",
                 "windows-amd64")

    ordered = [items[name] for name in sorted(items)]
    if with_context:
        return ordered, manifest, None, effective_version
    return ordered, manifest


def source_context():
    commit = os.environ.get("GITHUB_SHA", "").strip().lower()
    if not commit:
        result = subprocess.run(
            ["git", "rev-parse", "HEAD"], cwd=paths.ROOT,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        if result.returncode == 0:
            commit = result.stdout.strip().lower()
    ref = os.environ.get("GITHUB_REF", "").strip()
    if not ref:
        result = subprocess.run(
            ["git", "branch", "--show-current"], cwd=paths.ROOT,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        if result.returncode == 0:
            ref = result.stdout.strip()
    return commit, ref


def main():
    parser = argparse.ArgumentParser(
        description="生成 out/release/SHA256SUMS.txt 与上传索引"
    )
    parser.add_argument("--version", default="", help="当前发布版本")
    args = parser.parse_args()
    if args.version:
        try:
            au.validate_version(args.version)
        except ValueError as exc:
            parser.error(str(exc))

    items, manifest, _hasher, effective_version = collect(
        args.version, with_context=True
    )
    if not items:
        sys.exit("没有可上传的资产，先跑 make-release.py / make-installer.py")

    lines = ["{}  {}".format(item["sha256"], item["name"])
             for item in sorted(items, key=lambda item: item["name"])]
    sums = os.path.join(paths.RELEASE, SUMS_NAME)
    au.atomic_write_text(sums, "\n".join(lines) + "\n")
    items.append({
        "name": SUMS_NAME,
        "path": os.path.abspath(sums).replace(os.sep, "/"),
        "size": os.path.getsize(sums),
        "sha256": au.sha256_file(sums),
        "kind": "checksum",
        "channels": [channel for channel, _app, _components
                     in au.manifest_channels(manifest)],
    })
    items.sort(key=lambda item: item["name"])

    commit, source_ref = source_context()
    index = {
        "schema": 2,
        "version": effective_version,
        "generated": manifest.get("generated", ""),
        "commit": commit,
        "source_ref": source_ref,
        "channels": [channel for channel, _app, _components
                     in au.manifest_channels(manifest)],
        "files": items,
    }
    if int(manifest.get("schema", 0)) == 3:
        index["platform"] = "windows"
        index["arch"] = "amd64"
    index_path = os.path.join(paths.STATE, "artifacts.json")
    au.atomic_write_json(index_path, index)

    total = sum(item["size"] for item in items)
    print(f"上传集合：{len(items)} 个资产，共 {paths.human(total)}")
    for item in items:
        print(f"  {item['kind']:<10} {paths.human(item['size']):>9}  {item['name']}")
    print(f"\n校验清单 → {paths.rel(sums)}")
    print(f"上传索引 → {paths.rel(index_path)}")


if __name__ == "__main__":
    main()

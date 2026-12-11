#!/usr/bin/env python3
"""打一个「离线包」：一个 zip 里装齐运行时 + QEMU + 内核 + 镜像。

导出的这个包可以直接在应用里「导入离线包」，也可以手动解压——
解压出来的目录结构与 data/ 一致，放对位置程序就认。

    python scripts/make-offline.py
    python scripts/make-offline.py --no-image --out D:/tmp/lite.zip

内容一律从 out/components 里的、由 manifest.json 精确指定的组件 zip 复制，
不从 out/stage 的源目录猜文件名，也不从目录中挑一个“看起来最新”的文件。
"""

import argparse
import hashlib
import os
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
ASSETS = os.path.join(SRC, "assets")
COMPONENTS = paths.COMPONENTS

STORE_THRESHOLD = 64 << 20
STORE_EXT = (".img", ".tar", ".zst", ".gz", ".xz", ".7z", ".zip")
CHUNK = au.CHUNK_SIZE
FIXED_TIME = au.FIXED_ZIP_TIME
TARGET_PLATFORM = "windows"
TARGET_ARCH = "amd64"


def human(n):
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"


def entry(name, stored):
    """保留旧函数接口，返回固定元数据的 ZIP 条目。"""
    return au.zip_info(
        name,
        zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED,
        mode=0o644,
    )


def _load_manifest():
    path = os.path.join(COMPONENTS, "manifest.json")
    if not os.path.isfile(path):
        raise SystemExit("缺少 out/components/manifest.json，先跑 make-release.py")
    try:
        return au.load_manifest(path)
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("manifest.json 无法解析：{}".format(exc))


def _component_path(manifest, prefix, hasher=None):
    component_id = {"runtime": "runtime", "qemu": "qemu", "kernel": "kernel"}.get(prefix)
    if not component_id:
        return ""
    try:
        return au.manifest_component_path(
            manifest, component_id, COMPONENTS, hasher=hasher,
            platform=TARGET_PLATFORM, arch=TARGET_ARCH,
        )
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("组件 {} 无效：{}".format(component_id, exc))


def find_component(prefix, manifest=None, hasher=None):
    """按 manifest 的组件 ID 返回精确资产路径，不使用 glob。"""
    manifest = manifest if manifest is not None else _load_manifest()
    return _component_path(manifest, prefix, hasher)


def add_zip_entries(zf, src_zip, seen=None, records=None):
    """Copy all members, or exactly the supplied manifest ``files`` records."""
    count = 0
    total = 0
    seen = seen if seen is not None else set()
    with zipfile.ZipFile(src_zip) as zin:
        members = {}
        for info in zin.infolist():
            if info.is_dir():
                continue
            name = au.normalize_rel(info.filename)
            if name in members:
                raise ValueError("组件 ZIP 条目重复: " + name)
            members[name] = info

        if records is None:
            selected = [(name, None) for name in sorted(members)]
        else:
            if not records:
                raise ValueError("组件缺少 files 清单")
            selected = []
            manifest_names = set()
            for record in records:
                if not isinstance(record, dict):
                    raise ValueError("组件 files 含有非对象节点")
                name = au.normalize_rel(record.get("path") or "")
                if name in manifest_names:
                    raise ValueError("组件 files 条目重复: " + name)
                manifest_names.add(name)
                if name not in members:
                    raise ValueError("组件 ZIP 缺少清单条目: " + name)
                selected.append((name, record))
            selected.sort(key=lambda item: item[0])

        for name, record in selected:
            if name in seen:
                raise ValueError("离线包条目重复: " + name)
            seen.add(name)
            info = members[name]
            stored = (info.file_size > STORE_THRESHOLD or
                      name.lower().endswith(STORE_EXT) or
                      info.compress_type == zipfile.ZIP_STORED or
                      (info.file_size and info.compress_size >= info.file_size * 95 // 100))
            compression = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
            output_info = au.zip_info(name, compression, mode=0o644)
            output_info._compresslevel = None if stored else 6
            digest = hashlib.sha256()
            written = 0
            with zin.open(info, "r") as source, zf.open(output_info, "w", force_zip64=True) as target:
                while True:
                    chunk = source.read(CHUNK)
                    if not chunk:
                        break
                    digest.update(chunk)
                    target.write(chunk)
                    written += len(chunk)
            if record is not None:
                if record.get("size") is not None and int(record["size"]) != written:
                    raise ValueError("组件条目大小不符: " + name)
                expected = str(record.get("sha256") or "").lower()
                if expected and digest.hexdigest() != expected:
                    raise ValueError("组件条目 SHA256 不符: " + name)
            count += 1
            total += written
    return count, total


def add_file(zf, src, arc, stored=False):
    size = os.path.getsize(src)
    au.write_zip_file(zf, src, arc, level=6, stored=stored, mode=0o644)
    return size


def _image_source(manifest, hasher):
    component = au.component_for_target(
        manifest, "image", TARGET_PLATFORM, TARGET_ARCH
    )
    if not component:
        raise SystemExit("manifest 缺少 image 组件")
    source = component.get("source")
    if source:
        path = au.resolve_manifest_source(source, ASSETS)
    else:
        path = au.safe_join(ASSETS, component.get("asset") or "")
    try:
        au.verify_file(path, component.get("size"), component.get("sha256"),
                       hasher=hasher)
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("镜像资产无效：{}".format(exc))
    return component, path


def _input_records(manifest, no_image):
    ids = ["runtime", "qemu", "kernel"]
    if not no_image:
        ids.append("image")
    return au.manifest_records(
        manifest, ids, platform=TARGET_PLATFORM, arch=TARGET_ARCH
    )


def sha256(path):
    return au.sha256_file(path)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", default="0.1.1")
    ap.add_argument("--no-image", action="store_true", help="不打镜像（体积小很多，但不能做题）")
    ap.add_argument("--out", default="", help="输出路径，默认 out/bundle/pwnbox-offline-<ver>-win64.zip")
    args = ap.parse_args()
    try:
        au.validate_version(args.version)
    except ValueError as exc:
        ap.error(str(exc))

    manifest = _load_manifest()
    app, _components, _available = au.manifest_target(
        manifest, TARGET_PLATFORM, TARGET_ARCH
    )
    if app.get("version") != args.version:
        raise SystemExit("manifest app.version {} 与离线包版本 {} 不一致".format(
            app.get("version"), args.version
        ))
    paths.ensure(paths.BUNDLE, paths.STATE)
    out = os.path.abspath(args.out) if args.out else os.path.join(
        paths.BUNDLE,
        f"pwnbox-offline-{args.version}-win64{'-noimage' if args.no_image else ''}.zip",
    )
    os.makedirs(os.path.dirname(out) or ".", exist_ok=True)

    hasher = au.HashCache.load(paths.HASH_CACHE, root=ROOT,
                               platform=TARGET_PLATFORM,
                               arch=TARGET_ARCH)
    # Resolve and verify every manifest reference before consulting the output
    # cache; a stale output must not hide a missing/corrupt current asset.
    selected_components = {}
    component_paths = {}
    for prefix in ("runtime", "qemu", "kernel"):
        component = au.component_for_target(
            manifest, prefix, TARGET_PLATFORM, TARGET_ARCH
        )
        if not component:
            raise SystemExit("manifest 缺少目标组件: " + prefix)
        selected_components[prefix] = component
        component_paths[prefix] = _component_path(manifest, prefix, hasher)
    image_info = None if args.no_image else _image_source(manifest, hasher)

    artifact_cache = au.ArtifactCache(paths.ARTIFACT_CACHE, root=ROOT,
                                      platform=TARGET_PLATFORM,
                                      arch=TARGET_ARCH)
    content = {
        "manifest": _input_records(manifest, args.no_image),
        "app_version": args.version,
    }
    key = au.artifact_key(
        "offline",
        content,
        options={"no_image": bool(args.no_image), "format": 3},
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )
    cached = artifact_cache.get("offline", key, out, hasher=hasher)
    if cached:
        hasher.save(paths.HASH_CACHE)
        print(f"输出：{out}")
        print(f"  复用已有离线包（内容键 {key[-12:]}）")
        print(f"SHA256  {cached['sha256']}")
        return

    t0 = time.time()
    print(f"输出：{out}")
    total = 0
    seen = set()
    with au.atomic_zipfile(out, zipfile.ZIP_DEFLATED, 6) as zf:
        for prefix, label in (("runtime", "运行时"),
                              ("qemu", "QEMU"),
                              ("kernel", "内核与 initramfs")):
            component_zip = component_paths[prefix]
            count, size = add_zip_entries(
                zf, component_zip, seen,
                records=selected_components[prefix].get("files") or [],
            )
            total += size
            print(f"  {label:<12}{human(size):>10}  （{count} 个文件，来自 {os.path.basename(component_zip)}）")

        if args.no_image:
            print("  工具链镜像      跳过（--no-image）")
        else:
            component, tar = image_info
            files = component.get("files") or []
            if not files or not files[0].get("path"):
                raise SystemExit("image 组件缺少 files[0].path")
            arc = "incoming/" + au.normalize_rel(files[0]["path"])
            if arc in seen:
                raise SystemExit("离线包条目重复: " + arc)
            seen.add(arc)
            total += add_file(zf, tar, arc, stored=True)
            print(f"  工具链镜像    {human(os.path.getsize(tar)):>10}")

    with zipfile.ZipFile(out) as archive:
        infos = {info.filename: info for info in archive.infolist()
                 if not info.is_dir()}
        names = set(infos)
    missing = []
    for component in selected_components.values():
        for item in component.get("files", []):
            if item.get("path") not in names:
                missing.append("{}: {}".format(component.get("id"), item.get("path")))
    if missing:
        print("\n!! 离线包缺文件（清单要求但没打进包）：")
        for item in missing:
            print("   -", item)
        raise SystemExit(1)

    digest = hasher.digest(out)
    artifact_cache.put("offline", key, out, digest)
    artifact_cache.save()
    hasher.save(paths.HASH_CACHE)
    size = os.path.getsize(out)
    print("-" * 46)
    print(f"原始合计 {human(total)} → 压缩后 {human(size)}，耗时 {time.time() - t0:.0f}s")
    print(f"条目 {len(names)} 个，清单要求的文件全部在内（自检通过）")
    print(f"SHA256  {digest}")


if __name__ == "__main__":
    main()

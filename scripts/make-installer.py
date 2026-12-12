#!/usr/bin/env python3
"""把分发包打成单文件安装器（产物进 out/release）。

产物 = pwnbox.exe 原始字节 + payload.zip + 尾部标记：
    <exe><zip>\nPWNBOX-PAYLOAD-V1:<zip 偏移>\n

程序启动时读尾部标记自解包到临时目录再走安装向导，不依赖 7z SFX 之类的第三方模块，
也不会被误认成自解压壳。

有 manifest 时，payload 的组件条目按 manifest 精确选择；没有 manifest 时保留旧版
stage 白名单回退。payload 直接从 out/stage 读取，不创建全量中间副本。

用法：
    python scripts/make-installer.py --version 0.1.3
    python scripts/make-installer.py --version 0.1.3 --keep   # 保留 payload.zip
"""

import argparse
import hashlib
import os
import re
import shutil
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT
DIST = paths.STAGE
ASSETS = os.path.join(DIST, "assets")
OUT = paths.RELEASE

PAYLOAD_FILES = ["pwnbox.exe", "runtime_windows_amd64.exe", "LICENSE", "NOTICE"]
OPTIONAL_PAYLOAD_FILES = ["使用说明.txt"]
PAYLOAD_DIRS = ["qemu"]
ASSET_FILES = [
    "initramfs-6.12-lts-amd64.img",
    "initramfs-6.12-lts-amd64.img.build-version",
    "vmlinuz-6.12-lts-amd64",
    "vmlinuz-6.12-lts.info",
]

STORE_EXT = (".img", ".zst", ".tar", ".gz", ".xz", ".7z", ".zip")
MARKER = b"\nPWNBOX-PAYLOAD-V1:"
VERSION = "0.1.1"
TARGET_PLATFORM = "windows"
TARGET_ARCH = "amd64"


def _validate_level(value):
    try:
        value = int(value)
    except (TypeError, ValueError):
        raise argparse.ArgumentTypeError("压缩等级必须在 1-9 之间")
    if value < 1 or value > 9:
        raise argparse.ArgumentTypeError("压缩等级必须在 1-9 之间")
    return value


def _validate_version(value):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]*", value):
        raise argparse.ArgumentTypeError("版本号含有非法路径字符")
    return value


def _manifest_path():
    return os.path.join(paths.COMPONENTS, "manifest.json")


def _load_manifest():
    path = _manifest_path()
    if not os.path.isfile(path):
        return None
    try:
        return au.load_manifest(path)
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("manifest.json 无法解析：{}".format(exc))


def _add_entry(entries, seen, source, arc):
    arc = au.normalize_rel(arc)
    if arc in seen:
        raise SystemExit("payload 条目重复: " + arc)
    if not os.path.isfile(source):
        raise SystemExit("缺少 payload 文件: " + source)
    seen.add(arc)
    entries.append((source, arc))


def _component_member_entries(manifest, component_id, hasher, mapper):
    component = au.component_for_target(
        manifest, component_id, TARGET_PLATFORM, TARGET_ARCH
    )
    if not component or component.get("kind") != "zip":
        raise SystemExit("manifest 缺少 zip 组件: " + component_id)
    try:
        archive = au.manifest_component_path(
            manifest, component_id, paths.COMPONENTS, hasher=hasher,
            platform=TARGET_PLATFORM, arch=TARGET_ARCH,
        )
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("组件 {} 无效：{}".format(component_id, exc))

    records = {}
    component_files = component.get("files") or []
    if not component_files:
        raise SystemExit("组件 {} 缺少 files 清单".format(component_id))
    for record in component_files:
        try:
            name = au.normalize_rel(record.get("path") or "")
        except (ValueError, TypeError) as exc:
            raise SystemExit("组件 {} 条目路径异常：{}".format(component_id, exc))
        if name in records:
            raise SystemExit("组件 {} 清单条目重复：{}".format(component_id, name))
        records[name] = record

    with zipfile.ZipFile(archive) as source_archive:
        members = {}
        for info in source_archive.infolist():
            if info.is_dir():
                continue
            try:
                name = au.normalize_rel(info.filename)
            except ValueError as exc:
                raise SystemExit("组件 {} ZIP 条目异常：{}".format(component_id, exc))
            if name in members:
                raise SystemExit("组件 {} ZIP 条目重复：{}".format(component_id, name))
            members[name] = info
        result = []
        for name, record in sorted(records.items()):
            info = members.get(name)
            if info is None:
                raise SystemExit("组件 {} ZIP 缺少清单条目：{}".format(component_id, name))
            expected_size = record.get("size")
            expected_digest = str(record.get("sha256") or "").lower()
            if not isinstance(expected_size, int) or expected_size != info.file_size:
                raise SystemExit("组件 {} 条目大小不符：{}".format(component_id, name))
            if not re.fullmatch(r"[0-9a-f]{64}", expected_digest):
                raise SystemExit("组件 {} 条目 SHA256 无效：{}".format(component_id, name))
            digest = hashlib.sha256()
            with source_archive.open(info, "r") as source:
                while True:
                    chunk = source.read(au.CHUNK_SIZE)
                    if not chunk:
                        break
                    digest.update(chunk)
            if digest.hexdigest() != expected_digest:
                raise SystemExit("组件 {} 条目 SHA256 不符：{}".format(component_id, name))
            mapped = mapper(name)
            if mapped is None:
                continue
            result.append((archive, info.filename, mapped,
                           info.file_size, expected_digest))
        return result


def _required_file_metadata(record, label):
    size = record.get("size")
    if not isinstance(size, int) or isinstance(size, bool) or size < 0:
        raise ValueError(label + " size 必须是非负整数")
    digest = record.get("sha256")
    if not isinstance(digest, str) or re.fullmatch(r"[0-9a-f]{64}", digest) is None:
        raise ValueError(label + " SHA256 无效")
    return size, digest


def _image_file_entry(manifest, hasher=None):
    component = au.component_for_target(
        manifest, "image", TARGET_PLATFORM, TARGET_ARCH
    )
    if not component:
        raise SystemExit("manifest 缺少 image 组件")
    if component.get("kind") != "file":
        raise SystemExit("manifest image 组件 kind 必须是 file")

    records = component.get("files")
    if (not isinstance(records, list) or len(records) != 1 or
            not isinstance(records[0], dict)):
        raise SystemExit("manifest image 组件 files 必须恰有一项")

    try:
        component_size, component_digest = _required_file_metadata(
            component, "manifest image 组件"
        )
        record_size, record_digest = _required_file_metadata(
            records[0], "manifest image 条目"
        )
        if (record_size != component_size or
                record_digest != component_digest):
            raise ValueError("manifest image 组件与条目 size/SHA256 不一致")
        record_path = au.normalize_rel(records[0].get("path") or "")
        arc = au.normalize_rel("assets/" + record_path.rsplit("/", 1)[-1])
        source_value = component.get("source")
        if source_value:
            source = au.resolve_manifest_source(source_value, ASSETS)
        else:
            asset = component.get("asset")
            if not asset:
                raise ValueError("manifest image 组件缺少 asset/source")
            source = au.safe_join(ASSETS, asset)
        au.verify_file(
            source, component_size, component_digest, hasher=hasher
        )
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("manifest image 组件无效：{}".format(exc))
    return source, arc


def _manifest_entries(manifest, hasher=None):
    """按 manifest 精确构造安装器 payload，包括 ZIP 成员和镜像文件。"""
    entries = []
    seen = set()
    app, _components, _available = au.manifest_target(
        manifest, TARGET_PLATFORM, TARGET_ARCH
    )
    if app.get("asset") != "pwnbox.exe":
        raise SystemExit("Windows 安装器要求 manifest app.asset=pwnbox.exe")
    app_path = os.path.join(DIST, "pwnbox.exe")
    try:
        au.verify_file(app_path, app.get("size"), app.get("sha256"), hasher=hasher)
    except (OSError, ValueError, TypeError) as exc:
        raise SystemExit("manifest app 资产无效：{}".format(exc))
    _add_entry(entries, seen, app_path, "pwnbox.exe")
    for name in ("LICENSE", "NOTICE"):
        _add_entry(entries, seen, os.path.join(DIST, name), name)
    for name in OPTIONAL_PAYLOAD_FILES:
        source = os.path.join(DIST, name)
        if os.path.isfile(source):
            _add_entry(entries, seen, source, name)

    entries.extend(_component_member_entries(
        manifest, "runtime", hasher, lambda name: name
    ))
    def qemu_arc(name):
        if not name.startswith("qemu/"):
            raise SystemExit("qemu 组件条目路径异常: " + name)
        return name

    entries.extend(_component_member_entries(manifest, "qemu", hasher, qemu_arc))

    def kernel_arc(name):
        if name == "kernels/current":
            return None
        if not (name.startswith("initramfs/") or name.startswith("kernels/")):
            raise SystemExit("kernel 组件条目路径异常: " + name)
        return "assets/" + name.rsplit("/", 1)[1]

    entries.extend(_component_member_entries(manifest, "kernel", hasher, kernel_arc))

    image_source, image_arc = _image_file_entry(manifest, hasher)
    _add_entry(entries, seen, image_source, image_arc)

    # Component members were checked for duplicates within each archive; check
    # mapped names once more after combining every component.
    combined = set()
    for entry in entries:
        arc = entry[1] if len(entry) == 2 else entry[2]
        arc = au.normalize_rel(arc)
        if arc in combined:
            raise SystemExit("payload 条目重复: " + arc)
        combined.add(arc)
    return entries


def _fallback_entries(hasher):
    """没有 manifest 时保留旧白名单，并复用同一 QEMU 安全去重规则。"""
    entries = []
    seen = set()
    for name in PAYLOAD_FILES:
        source = os.path.join(DIST, name)
        if not os.path.isfile(source):
            raise SystemExit(f"缺少 {name}，先跑 python scripts/build.py app --version <ver> / runtime")
        _add_entry(entries, seen, source, name)
    for name in OPTIONAL_PAYLOAD_FILES:
        source = os.path.join(DIST, name)
        if os.path.isfile(source):
            _add_entry(entries, seen, source, name)
    for name in PAYLOAD_DIRS:
        base = os.path.join(DIST, name)
        if not os.path.isdir(base):
            raise SystemExit(f"缺少目录 {name}/，请先把分发包放进 out/stage")
        qemu_records = []
        for source, rel in au.iter_files(base):
            arc = os.path.relpath(source, DIST).replace(os.sep, "/")
            qemu_records.append({
                "arc": arc,
                "source": source,
                "size": os.path.getsize(source),
                "sha256": (hasher.digest(source) if hasher else au.sha256_file(source)),
            })
        qemu_records, removed = au.deduplicate_qemu_share(qemu_records)
        if removed:
            print(f"      QEMU 固件去重：回退路径移除 {len(removed)} 个嵌套重复项")
        for record in qemu_records:
            _add_entry(entries, seen, record["source"], record["arc"])
    for name in ASSET_FILES:
        source = os.path.join(DIST, "assets", name)
        if not os.path.isfile(source):
            raise SystemExit(f"缺少 assets/{name}")
        _add_entry(entries, seen, source, "assets/" + name)

    try:
        image_names = sorted(
            name for name in os.listdir(ASSETS) if name.endswith(".oci.tar")
        ) if os.path.isdir(ASSETS) else []
    except OSError as exc:
        raise SystemExit("无法读取 assets 镜像列表：{}".format(exc))
    if len(image_names) > 1:
        raise SystemExit(
            "fallback assets/*.oci.tar 必须恰有一项，实际 {} 项".format(
                len(image_names)
            )
        )
    if image_names:
        try:
            image_source = au.safe_join(ASSETS, image_names[0])
        except (OSError, ValueError, TypeError) as exc:
            raise SystemExit("fallback 镜像路径异常：{}".format(exc))
        if not os.path.isfile(image_source):
            raise SystemExit("fallback 镜像不是文件: " + image_source)
        _add_entry(
            entries, seen, image_source, "assets/" + image_names[0]
        )
    return entries


def payload_entries(hasher=None, expected_version=None):
    """返回 [(源文件, zip 内路径)]，优先使用 manifest 的精确文件集合。"""
    manifest = _load_manifest()
    if manifest is not None:
        app, _components, _available = au.manifest_target(
            manifest, TARGET_PLATFORM, TARGET_ARCH
        )
        if expected_version and app.get("version") != expected_version:
            raise SystemExit("manifest app.version {} 与安装器版本 {} 不一致".format(
                app.get("version"), expected_version
            ))
        return _manifest_entries(manifest, hasher)
    return _fallback_entries(hasher)


def _entry_arc(entry):
    return entry[1] if len(entry) == 2 else entry[2]


def _entry_size(entry):
    if len(entry) == 2:
        return os.path.getsize(entry[0])
    return int(entry[3])


def build_payload_zip(entries, archive, level):
    """以固定元数据写 payload.zip，并原子替换目标。"""
    seen = set()
    ordered = sorted(entries, key=lambda entry: au.normalize_rel(_entry_arc(entry)))
    archives = {}
    try:
        with au.atomic_zipfile(archive, zipfile.ZIP_DEFLATED, level) as zf:
            for entry in ordered:
                arc = au.normalize_rel(_entry_arc(entry))
                if arc in seen:
                    raise ValueError("payload 条目重复: " + arc)
                seen.add(arc)
                if len(entry) == 2:
                    source = entry[0]
                    stored = source.lower().endswith(STORE_EXT)
                    au.write_zip_file(zf, source, arc, level=level, stored=stored)
                    continue
                source_zip, member, _arc, size, _digest = entry
                source_archive = archives.get(source_zip)
                if source_archive is None:
                    source_archive = zipfile.ZipFile(source_zip)
                    archives[source_zip] = source_archive
                info = source_archive.getinfo(member)
                stored = (arc.lower().endswith(STORE_EXT) or size > 64 << 20 or
                          info.compress_type == zipfile.ZIP_STORED or
                          (info.file_size and info.compress_size >= info.file_size * 95 // 100))
                au.copy_zip_entry(zf, source_archive, info, arcname=arc,
                                  level=level, stored=stored)
    finally:
        for source_archive in archives.values():
            source_archive.close()


def _payload_records(entries, hasher):
    records = []
    for entry in sorted(entries, key=lambda item: _entry_arc(item)):
        arc = _entry_arc(entry)
        if len(entry) == 2:
            source = entry[0]
            digest = hasher.digest(source)
            size = os.path.getsize(source)
        else:
            _source_zip, _member, _arc, size, digest = entry
        records.append({"path": arc, "size": size, "sha256": digest})
    return records


def _record_full_bundle(setup_path, version):
    manifest = _load_manifest()
    if manifest is None or int(manifest.get("schema", 0)) != 4:
        return None
    channels = manifest.get("channels")
    windows = channels.get("windows-amd64") if isinstance(channels, dict) else None
    if not isinstance(windows, dict):
        raise SystemExit("schema 4 manifest 缺少 windows-amd64 channel")
    app = windows.get("app") or {}
    if (app.get("version"), app.get("asset")) != (version, "pwnbox.exe"):
        raise SystemExit("Windows full installer 与 channel app 版本不一致")
    setup_path = os.path.abspath(setup_path)
    if not os.path.isfile(setup_path) or os.path.islink(setup_path):
        raise SystemExit("Windows full installer 不是 regular file")
    bundles = windows.get("bundles") or {}
    if not isinstance(bundles, dict):
        raise SystemExit("windows-amd64 bundles 必须是对象")
    bundle = {
        "version": version,
        "asset": os.path.basename(setup_path),
        "size": os.path.getsize(setup_path),
        "sha256": au.sha256_file(setup_path),
        "format": "exe",
        "updateMode": "manual",
        "includes": ["app", "runtime", "qemu", "kernel", "image"],
    }
    bundles["full"] = bundle
    windows["bundles"] = bundles
    au.atomic_write_json(_manifest_path(), manifest)
    paths.ensure(paths.RELEASE)
    au.atomic_copy_file(_manifest_path(), os.path.join(paths.RELEASE, "manifest.json"))
    return bundle


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--version", type=_validate_version, default=VERSION,
                    help=f"安装包版本号（默认 {VERSION}）")
    ap.add_argument("--level", type=_validate_level, default=6,
                    help="zip 压缩等级 1-9（默认 6）")
    ap.add_argument("--keep", action="store_true", help="保留 out/state/payload-<ver>.zip")
    args = ap.parse_args()

    paths.ensure(OUT, paths.STATE)
    hasher = au.HashCache.load(paths.HASH_CACHE, root=ROOT,
                               platform=TARGET_PLATFORM,
                               arch=TARGET_ARCH)
    entries = payload_entries(hasher, expected_version=args.version)
    total = sum(_entry_size(entry) for entry in entries)
    print(f"[1/3] payload 就绪：{paths.human(total)}，{len(entries)} 个条目")

    records = _payload_records(entries, hasher)
    key = au.artifact_key(
        "installer",
        records,
        options={"level": args.level, "marker": "PWNBOX-PAYLOAD-V1",
                  "version": args.version, "format": 3},
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )
    cache = au.ArtifactCache(paths.ARTIFACT_CACHE, root=ROOT,
                             platform=TARGET_PLATFORM, arch=TARGET_ARCH)
    setup_name = f"pwnbox-full-setup-{args.version}-win64.exe"
    setup_path = os.path.join(OUT, setup_name)
    archive = os.path.join(paths.STATE, f"payload-{args.version}.zip")

    cached_setup = cache.get("installer:" + key, key, setup_path, hasher=hasher.digest)
    if cached_setup:
        hasher.save(paths.HASH_CACHE)
        print(f"[2/3] payload.zip：复用内容键 {key[-12:]}")
        print(f"[3/3] 单文件安装器：{paths.rel(setup_path)}  "
              f"{cached_setup['size'] / (1024 * 1024):.0f} MB（复用）")
        print(f"      SHA256 {cached_setup['sha256']}")
        _record_full_bundle(setup_path, args.version)
        if not args.keep and os.path.isfile(archive):
            os.remove(archive)
        return

    cached_payload = cache.get("installer-payload:" + key, key, archive,
                               hasher=hasher.digest)
    if cached_payload:
        print(f"[2/3] payload.zip：复用 {paths.rel(archive)}")
    else:
        t0 = time.time()
        build_payload_zip(entries, archive, args.level)
        payload_digest = hasher.digest(archive)
        cache.put("installer-payload:" + key, key, archive, payload_digest)
        zip_mb = os.path.getsize(archive) / (1024 * 1024)
        print(f"[2/3] payload.zip：{zip_mb:.0f} MB，耗时 {time.time() - t0:.0f}s")

    base_exe = os.path.join(DIST, "pwnbox.exe")
    offset = os.path.getsize(base_exe)
    with au.atomic_output(setup_path, "wb", file_mode=0o755) as output:
        with open(base_exe, "rb") as source:
            shutil.copyfileobj(source, output, au.CHUNK_SIZE)
        with open(archive, "rb") as source:
            shutil.copyfileobj(source, output, au.CHUNK_SIZE)
        output.write(MARKER + str(offset).encode() + b"\n")

    digest = hasher.digest(setup_path)
    cache.put("installer:" + key, key, setup_path, digest)
    cache.save()
    hasher.save(paths.HASH_CACHE)
    print(f"[3/3] 单文件安装器：{paths.rel(setup_path)}  "
          f"{os.path.getsize(setup_path) / (1024 * 1024):.0f} MB（payload 偏移 {offset}）")
    print(f"      SHA256 {digest}")
    _record_full_bundle(setup_path, args.version)

    if args.keep:
        print(f"      payload.zip 保留在 {paths.rel(archive)}（--keep）")
    else:
        os.remove(archive)
        print("      中间件已清理（只删一个 payload.zip，无目录残留）")


if __name__ == "__main__":
    sys.exit(main())

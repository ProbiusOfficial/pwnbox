#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Materialize verified kernel and image assets for a full platform bundle."""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import json
import os
import re
import shutil
import stat
import tempfile
import zipfile
from pathlib import Path


SUPPORTED_PLATFORMS = (
    "darwin-amd64",
    "darwin-arm64",
    "linux-amd64",
)
COMPONENT_ORDER = ("runtime", "qemu", "kernel", "image")
REQUIRED_QEMU_FILES = {
    "qemu/bin/qemu-system-x86_64",
    "qemu/bin/qemu-img",
    "qemu/share/qemu/bios-256k.bin",
}
VERSION_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+-]*")
QEMU_VERSION_RE = re.compile(r"[0-9][0-9A-Za-z.+-]*")
SHA256_RE = re.compile(r"[0-9a-f]{64}")
PLATFORM_RE = re.compile(r"([A-Za-z0-9*]+)-([A-Za-z0-9*]+)")
BOOT_VERSION_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+-]*")
MAX_INT64 = (1 << 63) - 1
CHUNK_SIZE = 8 << 20
COMMON_COMPONENT_KEYS = {
    "id",
    "version",
    "tier",
    "required",
    "asset",
    "size",
    "sha256",
    "kind",
    "target",
    "files",
    "platforms",
}


class MaterializeError(RuntimeError):
    pass


def _object_without_duplicates(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"JSON 对象含重复字段: {key}")
        result[key] = value
    return result


def _reject_json_constant(value):
    raise ValueError(f"JSON 含非法数值: {value}")


def _stat_identity(info):
    return (
        info.st_dev,
        info.st_ino,
        info.st_size,
        getattr(info, "st_mtime_ns", int(info.st_mtime * 1e9)),
        getattr(info, "st_ctime_ns", int(info.st_ctime * 1e9)),
    )


def read_json(path, label):
    supplied = existing_regular(path, label)
    try:
        before = supplied.lstat()
        text = supplied.read_text(encoding="utf-8")
        value = json.loads(
            text,
            object_pairs_hook=_object_without_duplicates,
            parse_constant=_reject_json_constant,
        )
        after = supplied.lstat()
    except (OSError, UnicodeError, ValueError, TypeError) as exc:
        raise MaterializeError(f"{label} JSON 无法解析: {supplied}: {exc}") from exc
    if _stat_identity(before) != _stat_identity(after):
        raise MaterializeError(f"{label} 在读取时发生变化: {supplied}")
    if not isinstance(value, dict):
        raise MaterializeError(f"{label} 顶层必须是对象")
    return value


def normalize_relative(value, label="路径"):
    if not isinstance(value, str):
        raise MaterializeError(f"{label} 必须是字符串")
    if not value or "\x00" in value or "\\" in value:
        raise MaterializeError(f"{label} 为空或含非法字符: {value!r}")
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        raise MaterializeError(f"{label} 含控制字符: {value!r}")
    if ":" in value or value.startswith("/"):
        raise MaterializeError(f"{label} 不是安全相对路径: {value!r}")
    parts = value.split("/")
    if any(part in ("", ".", "..") for part in parts):
        raise MaterializeError(f"{label} 不是规范相对路径: {value!r}")
    return value


def validate_version(value, label):
    if not isinstance(value, str) or VERSION_RE.fullmatch(value) is None:
        raise MaterializeError(f"{label} 非法: {value!r}")
    return value


def validate_qemu_version(value, label):
    if not isinstance(value, str) or QEMU_VERSION_RE.fullmatch(value) is None:
        raise MaterializeError(f"{label} 非法: {value!r}")
    return value


def validate_size(value, label, *, positive=False):
    minimum = 1 if positive else 0
    if (not isinstance(value, int) or isinstance(value, bool) or
            value < minimum or value > MAX_INT64):
        qualifier = "正整数" if positive else "非负整数"
        raise MaterializeError(f"{label} 必须是 {qualifier}: {value!r}")
    return value


def validate_sha256(value, label):
    if not isinstance(value, str) or SHA256_RE.fullmatch(value) is None:
        raise MaterializeError(f"{label} 必须是小写 SHA256: {value!r}")
    return value


def validate_platform_list(value, label):
    if not isinstance(value, list) or not value:
        raise MaterializeError(f"{label} 必须是非空数组")
    seen = set()
    for item in value:
        if not isinstance(item, str):
            raise MaterializeError(f"{label} 含非字符串平台")
        match = PLATFORM_RE.fullmatch(item)
        if match is None:
            raise MaterializeError(f"{label} 含非法平台: {item!r}")
        os_name, arch = match.groups()
        if os_name not in {"windows", "darwin", "linux", "*"}:
            raise MaterializeError(f"{label} 含非法 OS: {item!r}")
        if arch not in {
            "*", "amd64", "arm64", "386", "arm", "ppc64", "ppc64le",
            "riscv64", "s390x",
        }:
            raise MaterializeError(f"{label} 含非法架构: {item!r}")
        if item in seen:
            raise MaterializeError(f"{label} 含重复平台: {item}")
        seen.add(item)
    return value


def validate_file_records(value, label, *, prefix=None):
    if not isinstance(value, list) or not value:
        raise MaterializeError(f"{label} 必须是非空数组")
    result = []
    seen = set()
    folded_seen = set()
    previous = ""
    total = 0
    for item in value:
        if not isinstance(item, dict):
            raise MaterializeError(f"{label} 含非对象节点")
        if set(item) != {"path", "size", "sha256"}:
            raise MaterializeError(f"{label} 文件字段必须恰为 path/size/sha256")
        path = normalize_relative(item.get("path"), f"{label}.path")
        if prefix is not None and not path.startswith(prefix):
            raise MaterializeError(f"{label}.path 必须位于 {prefix}: {path}")
        folded = path.casefold()
        if path in seen or folded in folded_seen:
            raise MaterializeError(f"{label}.path 重复: {path}")
        if path <= previous:
            raise MaterializeError(f"{label} 必须按 path 唯一升序排列")
        seen.add(path)
        folded_seen.add(folded)
        previous = path
        size = validate_size(item.get("size"), f"{label}.{path}.size")
        digest = validate_sha256(item.get("sha256"), f"{label}.{path}.sha256")
        total += size
        if total > MAX_INT64:
            raise MaterializeError(f"{label} 总大小超出 int64")
        result.append({"path": path, "size": size, "sha256": digest})
    return result, total


def validate_source_and_license(source, license_data, file_paths, label):
    if not isinstance(source, dict) or not isinstance(license_data, dict):
        raise MaterializeError(f"{label}.source/license 必须是对象")
    source_notice = source.get("notice")
    if not isinstance(source_notice, str) or source_notice not in file_paths:
        raise MaterializeError(f"{label}.source.notice 未列入 files")
    if license_data.get("sourceNotice") != source_notice:
        raise MaterializeError(f"{label}.license.sourceNotice 与 source.notice 不一致")
    license_files = license_data.get("files")
    if not isinstance(license_files, list) or not license_files:
        raise MaterializeError(f"{label}.license.files 必须是非空数组")
    seen = set()
    for path in license_files:
        path = normalize_relative(path, f"{label}.license.files")
        if path in seen:
            raise MaterializeError(f"{label}.license.files 重复: {path}")
        if path not in file_paths:
            raise MaterializeError(f"{label}.license.files 未列入 files: {path}")
        seen.add(path)


def validate_standard_component(component, component_id, label):
    if not isinstance(component, dict):
        raise MaterializeError(f"{label} 字段不符合标准组件 schema")
    allowed_keys = COMMON_COMPONENT_KEYS | (
        {"incremental"} if (component_id == "image" and "incremental" in component) else set())
    if set(component) != allowed_keys:
        raise MaterializeError(f"{label} 字段不符合标准组件 schema")
    if component_id == "image" and "incremental" in component:
        inc = component.get("incremental")
        if (not isinstance(inc, dict)
                or set(inc) != {"from", "asset", "size", "sha256", "diffId", "config", "manifest"}):
            raise MaterializeError(f"{label}.incremental 字段不符合增量元数据 schema")
    if component.get("id") != component_id:
        raise MaterializeError(f"{label}.id 必须为 {component_id}")
    validate_version(component.get("version"), f"{label}.version")
    expected = {
        "kernel": (2, True, "zip", "data"),
        "image": (3, False, "file", "data/incoming"),
    }[component_id]
    tier, required, kind, target = expected
    if not isinstance(component.get("tier"), int) or isinstance(component.get("tier"), bool):
        raise MaterializeError(f"{label}.tier 必须是整数")
    if (component.get("tier") != tier or component.get("required") is not required or
            component.get("kind") != kind or component.get("target") != target):
        raise MaterializeError(f"{label} tier/required/kind/target 非法")
    asset = normalize_relative(component.get("asset"), f"{label}.asset")
    if "/" in asset:
        raise MaterializeError(f"{label}.asset 必须是 basename")
    validate_size(component.get("size"), f"{label}.size", positive=True)
    validate_sha256(component.get("sha256"), f"{label}.sha256")
    validate_platform_list(component.get("platforms"), f"{label}.platforms")
    prefix = ("initramfs/", "kernels/") if component_id == "kernel" else None
    files, _total = validate_file_records(component.get("files"), f"{label}.files", prefix=prefix)
    if component_id == "kernel":
        for item in files:
            if not item["path"].startswith(("initramfs/", "kernels/")):
                raise MaterializeError(f"{label} 含非启动资产: {item['path']}")
            if len(item["path"].split("/")) < 2:
                raise MaterializeError(f"{label} 路径缺少 basename: {item['path']}")
    else:
        if len(files) != 1:
            raise MaterializeError(f"{label}.files 必须恰有一项")
        if (component.get("size") != files[0]["size"] or
                component.get("sha256") != files[0]["sha256"]):
            raise MaterializeError(f"{label} 顶层 size/sha256 必须与 files[0] 一致")
        if not files[0]["path"].endswith(".oci.tar"):
            raise MaterializeError(f"{label}.files[0].path 必须是 .oci.tar")
    return component


def validate_fragment(fragment, platform):
    if not isinstance(fragment, dict):
        raise MaterializeError("fragment 必须是对象")
    if set(fragment) != {"schema", "platform", "components"}:
        raise MaterializeError("fragment 字段必须恰为 schema/platform/components")
    if fragment.get("schema") != 1 or fragment.get("platform") != platform:
        raise MaterializeError("fragment schema/platform 与 CLI 不一致")
    components = fragment.get("components")
    if not isinstance(components, list):
        raise MaterializeError("fragment components 必须是数组")
    identifiers = [item.get("id") if isinstance(item, dict) else None for item in components]
    if tuple(identifiers) != COMPONENT_ORDER:
        raise MaterializeError("fragment 组件顺序必须恰为 runtime/qemu/kernel/image")

    runtime = components[0]
    if set(runtime) != COMMON_COMPONENT_KEYS | {"bundled"}:
        raise MaterializeError("fragment runtime 字段非法")
    validate_version(runtime.get("version"), "fragment runtime.version")
    if (runtime.get("tier") != 1 or isinstance(runtime.get("tier"), bool) or
            runtime.get("required") is not True or runtime.get("asset") != "" or
            runtime.get("size") != 0 or isinstance(runtime.get("size"), bool) or
            runtime.get("sha256") != "" or runtime.get("kind") != "bundled" or
            runtime.get("target") != "install" or runtime.get("files") != [] or
            runtime.get("bundled") is not True or runtime.get("platforms") != [platform]):
        raise MaterializeError("fragment runtime bundled 节点非法")

    qemu = components[1]
    if set(qemu) != COMMON_COMPONENT_KEYS | {"bundled", "source", "license"}:
        raise MaterializeError("fragment qemu 字段非法")
    validate_qemu_version(qemu.get("version"), "fragment qemu.version")
    if (qemu.get("tier") != 2 or isinstance(qemu.get("tier"), bool) or
            qemu.get("required") is not True or qemu.get("asset") != "" or
            qemu.get("sha256") != "" or qemu.get("kind") != "bundled" or
            qemu.get("target") != "data" or qemu.get("bundled") is not True or
            qemu.get("platforms") != [platform]):
        raise MaterializeError("fragment qemu bundled 节点非法")
    qemu_files, qemu_size = validate_file_records(
        qemu.get("files"), "fragment qemu.files", prefix="qemu/"
    )
    if qemu.get("size") != qemu_size or isinstance(qemu.get("size"), bool):
        raise MaterializeError("fragment qemu.size 不等于 files 总大小")
    qemu_paths = {item["path"] for item in qemu_files}
    missing = REQUIRED_QEMU_FILES - qemu_paths
    if missing:
        raise MaterializeError("fragment qemu.files 缺少必需记录: " + ", ".join(sorted(missing)))
    validate_source_and_license(qemu.get("source"), qemu.get("license"), qemu_paths, "fragment qemu")

    kernel = validate_standard_component(components[2], "kernel", "fragment kernel")
    image = validate_standard_component(components[3], "image", "fragment image")
    if platform not in kernel["platforms"] or platform not in image["platforms"]:
        raise MaterializeError("fragment kernel/image platforms 未包含当前平台")
    return kernel, image


def existing_regular(raw, label):
    value = os.fspath(raw)
    if not value or "\x00" in value:
        raise MaterializeError(f"{label} 为空或含 NUL")
    path = Path(os.path.abspath(value))
    try:
        info = path.lstat()
    except OSError as exc:
        raise MaterializeError(f"{label} 不存在: {path}") from exc
    if path.is_symlink() or not stat.S_ISREG(info.st_mode):
        raise MaterializeError(f"{label} 不是 regular file: {path}")
    return path


def hash_file(path):
    path = Path(path)
    try:
        before = path.lstat()
    except OSError as exc:
        raise MaterializeError(f"文件不存在: {path}") from exc
    if path.is_symlink() or not stat.S_ISREG(before.st_mode):
        raise MaterializeError(f"需要 regular file: {path}")
    digest = hashlib.sha256()
    size = 0
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(CHUNK_SIZE), b""):
            digest.update(chunk)
            size += len(chunk)
    after = path.lstat()
    if _stat_identity(before) != _stat_identity(after):
        raise MaterializeError(f"文件在计算 SHA256 时发生变化: {path}")
    return digest.hexdigest(), size


def verify_component_file(path, component, label):
    digest, size = hash_file(path)
    if size != component["size"]:
        raise MaterializeError(f"{label} size 不符: {size} != {component['size']}")
    if digest != component["sha256"]:
        raise MaterializeError(f"{label} SHA256 不符: {digest} != {component['sha256']}")
    return digest, size


def is_selected_kernel_path(path):
    return path.startswith(("initramfs/", "kernels/")) and path != "kernels/current"


def zip_member_mode(info):
    return stat.S_IFMT((info.external_attr >> 16) & 0xFFFF)


def boot_assets(names):
    initramfs = []
    kernels = []
    for name in names:
        if name.startswith("initramfs-") and name.endswith("-amd64.img"):
            version = name[len("initramfs-"):-len("-amd64.img")]
            if version == "" or BOOT_VERSION_RE.fullmatch(version):
                initramfs.append((version, name))
        elif name.startswith("vmlinuz-") and name.endswith("-amd64"):
            version = name[len("vmlinuz-"):-len("-amd64")]
            if version == "" or BOOT_VERSION_RE.fullmatch(version):
                kernels.append((version, name))
    if len(initramfs) != 1 or len(kernels) != 1:
        raise MaterializeError(
            "kernel ZIP 必须恰有一对 amd64 initramfs/vmlinuz: "
            f"initramfs={len(initramfs)}, vmlinuz={len(kernels)}"
        )
    if initramfs[0][0] != kernels[0][0]:
        raise MaterializeError(
            "kernel ZIP 的 amd64 initramfs/vmlinuz 版本不成对: "
            f"{initramfs[0][0]} != {kernels[0][0]}"
        )
    return initramfs[0][1], kernels[0][1]


def extract_kernel_archive(archive_path, component, assets_root, reserved_names):
    expected_list, _total = validate_file_records(
        component.get("files"), "fragment kernel.files", prefix=("initramfs/", "kernels/")
    )
    expected = {item["path"]: item for item in expected_list}
    selected = [path for path in expected if is_selected_kernel_path(path)]
    if not selected:
        raise MaterializeError("kernel ZIP 没有可物化的 initramfs/kernels 文件")

    output_names = {}
    folded_outputs = {name.casefold(): name for name in reserved_names}
    for path in selected:
        name = path.rsplit("/", 1)[-1]
        if not name or name in {".", ".."}:
            raise MaterializeError(f"kernel ZIP 输出 basename 非法: {path}")
        folded = name.casefold()
        if folded in folded_outputs:
            raise MaterializeError(
                f"kernel/image 扁平输出 basename 冲突: {folded_outputs[folded]} / {name}"
            )
        folded_outputs[folded] = name
        output_names[path] = name
    pair = boot_assets(list(output_names.values()))

    try:
        archive = zipfile.ZipFile(archive_path, "r")
    except (OSError, zipfile.BadZipFile, zipfile.LargeZipFile) as exc:
        raise MaterializeError(f"kernel ZIP 无法打开: {archive_path}: {exc}") from exc
    with archive:
        members = {}
        folded_members = {}
        for info in archive.infolist():
            raw_name = info.filename
            candidate = raw_name[:-1] if info.is_dir() and raw_name.endswith("/") else raw_name
            path = normalize_relative(candidate, "kernel ZIP member path")
            folded = path.casefold()
            if path in members or folded in folded_members:
                other = folded_members.get(folded, path)
                raise MaterializeError(f"kernel ZIP member path 重复: {other} / {path}")
            if info.is_dir():
                raise MaterializeError(f"kernel ZIP 不应含目录成员: {raw_name}")
            mode = zip_member_mode(info)
            if mode == stat.S_IFLNK:
                raise MaterializeError(f"kernel ZIP 不应含符号链接: {path}")
            if mode not in (0, stat.S_IFREG):
                raise MaterializeError(f"kernel ZIP 含特殊文件: {path}")
            if info.flag_bits & 0x1:
                raise MaterializeError(f"kernel ZIP 含加密成员: {path}")
            record = expected.get(path)
            if record is None:
                raise MaterializeError(f"kernel ZIP 含清单外成员: {path}")
            if info.file_size != record["size"]:
                raise MaterializeError(
                    f"kernel ZIP 成员 size 不符: {path} ({info.file_size} != {record['size']})"
                )
            members[path] = info
            folded_members[folded] = path

        missing = set(expected) - set(members)
        extra = set(members) - set(expected)
        if missing or extra:
            raise MaterializeError(
                f"kernel ZIP 成员清单不符: missing={sorted(missing)}, extra={sorted(extra)}"
            )

        for path in sorted(members):
            info = members[path]
            record = expected[path]
            output = None
            output_stream = None
            digest = hashlib.sha256()
            size = 0
            try:
                if path in output_names:
                    output = assets_root / output_names[path]
                    output_stream = output.open("xb")
                with archive.open(info, "r") as source:
                    while True:
                        chunk = source.read(CHUNK_SIZE)
                        if not chunk:
                            break
                        digest.update(chunk)
                        size += len(chunk)
                        if output_stream is not None:
                            output_stream.write(chunk)
                if output_stream is not None:
                    output_stream.flush()
                    os.fsync(output_stream.fileno())
            finally:
                if output_stream is not None:
                    output_stream.close()
            if size != record["size"] or digest.hexdigest() != record["sha256"]:
                raise MaterializeError(
                    f"kernel ZIP 成员内容不符: {path} "
                    f"size={size}/{record['size']} sha256={digest.hexdigest()}/{record['sha256']}"
                )
            if output is not None:
                os.chmod(output, 0o644)
    return {
        "initramfs": pair[0],
        "kernel": pair[1],
        "files": [output_names[path] for path in sorted(output_names)],
    }


def copy_image(image_path, component, assets_root, reserved_names):
    record = component["files"][0]
    name = record["path"].rsplit("/", 1)[-1]
    if not name.endswith(".oci.tar"):
        raise MaterializeError(f"image 输出必须是 .oci.tar: {name}")
    folded = name.casefold()
    if folded in {item.casefold() for item in reserved_names}:
        raise MaterializeError(f"image 输出 basename 与 kernel 冲突: {name}")
    destination = assets_root / name
    digest = hashlib.sha256()
    size = 0
    try:
        before = image_path.lstat()
        with image_path.open("rb") as source, destination.open("xb") as target:
            while True:
                chunk = source.read(CHUNK_SIZE)
                if not chunk:
                    break
                digest.update(chunk)
                size += len(chunk)
                target.write(chunk)
            target.flush()
            os.fsync(target.fileno())
        after = image_path.lstat()
    except BaseException:
        with contextlib.suppress(OSError):
            destination.unlink()
        raise
    if _stat_identity(before) != _stat_identity(after):
        raise MaterializeError(f"image 在复制时发生变化: {image_path}")
    if size != record["size"] or digest.hexdigest() != record["sha256"]:
        raise MaterializeError(
            f"image files[0] 内容不符: size={size}/{record['size']} "
            f"sha256={digest.hexdigest()}/{record['sha256']}"
        )
    os.chmod(destination, 0o644)
    return name


def collect_output_records(root):
    root = Path(root)
    records = []
    folded = set()
    for current, directories, names in os.walk(root, topdown=True, followlinks=False):
        current_path = Path(current)
        directories.sort()
        names.sort()
        for directory in list(directories):
            path = current_path / directory
            if path.is_symlink() or not path.is_dir():
                raise MaterializeError(f"输出含非法目录: {path}")
        for name in names:
            path = current_path / name
            info = path.lstat()
            if path.is_symlink() or not stat.S_ISREG(info.st_mode):
                raise MaterializeError(f"输出含非 regular file: {path}")
            relative = path.relative_to(root).as_posix()
            relative = normalize_relative(relative, "输出路径")
            key = relative.casefold()
            if key in folded:
                raise MaterializeError(f"输出路径大小写冲突: {relative}")
            folded.add(key)
            digest, size = hash_file(path)
            records.append({"path": relative, "size": size, "sha256": digest})
    records.sort(key=lambda item: item["path"])
    return records


def validate_output_records(records, platform, expected_names, boot_pair):
    expected_paths = {"assets/" + name for name in expected_names}
    actual_paths = {item["path"] for item in records}
    if actual_paths != expected_paths:
        raise MaterializeError(
            "输出文件集不符: "
            f"missing={sorted(expected_paths - actual_paths)}, "
            f"extra={sorted(actual_paths - expected_paths)}"
        )
    if any(not path.startswith("assets/") or path.count("/") != 1 for path in actual_paths):
        raise MaterializeError("输出必须全部扁平位于 assets/")
    image_names = [name for name in expected_names if name.endswith(".oci.tar")]
    if len(image_names) != 1:
        raise MaterializeError(f"输出必须恰有一个 *.oci.tar: {image_names}")
    boot_assets(expected_names)
    metadata = {"schema": 1, "platform": platform, "files": records}
    validate_output_metadata(metadata, platform)
    if boot_pair[0] not in expected_names or boot_pair[1] not in expected_names:
        raise MaterializeError("输出缺少已验证的 amd64 boot pair")
    return metadata


def validate_output_metadata(metadata, platform):
    if not isinstance(metadata, dict) or set(metadata) != {"schema", "platform", "files"}:
        raise MaterializeError("输出 metadata 字段必须恰为 schema/platform/files")
    if metadata.get("schema") != 1 or metadata.get("platform") != platform:
        raise MaterializeError("输出 metadata schema/platform 非法")
    files, _total = validate_file_records(metadata.get("files"), "输出 metadata.files")
    for item in files:
        if not item["path"].startswith("assets/") or item["path"].count("/") != 1:
            raise MaterializeError(f"输出 metadata 路径必须扁平位于 assets/: {item['path']}")
    return files


def prepare_output_target(raw):
    value = os.fspath(raw)
    if not value or "\x00" in value or ".." in Path(value).parts:
        raise MaterializeError("--output 为空、含 NUL 或含 ..")
    absolute = Path(os.path.abspath(value))
    if absolute.name in ("", ".", ".."):
        raise MaterializeError("--output 必须指向目录")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    try:
        parent = absolute.parent.resolve(strict=True)
    except OSError as exc:
        raise MaterializeError(f"--output 父目录不可用: {absolute.parent}") from exc
    target = parent / absolute.name
    if target.is_symlink():
        raise MaterializeError(f"--output 不能是符号链接: {target}")
    if target.exists() and not target.is_dir():
        raise MaterializeError(f"--output 不是目录: {target}")
    return target


def prepare_metadata_target(raw):
    value = os.fspath(raw)
    if not value or "\x00" in value or ".." in Path(value).parts:
        raise MaterializeError("--metadata 为空、含 NUL 或含 ..")
    absolute = Path(os.path.abspath(value))
    if absolute.name in ("", ".", ".."):
        raise MaterializeError("--metadata 必须指向 JSON 文件")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    try:
        parent = absolute.parent.resolve(strict=True)
    except OSError as exc:
        raise MaterializeError(f"--metadata 父目录不可用: {absolute.parent}") from exc
    target = parent / absolute.name
    if target.is_symlink():
        raise MaterializeError(f"--metadata 不能是符号链接: {target}")
    if target.exists() and not target.is_file():
        raise MaterializeError(f"--metadata 不是 regular file: {target}")
    return target


def is_within(path, root):
    try:
        return os.path.commonpath((os.fspath(path), os.fspath(root))) == os.fspath(root)
    except ValueError:
        return False


def json_bytes(value):
    return (json.dumps(
        value,
        ensure_ascii=False,
        indent=2,
        sort_keys=True,
        allow_nan=False,
    ) + "\n").encode("utf-8")


def write_metadata_temporary(target, value):
    descriptor, name = tempfile.mkstemp(
        prefix=f".{target.name}.", suffix=".tmp", dir=target.parent
    )
    temporary = Path(name)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(json_bytes(value))
            stream.flush()
            os.fsync(stream.fileno())
        os.chmod(temporary, 0o644)
    except BaseException:
        with contextlib.suppress(OSError):
            temporary.unlink()
        raise
    return temporary


def fsync_directory(path):
    with contextlib.suppress(OSError):
        descriptor = os.open(path, os.O_RDONLY)
        try:
            os.fsync(descriptor)
        finally:
            os.close(descriptor)


def reserve_backup_path(target):
    descriptor, name = tempfile.mkstemp(prefix=f".{target.name}.backup-", dir=target.parent)
    os.close(descriptor)
    path = Path(name)
    path.unlink()
    return path


def remove_path(path):
    path = Path(path)
    if path.is_symlink() or path.is_file():
        path.unlink(missing_ok=True)
    elif path.is_dir():
        shutil.rmtree(path)


def commit_outputs(staging, output, metadata_temporary, metadata_target):
    entries = [(Path(staging), Path(output))]
    if metadata_temporary is not None:
        entries.append((Path(metadata_temporary), Path(metadata_target)))
    backups = {}
    moved = []
    try:
        for _source, target in entries:
            if target.is_symlink():
                raise MaterializeError(f"提交目标不能是符号链接: {target}")
            valid_existing = (
                target.is_dir() if target == output else target.is_file()
            )
            if target.exists() and not valid_existing:
                raise MaterializeError(f"提交目标类型不符: {target}")
            if target.exists():
                backup = reserve_backup_path(target)
                os.replace(target, backup)
                backups[target] = backup
        for source, target in entries:
            os.replace(source, target)
            moved.append(target)
            fsync_directory(target.parent)
    except BaseException:
        for target in reversed(moved):
            with contextlib.suppress(OSError):
                remove_path(target)
        for target, backup in reversed(list(backups.items())):
            with contextlib.suppress(OSError):
                if backup.exists() or backup.is_symlink():
                    os.replace(backup, target)
        raise
    return backups


def rollback_outputs(output, metadata_target, backups):
    with contextlib.suppress(OSError):
        remove_path(output)
    if metadata_target is not None:
        with contextlib.suppress(OSError):
            remove_path(metadata_target)
    for target, backup in reversed(list(backups.items())):
        if backup.exists() or backup.is_symlink():
            os.replace(backup, target)
    fsync_directory(Path(output).parent)


def discard_backups(backups):
    for backup in backups.values():
        with contextlib.suppress(OSError):
            remove_path(backup)


def materialize(platform, fragment, kernel_archive, image, output, metadata_target):
    kernel, image_component = validate_fragment(fragment, platform)
    verify_component_file(kernel_archive, kernel, "kernel archive")
    verify_component_file(image, image_component, "image")

    image_name = image_component["files"][0]["path"].rsplit("/", 1)[-1]
    staging = Path(tempfile.mkdtemp(prefix=f".{output.name}.stage-", dir=output.parent))
    os.chmod(staging, 0o755)
    metadata_temporary = None
    backups = {}
    committed = False
    try:
        assets_root = staging / "assets"
        assets_root.mkdir(mode=0o755)
        kernel_result = extract_kernel_archive(
            kernel_archive, kernel, assets_root, [image_name]
        )
        verify_component_file(kernel_archive, kernel, "kernel archive（处理后复核）")
        copied_image = copy_image(
            image, image_component, assets_root, kernel_result["files"]
        )
        expected_names = [*kernel_result["files"], copied_image]
        records = collect_output_records(staging)
        metadata_value = validate_output_records(
            records,
            platform,
            expected_names,
            (kernel_result["initramfs"], kernel_result["kernel"]),
        )
        if metadata_target is not None:
            metadata_temporary = write_metadata_temporary(metadata_target, metadata_value)

        backups = commit_outputs(
            staging, output, metadata_temporary, metadata_target
        )
        committed = True
        final_records = collect_output_records(output)
        if final_records != records:
            raise MaterializeError("提交后的输出内容与临时目录不一致")
        if metadata_target is not None:
            final_metadata = read_json(metadata_target, "输出 metadata")
            validate_output_metadata(final_metadata, platform)
            if final_metadata != metadata_value:
                raise MaterializeError("提交后的 metadata 内容不一致")
        discard_backups(backups)
        backups = {}
        total = sum(item["size"] for item in records)
        print(
            f"{output}: platform={platform}, files={len(records)}, bytes={total}, "
            "oci_images=1"
        )
        if metadata_target is not None:
            print(f"{metadata_target}: schema=1, files={len(records)}")
    except BaseException:
        if committed:
            rollback_outputs(output, metadata_target, backups)
        raise
    finally:
        if staging.exists():
            shutil.rmtree(staging)
        if metadata_temporary is not None and metadata_temporary.exists():
            metadata_temporary.unlink()
        if backups:
            discard_backups(backups)


def parse_arguments(argv=None):
    parser = argparse.ArgumentParser(
        description="按平台 fragment 校验并物化 full bundle 的 kernel/image 资产"
    )
    parser.add_argument(
        "--platform", required=True, choices=SUPPORTED_PLATFORMS,
        help="目标 channel",
    )
    parser.add_argument(
        "--fragment", required=True, help="platform-components.py schema 1 输出"
    )
    parser.add_argument(
        "--kernel-archive", required=True, help="fragment kernel 指定的 ZIP"
    )
    parser.add_argument(
        "--image", required=True, help="fragment image 指定的 OCI tar"
    )
    parser.add_argument("--output", required=True, help="原子提交 outputs 的目录")
    parser.add_argument(
        "--metadata", default="", help="可选：输出 schema 1 内容 metadata JSON"
    )
    return parser, parser.parse_args(argv)


def main(argv=None):
    parser, args = parse_arguments(argv)
    try:
        fragment = read_json(args.fragment, "平台 fragment")
        kernel_archive = existing_regular(args.kernel_archive, "kernel archive")
        image = existing_regular(args.image, "image")
        output = prepare_output_target(args.output)
        metadata_target = (
            prepare_metadata_target(args.metadata) if args.metadata else None
        )
        if metadata_target is not None:
            try:
                inside_output = is_within(metadata_target, output)
            except ValueError:
                inside_output = False
            if inside_output:
                raise MaterializeError("--metadata 必须位于 --output 外部")
        for label, source in (
            ("fragment", Path(args.fragment).resolve()),
            ("kernel archive", kernel_archive),
            ("image", image),
        ):
            if is_within(source, output):
                raise MaterializeError(f"{label} 不能位于 --output 内: {source}")
        if metadata_target is not None:
            source_paths = {
                Path(args.fragment).resolve(), kernel_archive, image,
            }
            if metadata_target in source_paths:
                raise MaterializeError("--metadata 不能覆盖输入文件")
        materialize(
            args.platform,
            fragment,
            kernel_archive,
            image,
            output,
            metadata_target,
        )
    except (
        MaterializeError,
        OSError,
        ValueError,
        TypeError,
        zipfile.BadZipFile,
        zipfile.LargeZipFile,
    ) as exc:
        parser.exit(1, f"materialize-full-assets: {exc}\n")


if __name__ == "__main__":
    main()

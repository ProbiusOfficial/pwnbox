#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Build a full component fragment and full/slim platform snapshots."""

from __future__ import annotations

import argparse
import contextlib
import copy
import json
import os
import re
import stat
import tempfile
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
DEFAULT_WINDOWS_SNAPSHOT = ROOT / "app" / "manifest_snapshot.json"
DEFAULT_COMPONENT_VERSIONS = ROOT / "scripts" / "components.json"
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
SLIM_QEMU_INSTALL_HINTS = {
    "darwin": "brew install qemu",
    "linux": "sudo apt install qemu-system-x86",
}
VERSION_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+-]*")
QEMU_VERSION_RE = re.compile(r"[0-9][0-9A-Za-z.+-]*")
SHA256_RE = re.compile(r"[0-9a-f]{64}")
PLATFORM_RE = re.compile(r"([A-Za-z0-9*]+)-([A-Za-z0-9*]+)")
MAX_INT64 = (1 << 63) - 1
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


class PlatformComponentsError(RuntimeError):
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
    supplied = Path(os.path.abspath(os.fspath(path)))
    try:
        before = supplied.lstat()
    except OSError as exc:
        raise PlatformComponentsError(f"{label} 不存在: {supplied}") from exc
    if not stat.S_ISREG(before.st_mode) or supplied.is_symlink():
        raise PlatformComponentsError(f"{label} 不是 regular file: {supplied}")
    try:
        text = supplied.read_text(encoding="utf-8")
        value = json.loads(
            text,
            object_pairs_hook=_object_without_duplicates,
            parse_constant=_reject_json_constant,
        )
    except (OSError, UnicodeError, ValueError, TypeError) as exc:
        raise PlatformComponentsError(f"{label} JSON 无法解析: {supplied}: {exc}") from exc
    try:
        after = supplied.lstat()
    except OSError as exc:
        raise PlatformComponentsError(f"{label} 在读取时消失: {supplied}") from exc
    if _stat_identity(before) != _stat_identity(after):
        raise PlatformComponentsError(f"{label} 在读取时发生变化: {supplied}")
    if not isinstance(value, dict):
        raise PlatformComponentsError(f"{label} 顶层必须是对象")
    return value


def normalize_relative(value, label="路径"):
    if not isinstance(value, str):
        raise PlatformComponentsError(f"{label} 必须是字符串")
    if not value or "\x00" in value or "\\" in value:
        raise PlatformComponentsError(f"{label} 为空或含非法字符: {value!r}")
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        raise PlatformComponentsError(f"{label} 含控制字符: {value!r}")
    if ":" in value or value.startswith("/"):
        raise PlatformComponentsError(f"{label} 不是安全相对路径: {value!r}")
    parts = value.split("/")
    if any(part in ("", ".", "..") for part in parts):
        raise PlatformComponentsError(f"{label} 不是规范相对路径: {value!r}")
    return value


def validate_version(value, label):
    if not isinstance(value, str) or VERSION_RE.fullmatch(value) is None:
        raise PlatformComponentsError(f"{label} 非法: {value!r}")
    return value


def validate_qemu_version(value, label):
    if not isinstance(value, str) or QEMU_VERSION_RE.fullmatch(value) is None:
        raise PlatformComponentsError(f"{label} 非法: {value!r}")
    return value


def validate_size(value, label, *, positive=False):
    minimum = 1 if positive else 0
    if (not isinstance(value, int) or isinstance(value, bool) or
            value < minimum or value > MAX_INT64):
        qualifier = "正整数" if positive else "非负整数"
        raise PlatformComponentsError(f"{label} 必须是 {qualifier}: {value!r}")
    return value


def validate_sha256(value, label):
    if not isinstance(value, str) or SHA256_RE.fullmatch(value) is None:
        raise PlatformComponentsError(f"{label} 必须是小写 SHA256: {value!r}")
    return value


def validate_platform_list(value, label):
    if not isinstance(value, list) or not value:
        raise PlatformComponentsError(f"{label} 必须是非空数组")
    seen = set()
    for item in value:
        if not isinstance(item, str):
            raise PlatformComponentsError(f"{label} 含非字符串平台")
        match = PLATFORM_RE.fullmatch(item)
        if match is None:
            raise PlatformComponentsError(f"{label} 含非法平台: {item!r}")
        os_name, arch = match.groups()
        if os_name not in {"windows", "darwin", "linux", "*"}:
            raise PlatformComponentsError(f"{label} 含非法 OS: {item!r}")
        if arch not in {
            "*", "amd64", "arm64", "386", "arm", "ppc64", "ppc64le",
            "riscv64", "s390x",
        }:
            raise PlatformComponentsError(f"{label} 含非法架构: {item!r}")
        if item in seen:
            raise PlatformComponentsError(f"{label} 含重复平台: {item}")
        seen.add(item)
    return value


def validate_file_records(value, label, *, prefix=None, require_sorted=True):
    if not isinstance(value, list) or not value:
        raise PlatformComponentsError(f"{label} 必须是非空数组")
    result = []
    seen = set()
    folded_seen = set()
    previous = ""
    total = 0
    for item in value:
        if not isinstance(item, dict):
            raise PlatformComponentsError(f"{label} 含非对象节点")
        if set(item) != {"path", "size", "sha256"}:
            raise PlatformComponentsError(
                f"{label} 文件字段必须恰为 path/size/sha256"
            )
        path = normalize_relative(item.get("path"), f"{label}.path")
        if prefix is not None and not path.startswith(prefix):
            raise PlatformComponentsError(f"{label}.path 必须位于 {prefix}: {path}")
        folded = path.casefold()
        if path in seen or folded in folded_seen:
            raise PlatformComponentsError(f"{label}.path 重复: {path}")
        if require_sorted and path <= previous:
            raise PlatformComponentsError(f"{label} 必须按 path 唯一升序排列")
        seen.add(path)
        folded_seen.add(folded)
        previous = path
        size = validate_size(item.get("size"), f"{label}.{path}.size")
        digest = validate_sha256(item.get("sha256"), f"{label}.{path}.sha256")
        total += size
        if total > MAX_INT64:
            raise PlatformComponentsError(f"{label} 总大小超出 int64")
        result.append({"path": path, "size": size, "sha256": digest})
    return result, total


def validate_source_and_license(source, license_data, file_paths, label):
    if not isinstance(source, dict):
        raise PlatformComponentsError(f"{label}.source 必须是对象")
    if not isinstance(license_data, dict):
        raise PlatformComponentsError(f"{label}.license 必须是对象")
    source_notice = source.get("notice")
    if not isinstance(source_notice, str) or source_notice not in file_paths:
        raise PlatformComponentsError(f"{label}.source.notice 未列入 files")
    if license_data.get("sourceNotice") != source_notice:
        raise PlatformComponentsError(
            f"{label}.license.sourceNotice 与 source.notice 不一致"
        )
    license_files = license_data.get("files")
    if not isinstance(license_files, list) or not license_files:
        raise PlatformComponentsError(f"{label}.license.files 必须是非空数组")
    seen = set()
    for path in license_files:
        path = normalize_relative(path, f"{label}.license.files")
        if path in seen:
            raise PlatformComponentsError(f"{label}.license.files 重复: {path}")
        if path not in file_paths:
            raise PlatformComponentsError(
                f"{label}.license.files 含未列入 files 的路径: {path}"
            )
        seen.add(path)


def validate_qemu_metadata(metadata, platform):
    required = {"schema", "platform", "version", "files", "source", "license"}
    allowed = required | {"guest"}
    missing = required - set(metadata)
    extra = set(metadata) - allowed
    if missing:
        raise PlatformComponentsError(
            "QEMU metadata 缺少字段: " + ", ".join(sorted(missing))
        )
    if extra:
        raise PlatformComponentsError(
            "QEMU metadata 含未知字段: " + ", ".join(sorted(extra))
        )
    if metadata.get("schema") != 1:
        raise PlatformComponentsError(
            f"QEMU metadata schema 必须为 1: {metadata.get('schema')!r}"
        )
    if metadata.get("platform") != platform:
        raise PlatformComponentsError(
            "QEMU metadata platform 不符: "
            f"{metadata.get('platform')!r} != {platform}"
        )
    if "guest" in metadata and metadata.get("guest") != "x86_64":
        raise PlatformComponentsError("QEMU metadata guest 必须为 x86_64")
    version = validate_qemu_version(metadata.get("version"), "QEMU metadata version")
    files, total = validate_file_records(
        metadata.get("files"), "QEMU metadata files", prefix="qemu/"
    )
    paths = {item["path"] for item in files}
    missing_required = REQUIRED_QEMU_FILES - paths
    if missing_required:
        raise PlatformComponentsError(
            "QEMU metadata 缺少必需记录: " + ", ".join(sorted(missing_required))
        )
    validate_source_and_license(
        metadata.get("source"), metadata.get("license"), paths, "QEMU metadata"
    )
    return version, files, total


def validate_component_platforms(value, platform, label):
    validate_platform_list(value, label)
    if platform not in value:
        raise PlatformComponentsError(f"{label} 未包含当前平台: {platform}")


def validate_image_incremental(value, label):
    import base64
    if not isinstance(value, dict):
        raise PlatformComponentsError(f"{label} 必须是对象")
    if set(value) != {"from", "asset", "size", "sha256", "diffId", "config", "manifest"}:
        raise PlatformComponentsError(f"{label} 字段不符合增量元数据 schema")
    for key in ("from", "asset"):
        if not isinstance(value.get(key), str) or not value[key].strip():
            raise PlatformComponentsError(f"{label}.{key} 必须是非空字符串")
    if "/" in value["asset"] or "\\" in value["asset"]:
        raise PlatformComponentsError(f"{label}.asset 必须是 basename")
    validate_size(value.get("size"), f"{label}.size", positive=True)
    validate_sha256(value.get("sha256"), f"{label}.sha256")
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", str(value.get("diffId") or "")):
        raise PlatformComponentsError(f"{label}.diffId 格式非法")
    for key in ("config", "manifest"):
        raw = value.get(key)
        if not isinstance(raw, str) or not raw:
            raise PlatformComponentsError(f"{label}.{key} 必须是非空 base64 字符串")
        try:
            base64.b64decode(raw, validate=True)
        except Exception as exc:
            raise PlatformComponentsError(f"{label}.{key} 不是合法 base64: {exc}")


def validate_standard_component(component, component_id, label):
    if not isinstance(component, dict):
        raise PlatformComponentsError(f"{label} 必须是对象")
    allowed_keys = COMMON_COMPONENT_KEYS | (
        {"incremental"} if (component_id == "image" and "incremental" in component) else set())
    if set(component) != allowed_keys:
        raise PlatformComponentsError(
            f"{label} 字段不符合标准组件 schema"
        )
    if component_id == "image" and "incremental" in component:
        validate_image_incremental(component.get("incremental"), f"{label}.incremental")
    if component.get("id") != component_id:
        raise PlatformComponentsError(f"{label}.id 必须为 {component_id}")
    validate_version(component.get("version"), f"{label}.version")
    expected = {
        "runtime": (1, True, "zip", "install"),
        "qemu": (2, True, "zip", "data"),
        "kernel": (2, True, "zip", "data"),
        "image": (3, False, "file", "data/incoming"),
    }[component_id]
    tier, required, kind, target = expected
    if component.get("tier") != tier or isinstance(component.get("tier"), bool):
        raise PlatformComponentsError(f"{label}.tier 必须为 {tier}")
    if component.get("required") is not required:
        raise PlatformComponentsError(f"{label}.required 必须为 {required}")
    if component.get("kind") != kind or component.get("target") != target:
        raise PlatformComponentsError(f"{label} kind/target 非法")
    asset = normalize_relative(component.get("asset"), f"{label}.asset")
    if "/" in asset:
        raise PlatformComponentsError(f"{label}.asset 必须是 basename")
    validate_size(component.get("size"), f"{label}.size", positive=True)
    validate_sha256(component.get("sha256"), f"{label}.sha256")
    validate_platform_list(component.get("platforms"), f"{label}.platforms")
    prefix = None
    if component_id == "qemu":
        prefix = "qemu/"
    elif component_id == "kernel":
        prefix = ("initramfs/", "kernels/")
    files, _total = validate_file_records(
        component.get("files"), f"{label}.files", prefix=prefix
    )
    if component_id == "kernel":
        for item in files:
            if not item["path"].startswith(("initramfs/", "kernels/")):
                raise PlatformComponentsError(
                    f"{label}.files 含非启动资产路径: {item['path']}"
                )
    if component_id == "image":
        if len(files) != 1:
            raise PlatformComponentsError(f"{label}.files 必须恰有一项")
        if (component.get("size") != files[0]["size"] or
                component.get("sha256") != files[0]["sha256"]):
            raise PlatformComponentsError(
                f"{label} 顶层 size/sha256 必须与 files[0] 一致"
            )
        if not files[0]["path"].endswith(".oci.tar"):
            raise PlatformComponentsError(f"{label}.files[0].path 必须是 .oci.tar")
    return component


def read_component_versions(path):
    value = read_json(path, "组件版本文件")
    if set(value) != set(COMPONENT_ORDER):
        raise PlatformComponentsError(
            "组件版本文件必须恰含 runtime/qemu/kernel/image"
        )
    return {
        component_id: validate_version(
            value.get(component_id), f"组件版本 {component_id}"
        )
        for component_id in COMPONENT_ORDER
    }


def read_windows_snapshot(path):
    snapshot = read_json(path, "Windows snapshot")
    if snapshot.get("schema") != 4:
        raise PlatformComponentsError("Windows snapshot schema 必须为 4")
    channels = snapshot.get("channels")
    if not isinstance(channels, dict):
        raise PlatformComponentsError("Windows snapshot channels 必须是对象")
    windows = channels.get("windows-amd64")
    if not isinstance(windows, dict):
        raise PlatformComponentsError("Windows snapshot 缺少 windows-amd64 channel")
    windows_components = windows.get("components")
    top_components = snapshot.get("components")
    if not isinstance(windows_components, list) or not isinstance(top_components, list):
        raise PlatformComponentsError("Windows snapshot components 必须是数组")
    if windows_components != top_components:
        raise PlatformComponentsError(
            "Windows snapshot 顶层 components 与 windows-amd64 不一致"
        )
    identifiers = [
        item.get("id") if isinstance(item, dict) else None
        for item in windows_components
    ]
    if tuple(identifiers) != COMPONENT_ORDER:
        raise PlatformComponentsError(
            "Windows snapshot 组件顺序必须恰为 runtime/qemu/kernel/image"
        )
    for component, component_id in zip(windows_components, COMPONENT_ORDER):
        validate_standard_component(
            component, component_id, f"Windows snapshot {component_id}"
        )
    return snapshot, top_components


def build_components(platform, versions, qemu_metadata, windows_components):
    qemu_version, qemu_files, qemu_size = validate_qemu_metadata(
        qemu_metadata, platform
    )
    windows_by_id = {item["id"]: item for item in windows_components}
    shared = []
    for component_id in ("kernel", "image"):
        component = copy.deepcopy(windows_by_id[component_id])
        platforms = component["platforms"]
        if platform not in platforms:
            platforms.append(platform)
        validate_component_platforms(platforms, platform, f"{component_id}.platforms")
        shared.append(component)

    runtime = {
        "id": "runtime",
        "version": versions["runtime"],
        "tier": 1,
        "required": True,
        "asset": "",
        "size": 0,
        "sha256": "",
        "kind": "bundled",
        "target": "install",
        "files": [],
        "bundled": True,
        "platforms": [platform],
    }
    qemu = {
        "id": "qemu",
        "version": qemu_version,
        "tier": 2,
        "required": True,
        "asset": "",
        "size": qemu_size,
        "sha256": "",
        "kind": "bundled",
        "target": "data",
        "files": copy.deepcopy(qemu_files),
        "bundled": True,
        "platforms": [platform],
        "source": copy.deepcopy(qemu_metadata["source"]),
        "license": copy.deepcopy(qemu_metadata["license"]),
    }
    return [runtime, qemu, *shared]


def build_slim_components(full_components, platform, versions):
    if platform not in SUPPORTED_PLATFORMS:
        raise PlatformComponentsError(f"不支持的 slim platform: {platform!r}")
    validate_platform_fragment(
        {"schema": 1, "platform": platform, "components": full_components},
        platform,
    )
    if not isinstance(versions, dict):
        raise PlatformComponentsError("slim 组件版本必须是对象")
    qemu_version = validate_qemu_version(
        versions.get("qemu"), "slim qemu.version"
    )
    os_name = platform.split("-", 1)[0]
    install_hint = SLIM_QEMU_INSTALL_HINTS.get(os_name)
    if install_hint is None:
        raise PlatformComponentsError(f"slim platform 缺少 QEMU installHint: {platform}")

    slim = [
        copy.deepcopy(full_components[0]),
        {
            "id": "qemu",
            "version": qemu_version,
            "tier": 2,
            "required": True,
            "asset": "",
            "size": 0,
            "sha256": "",
            "kind": "system",
            "target": "data",
            "files": [],
            "provider": "system",
            "installHint": install_hint,
            "platforms": [platform],
        },
        copy.deepcopy(full_components[2]),
        copy.deepcopy(full_components[3]),
    ]
    validate_slim_components(
        slim, platform, qemu_version, full_components=full_components
    )
    return slim


def validate_platform_fragment(fragment, platform):
    if not isinstance(fragment, dict):
        raise PlatformComponentsError("fragment 必须是对象")
    if set(fragment) != {"schema", "platform", "components"}:
        raise PlatformComponentsError(
            "fragment 字段必须恰为 schema/platform/components"
        )
    if fragment.get("schema") != 1:
        raise PlatformComponentsError("fragment schema 必须为 1")
    if fragment.get("platform") != platform:
        raise PlatformComponentsError("fragment platform 与 CLI 不一致")
    components = fragment.get("components")
    if not isinstance(components, list):
        raise PlatformComponentsError("fragment components 必须是数组")
    identifiers = [
        item.get("id") if isinstance(item, dict) else None for item in components
    ]
    if tuple(identifiers) != COMPONENT_ORDER:
        raise PlatformComponentsError(
            "fragment 组件顺序必须恰为 runtime/qemu/kernel/image"
        )

    runtime = components[0]
    runtime_keys = COMMON_COMPONENT_KEYS | {"bundled"}
    if set(runtime) != runtime_keys:
        raise PlatformComponentsError("fragment runtime 字段非法")
    if (runtime.get("version") != validate_version(
            runtime.get("version"), "fragment runtime.version") or
            runtime.get("tier") != 1 or runtime.get("required") is not True or
            runtime.get("asset") != "" or runtime.get("size") != 0 or
            runtime.get("sha256") != "" or runtime.get("kind") != "bundled" or
            runtime.get("target") != "install" or runtime.get("files") != [] or
            runtime.get("bundled") is not True or
            runtime.get("platforms") != [platform]):
        raise PlatformComponentsError("fragment runtime bundled 节点非法")

    qemu = components[1]
    qemu_keys = COMMON_COMPONENT_KEYS | {"bundled", "source", "license"}
    if set(qemu) != qemu_keys:
        raise PlatformComponentsError("fragment qemu 字段非法")
    validate_qemu_version(qemu.get("version"), "fragment qemu.version")
    if (qemu.get("tier") != 2 or qemu.get("required") is not True or
            qemu.get("asset") != "" or qemu.get("sha256") != "" or
            qemu.get("kind") != "bundled" or qemu.get("target") != "data" or
            qemu.get("bundled") is not True or
            qemu.get("platforms") != [platform]):
        raise PlatformComponentsError("fragment qemu bundled 节点非法")
    qemu_files, qemu_size = validate_file_records(
        qemu.get("files"), "fragment qemu.files", prefix="qemu/"
    )
    if qemu.get("size") != qemu_size:
        raise PlatformComponentsError("fragment qemu.size 不等于 files 总大小")
    qemu_paths = {item["path"] for item in qemu_files}
    if not REQUIRED_QEMU_FILES.issubset(qemu_paths):
        raise PlatformComponentsError("fragment qemu.files 缺少必需记录")
    validate_source_and_license(
        qemu.get("source"), qemu.get("license"), qemu_paths, "fragment qemu"
    )

    validate_standard_component(components[2], "kernel", "fragment kernel")
    validate_standard_component(components[3], "image", "fragment image")
    validate_component_platforms(
        components[2]["platforms"], platform, "fragment kernel.platforms"
    )
    validate_component_platforms(
        components[3]["platforms"], platform, "fragment image.platforms"
    )


def validate_slim_components(components, platform, qemu_version,
                             full_components=None):
    if platform not in SUPPORTED_PLATFORMS:
        raise PlatformComponentsError(f"不支持的 slim platform: {platform!r}")
    expected_qemu_version = validate_qemu_version(
        qemu_version, "slim qemu.version"
    )
    if not isinstance(components, list):
        raise PlatformComponentsError("slim components 必须是数组")
    identifiers = [
        item.get("id") if isinstance(item, dict) else None for item in components
    ]
    if tuple(identifiers) != COMPONENT_ORDER:
        raise PlatformComponentsError(
            "slim 组件顺序必须恰为 runtime/qemu/kernel/image"
        )

    runtime = components[0]
    runtime_keys = COMMON_COMPONENT_KEYS | {"bundled"}
    if set(runtime) != runtime_keys:
        raise PlatformComponentsError("slim runtime 字段非法")
    validate_version(runtime.get("version"), "slim runtime.version")
    if (runtime.get("tier") != 1 or isinstance(runtime.get("tier"), bool) or
            runtime.get("required") is not True or runtime.get("asset") != "" or
            runtime.get("size") != 0 or isinstance(runtime.get("size"), bool) or
            runtime.get("sha256") != "" or runtime.get("kind") != "bundled" or
            runtime.get("target") != "install" or runtime.get("files") != [] or
            runtime.get("bundled") is not True or
            runtime.get("platforms") != [platform]):
        raise PlatformComponentsError("slim runtime bundled 节点非法")

    qemu = components[1]
    qemu_keys = COMMON_COMPONENT_KEYS | {"provider", "installHint"}
    if set(qemu) != qemu_keys:
        raise PlatformComponentsError("slim qemu 字段非法")
    validated_version = validate_qemu_version(qemu.get("version"), "slim qemu.version")
    os_name = platform.split("-", 1)[0]
    expected_hint = SLIM_QEMU_INSTALL_HINTS[os_name]
    if (validated_version != expected_qemu_version or qemu.get("tier") != 2 or
            isinstance(qemu.get("tier"), bool) or
            qemu.get("required") is not True or qemu.get("asset") != "" or
            qemu.get("size") != 0 or isinstance(qemu.get("size"), bool) or
            qemu.get("sha256") != "" or qemu.get("kind") != "system" or
            qemu.get("target") != "data" or qemu.get("files") != [] or
            qemu.get("provider") != "system" or
            qemu.get("installHint") != expected_hint or
            qemu.get("platforms") != [platform]):
        raise PlatformComponentsError("slim qemu system 节点非法")

    validate_standard_component(components[2], "kernel", "slim kernel")
    validate_standard_component(components[3], "image", "slim image")
    validate_component_platforms(
        components[2]["platforms"], platform, "slim kernel.platforms"
    )
    validate_component_platforms(
        components[3]["platforms"], platform, "slim image.platforms"
    )

    if full_components is not None:
        validate_platform_fragment(
            {"schema": 1, "platform": platform, "components": full_components},
            platform,
        )
        if (components[0] != full_components[0] or
                components[2:] != full_components[2:]):
            raise PlatformComponentsError(
                "slim runtime/kernel/image 必须与 full components 一致"
            )
    return components


def build_snapshot(snapshot, platform, components, label="snapshot-output"):
    channels = {}
    for key, channel in snapshot["channels"].items():
        if not isinstance(key, str) or PLATFORM_RE.fullmatch(key) is None:
            raise PlatformComponentsError(f"Windows snapshot channel 非法: {key!r}")
        if not isinstance(channel, dict) or not isinstance(channel.get("components"), list):
            raise PlatformComponentsError(
                f"Windows snapshot channel {key} 缺少 components"
            )
        channels[key] = {"components": copy.deepcopy(channel["components"])}
    channels[platform] = {"components": copy.deepcopy(components)}
    result = {
        "schema": 4,
        "channels": channels,
        "components": copy.deepcopy(snapshot["components"]),
    }
    if "app" in result or "generated" in result:
        raise PlatformComponentsError(f"{label} 不得含 app/generated")
    if result["components"] != result["channels"]["windows-amd64"]["components"]:
        raise PlatformComponentsError(f"{label} Windows components 镜像不一致")
    if result["channels"][platform]["components"] != components:
        raise PlatformComponentsError(f"{label} 当前 channel 写入失败")
    return result


def json_bytes(value):
    return (json.dumps(
        value,
        ensure_ascii=False,
        indent=2,
        sort_keys=True,
        allow_nan=False,
    ) + "\n").encode("utf-8")


def prepare_json_target(raw, label):
    value = os.fspath(raw)
    if not value or "\x00" in value or ".." in Path(value).parts:
        raise PlatformComponentsError(f"{label} 为空、含 NUL 或含 ..")
    absolute = Path(os.path.abspath(value))
    if absolute.name in ("", ".", ".."):
        raise PlatformComponentsError(f"{label} 必须指向 JSON 文件")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    try:
        parent = absolute.parent.resolve(strict=True)
    except OSError as exc:
        raise PlatformComponentsError(f"{label} 父目录不可用: {absolute.parent}") from exc
    target = parent / absolute.name
    if target.is_symlink():
        raise PlatformComponentsError(f"{label} 不能是符号链接: {target}")
    if target.exists() and not target.is_file():
        raise PlatformComponentsError(f"{label} 不是 regular file: {target}")
    return target


def write_temporary(target, data):
    descriptor, name = tempfile.mkstemp(
        prefix=f".{target.name}.", suffix=".tmp", dir=target.parent
    )
    temporary = Path(name)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(data)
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
    descriptor, name = tempfile.mkstemp(
        prefix=f".{target.name}.backup-", dir=target.parent
    )
    os.close(descriptor)
    path = Path(name)
    path.unlink()
    return path


def commit_json_files(entries):
    targets = [target for target, _data in entries]
    if len({os.path.abspath(os.fspath(target)) for target in targets}) != len(targets):
        raise PlatformComponentsError("JSON 输出不能是同一文件")
    temporaries = {}
    backups = {}
    moved = []
    try:
        for target, data in entries:
            temporaries[target] = write_temporary(target, data)
        for target in targets:
            if target.is_symlink():
                raise PlatformComponentsError(f"JSON 输出不能是符号链接: {target}")
            if target.exists():
                if not target.is_file():
                    raise PlatformComponentsError(f"JSON 输出不是 regular file: {target}")
                backup = reserve_backup_path(target)
                os.replace(target, backup)
                backups[target] = backup
        for target in targets:
            os.replace(temporaries[target], target)
            moved.append(target)
            fsync_directory(target.parent)
    except BaseException:
        for target in reversed(moved):
            with contextlib.suppress(OSError):
                target.unlink()
        for target, backup in reversed(list(backups.items())):
            with contextlib.suppress(OSError):
                if backup.exists():
                    os.replace(backup, target)
        raise
    finally:
        for temporary in temporaries.values():
            with contextlib.suppress(OSError):
                temporary.unlink()
    for backup in backups.values():
        with contextlib.suppress(OSError):
            backup.unlink()


def parse_arguments(argv=None):
    parser = argparse.ArgumentParser(
        description="从 stage-qemu metadata 构造 full fragment 与 full/slim snapshot"
    )
    parser.add_argument(
        "--platform", required=True, choices=SUPPORTED_PLATFORMS,
        help="目标 channel",
    )
    parser.add_argument(
        "--qemu-metadata", required=True, help="stage-qemu.py schema 1 metadata"
    )
    parser.add_argument(
        "--windows-snapshot", default=os.fspath(DEFAULT_WINDOWS_SNAPSHOT),
        help="Windows schema 4 组件快照",
    )
    parser.add_argument(
        "--components-version", default=os.fspath(DEFAULT_COMPONENT_VERSIONS),
        help="组件版本 JSON",
    )
    parser.add_argument(
        "--output", required=True, help="输出 schema 1 平台组件 fragment"
    )
    parser.add_argument(
        "--snapshot-output", default="",
        help="可选：输出当前 channel 使用 bundled QEMU 的 full schema 4 snapshot",
    )
    parser.add_argument(
        "--slim-snapshot-output", default="",
        help="可选：输出当前 channel 使用 system QEMU 的 slim schema 4 snapshot",
    )
    return parser, parser.parse_args(argv)


def main(argv=None):
    parser, args = parse_arguments(argv)
    try:
        versions = read_component_versions(args.components_version)
        qemu_metadata = read_json(args.qemu_metadata, "QEMU metadata")
        snapshot, windows_components = read_windows_snapshot(args.windows_snapshot)
        components = build_components(
            args.platform, versions, qemu_metadata, windows_components
        )
        fragment = {
            "schema": 1,
            "platform": args.platform,
            "components": components,
        }
        validate_platform_fragment(fragment, args.platform)

        outputs = [(prepare_json_target(args.output, "--output"), json_bytes(fragment))]
        full_snapshot_path = None
        slim_snapshot_path = None
        if args.snapshot_output:
            full_snapshot_path = prepare_json_target(
                args.snapshot_output, "--snapshot-output"
            )
            full_snapshot = build_snapshot(
                snapshot, args.platform, components, label="--snapshot-output"
            )
            outputs.append((full_snapshot_path, json_bytes(full_snapshot)))
        if args.slim_snapshot_output:
            slim_components = build_slim_components(
                components, args.platform, versions
            )
            slim_snapshot_path = prepare_json_target(
                args.slim_snapshot_output, "--slim-snapshot-output"
            )
            slim_snapshot = build_snapshot(
                snapshot,
                args.platform,
                slim_components,
                label="--slim-snapshot-output",
            )
            outputs.append((slim_snapshot_path, json_bytes(slim_snapshot)))
        commit_json_files(outputs)
        print(
            f"{outputs[0][0]}: platform={args.platform}, "
            f"components={len(components)}, qemu_files={len(components[1]['files'])}"
        )
        if full_snapshot_path is not None:
            print(
                f"{full_snapshot_path}: schema=4, variant=full, "
                f"channels include {args.platform}"
            )
        if slim_snapshot_path is not None:
            print(
                f"{slim_snapshot_path}: schema=4, variant=slim, "
                f"channels include {args.platform}"
            )
    except (PlatformComponentsError, OSError, ValueError, TypeError) as exc:
        parser.exit(1, f"platform-components: {exc}\n")


if __name__ == "__main__":
    main()

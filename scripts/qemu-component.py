#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Pack, verify, extract, and manage native QEMU component locks."""

import argparse
import contextlib
import hashlib
import json
import os
import re
import secrets
import shutil
import stat
import sys
import tempfile
import zipfile
from dataclasses import dataclass
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
if os.fspath(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, os.fspath(SCRIPT_DIR))

import artifact_utils as au


SUPPORTED_PLATFORMS = (
    "darwin-amd64",
    "darwin-arm64",
    "linux-amd64",
)
METADATA_MEMBER = "component-metadata.json"
QEMU_VERSION_RE = re.compile(r"[0-9][0-9A-Za-z.+-]*")
SHA256_RE = re.compile(r"[0-9a-f]{64}")
COMMIT_RE = re.compile(r"[0-9a-f]{40}")
REVISION_RE = re.compile(r"[1-9][0-9]*")
REQUIRED_QEMU_FILES = {
    "qemu/bin/qemu-system-x86_64",
    "qemu/bin/qemu-img",
    "qemu/share/qemu/bios-256k.bin",
}
REQUIRED_EXECUTABLES = {
    "qemu/bin/qemu-system-x86_64",
    "qemu/bin/qemu-img",
}
LOCK_KEYS = {
    "platform",
    "componentVersion",
    "qemuVersion",
    "releaseTag",
    "sourceCommit",
    "runner",
    "archive",
    "metadata",
    "contentSha256",
}
ARCHIVE_LOCK_KEYS = {"asset", "size", "sha256"}
METADATA_LOCK_KEYS = {"size", "sha256"}
METADATA_KEYS = {
    "schema",
    "platform",
    "guest",
    "version",
    "files",
    "source",
    "license",
}
FILE_RECORD_KEYS = {"path", "size", "sha256"}
FRAGMENT_KEYS = {"schema", "platform", "components"}
TOTAL_LOCK_KEYS = {"schema", "component", "platforms"}


class QEMUComponentError(RuntimeError):
    pass


@dataclass
class PayloadFile:
    relative: str
    archive_path: str
    source: Path
    size: int
    sha256: str
    mode: int
    identity: tuple


@dataclass
class VerifiedArchive:
    archive: zipfile.ZipFile
    infos: dict
    metadata: dict
    metadata_bytes: bytes
    records: list
    lock: dict


def _stat_identity(info):
    size = info.st_size
    mtime = getattr(info, "st_mtime_ns", None)
    if mtime is None:
        mtime = int(info.st_mtime * 1e9)
    if os.name == "nt":
        return size, mtime
    ctime = getattr(info, "st_ctime_ns", None)
    if ctime is None:
        ctime = int(info.st_ctime * 1e9)
    return info.st_dev, info.st_ino, size, mtime, ctime


def _object_without_duplicates(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"JSON 对象含重复字段: {key}")
        result[key] = value
    return result


def _reject_json_constant(value):
    raise ValueError(f"JSON 含非法数值: {value}")


def _parse_json_bytes(data, label):
    try:
        text = data.decode("utf-8")
        value = json.loads(
            text,
            object_pairs_hook=_object_without_duplicates,
            parse_constant=_reject_json_constant,
        )
    except (UnicodeError, ValueError, TypeError) as exc:
        raise QEMUComponentError(f"{label} JSON 无法解析: {exc}") from exc
    if not isinstance(value, dict):
        raise QEMUComponentError(f"{label} 顶层必须是对象")
    return value


@contextlib.contextmanager
def _open_regular_binary(path, label):
    supplied = Path(os.path.abspath(os.fspath(path)))
    try:
        before = supplied.lstat()
    except OSError as exc:
        raise QEMUComponentError(f"{label} 不存在: {supplied}") from exc
    if stat.S_ISLNK(before.st_mode) or not stat.S_ISREG(before.st_mode):
        raise QEMUComponentError(f"{label} 不是 regular file: {supplied}")

    flags = os.O_RDONLY
    if hasattr(os, "O_NOFOLLOW"):
        flags |= os.O_NOFOLLOW
    try:
        descriptor = os.open(supplied, flags)
    except OSError as exc:
        raise QEMUComponentError(f"无法打开 {label}: {supplied}: {exc}") from exc
    try:
        opened = os.fstat(descriptor)
        if not stat.S_ISREG(opened.st_mode):
            raise QEMUComponentError(f"{label} 不是 regular file: {supplied}")
        if _stat_identity(before) != _stat_identity(opened):
            raise QEMUComponentError(f"{label} 在打开时发生变化: {supplied}")
        with os.fdopen(descriptor, "rb", closefd=True) as stream:
            descriptor = -1
            yield stream, opened
            after = os.fstat(stream.fileno())
            if _stat_identity(opened) != _stat_identity(after):
                raise QEMUComponentError(f"{label} 在读取时发生变化: {supplied}")
    finally:
        if descriptor >= 0:
            os.close(descriptor)


def _read_regular_bytes(path, label):
    with _open_regular_binary(path, label) as (stream, _info):
        data = stream.read()
    return data


def _read_json(path, label):
    data = _read_regular_bytes(path, label)
    return data, _parse_json_bytes(data, label)


def _require_exact_keys(value, expected, label):
    if not isinstance(value, dict):
        raise QEMUComponentError(f"{label} 必须是对象")
    actual = set(value)
    if actual != expected:
        missing = sorted(expected - actual)
        extra = sorted(actual - expected)
        raise QEMUComponentError(
            f"{label} 字段不符: missing={missing}, extra={extra}"
        )


def _validate_size(value, label, *, positive):
    minimum = 1 if positive else 0
    if (not isinstance(value, int) or isinstance(value, bool) or
            value < minimum):
        qualifier = "正整数" if positive else "非负整数"
        raise QEMUComponentError(f"{label} 必须是{qualifier}: {value!r}")
    return value


def _validate_sha256(value, label):
    if not isinstance(value, str) or SHA256_RE.fullmatch(value) is None:
        raise QEMUComponentError(f"{label} 必须是小写 SHA256: {value!r}")
    return value


def _validate_qemu_version(value, label):
    if not isinstance(value, str) or QEMU_VERSION_RE.fullmatch(value) is None:
        raise QEMUComponentError(f"{label} 非法: {value!r}")
    return value


def expected_asset(component_version, platform):
    return f"pwnbox-qemu-{component_version}-{platform}.zip"


def expected_release_tag(component_version, platform):
    return f"component-qemu-{platform}-v{component_version}"


def _validate_asset(value, component_version, platform, label):
    expected = expected_asset(component_version, platform)
    if value != expected:
        raise QEMUComponentError(
            f"{label} 必须为 {expected}: {value!r}"
        )
    return value


def validate_lock(value):
    _require_exact_keys(value, LOCK_KEYS, "lock entry")
    platform = value.get("platform")
    if platform not in SUPPORTED_PLATFORMS:
        raise QEMUComponentError(f"lock platform 非法: {platform!r}")

    qemu_version = _validate_qemu_version(
        value.get("qemuVersion"), "lock qemuVersion"
    )
    component_version = value.get("componentVersion")
    prefix = qemu_version + "-r"
    if (not isinstance(component_version, str) or
            not component_version.startswith(prefix) or
            REVISION_RE.fullmatch(component_version[len(prefix):]) is None):
        raise QEMUComponentError(
            "lock componentVersion 必须是 <qemuVersion>-r<正整数>: "
            f"{component_version!r}"
        )

    release_tag = value.get("releaseTag")
    expected_tag = expected_release_tag(component_version, platform)
    if release_tag != expected_tag:
        raise QEMUComponentError(
            f"lock releaseTag 必须为 {expected_tag}: {release_tag!r}"
        )

    source_commit = value.get("sourceCommit")
    if not isinstance(source_commit, str) or COMMIT_RE.fullmatch(source_commit) is None:
        raise QEMUComponentError("lock sourceCommit 必须是 40 位 hex")

    runner = value.get("runner")
    if (not isinstance(runner, str) or not runner or
            runner != runner.strip() or
            any(ord(character) < 32 or ord(character) == 127
                for character in runner)):
        raise QEMUComponentError(f"lock runner 非法: {runner!r}")

    archive = value.get("archive")
    _require_exact_keys(archive, ARCHIVE_LOCK_KEYS, "lock archive")
    _validate_asset(
        archive.get("asset"), component_version, platform, "lock archive.asset"
    )
    _validate_size(archive.get("size"), "lock archive.size", positive=True)
    _validate_sha256(archive.get("sha256"), "lock archive.sha256")

    metadata = value.get("metadata")
    _require_exact_keys(metadata, METADATA_LOCK_KEYS, "lock metadata")
    _validate_size(metadata.get("size"), "lock metadata.size", positive=True)
    _validate_sha256(metadata.get("sha256"), "lock metadata.sha256")
    _validate_sha256(value.get("contentSha256"), "lock contentSha256")
    return value


def load_lock(path):
    _data, value = _read_json(path, "lock entry")
    return validate_lock(value)


def validate_total_lock(value):
    _require_exact_keys(value, TOTAL_LOCK_KEYS, "total lock")
    if (not isinstance(value.get("schema"), int) or
            isinstance(value.get("schema"), bool) or
            value.get("schema") != 1):
        raise QEMUComponentError("total lock schema 必须为 1")
    if value.get("component") != "qemu":
        raise QEMUComponentError("total lock component 必须为 qemu")
    platforms = value.get("platforms")
    if not isinstance(platforms, dict):
        raise QEMUComponentError("total lock platforms 必须是对象")
    if set(platforms) != set(SUPPORTED_PLATFORMS):
        raise QEMUComponentError(
            "total lock platforms 必须恰为 " +
            "/".join(SUPPORTED_PLATFORMS)
        )

    canonical_platforms = {}
    for platform in SUPPORTED_PLATFORMS:
        entry = validate_lock(platforms[platform])
        if entry.get("platform") != platform:
            raise QEMUComponentError(
                f"total lock platform key/value 不符: "
                f"{platform} != {entry.get('platform')!r}"
            )
        canonical_platforms[platform] = entry
    return {
        "schema": 1,
        "component": "qemu",
        "platforms": canonical_platforms,
    }


def load_total_lock(path):
    _reject_parent_components(path, "total lock")
    _data, value = _read_json(path, "total lock")
    return validate_total_lock(value)


def _normalize_relative(value, label):
    if not isinstance(value, str):
        raise QEMUComponentError(f"{label} 必须是字符串")
    if not value or "\x00" in value or "\\" in value:
        raise QEMUComponentError(f"{label} 不是规范相对路径: {value!r}")
    if any(ord(character) < 32 or ord(character) == 127 for character in value):
        raise QEMUComponentError(f"{label} 含控制字符: {value!r}")
    if ":" in value or value.startswith("/"):
        raise QEMUComponentError(f"{label} 不是安全相对路径: {value!r}")
    parts = value.split("/")
    if any(part in ("", ".", "..") for part in parts):
        raise QEMUComponentError(f"{label} 不是规范相对路径: {value!r}")
    return value


def _validate_path_collisions(paths, label):
    nodes = {}
    for path in paths:
        parts = path.split("/")
        for index in range(1, len(parts) + 1):
            prefix = "/".join(parts[:index])
            kind = "file" if index == len(parts) else "directory"
            folded = prefix.casefold()
            existing = nodes.get(folded)
            if existing is None:
                nodes[folded] = (prefix, kind)
                continue
            old_path, old_kind = existing
            if old_path != prefix:
                raise QEMUComponentError(
                    f"{label} 含大小写冲突: {old_path}, {prefix}"
                )
            if old_kind != kind:
                raise QEMUComponentError(
                    f"{label} 含文件/目录冲突: {prefix}"
                )
            if kind == "file" and index == len(parts):
                raise QEMUComponentError(f"{label} 含重复路径: {prefix}")


def _validate_file_records(value, label):
    if not isinstance(value, list) or not value:
        raise QEMUComponentError(f"{label} 必须是非空数组")
    records = []
    previous = ""
    for item in value:
        _require_exact_keys(item, FILE_RECORD_KEYS, f"{label} 文件记录")
        path = _normalize_relative(item.get("path"), f"{label}.path")
        if not path.startswith("qemu/"):
            raise QEMUComponentError(f"{label}.path 必须位于 qemu/: {path}")
        if path <= previous:
            raise QEMUComponentError(f"{label} 必须按 path 唯一升序排列")
        previous = path
        size = _validate_size(
            item.get("size"), f"{label}.{path}.size", positive=False
        )
        digest = _validate_sha256(
            item.get("sha256"), f"{label}.{path}.sha256"
        )
        records.append({"path": path, "size": size, "sha256": digest})
    _validate_path_collisions(
        [record["path"] for record in records], f"{label}.path"
    )
    return records


def content_fingerprint(records):
    return au.fingerprint_entries([
        {
            "arc": record["path"],
            "size": record["size"],
            "sha256": record["sha256"],
        }
        for record in records
    ])


def validate_metadata(value, expected_platform=None):
    _require_exact_keys(value, METADATA_KEYS, "QEMU metadata")
    if not isinstance(value.get("schema"), int) or isinstance(value.get("schema"), bool) \
            or value.get("schema") != 1:
        raise QEMUComponentError("QEMU metadata schema 必须为 1")
    platform = value.get("platform")
    if platform not in SUPPORTED_PLATFORMS:
        raise QEMUComponentError(f"QEMU metadata platform 非法: {platform!r}")
    if expected_platform is not None and platform != expected_platform:
        raise QEMUComponentError(
            f"QEMU metadata platform 不符: {platform!r} != {expected_platform}"
        )
    if value.get("guest") != "x86_64":
        raise QEMUComponentError("QEMU metadata guest 必须为 x86_64")
    version = _validate_qemu_version(value.get("version"), "QEMU metadata version")
    records = _validate_file_records(value.get("files"), "QEMU metadata files")
    paths = {record["path"] for record in records}
    missing = REQUIRED_QEMU_FILES - paths
    if missing:
        raise QEMUComponentError(
            "QEMU metadata 缺少必需文件: " + ", ".join(sorted(missing))
        )

    source = value.get("source")
    license_data = value.get("license")
    if not isinstance(source, dict):
        raise QEMUComponentError("QEMU metadata source 必须是对象")
    if not isinstance(license_data, dict):
        raise QEMUComponentError("QEMU metadata license 必须是对象")
    notice = source.get("notice")
    if not isinstance(notice, str) or notice not in paths:
        raise QEMUComponentError("QEMU metadata source.notice 未列入 files")
    if license_data.get("sourceNotice") != notice:
        raise QEMUComponentError(
            "QEMU metadata license.sourceNotice 与 source.notice 不一致"
        )
    license_files = license_data.get("files")
    if not isinstance(license_files, list) or not license_files:
        raise QEMUComponentError("QEMU metadata license.files 必须是非空数组")
    seen = set()
    for path in license_files:
        normalized = _normalize_relative(path, "QEMU metadata license.files")
        if normalized in seen:
            raise QEMUComponentError(
                f"QEMU metadata license.files 含重复路径: {normalized}"
            )
        if normalized not in paths:
            raise QEMUComponentError(
                f"QEMU metadata license.files 含未列入 files 的路径: {normalized}"
            )
        seen.add(normalized)
    return {
        "platform": platform,
        "version": version,
        "records": records,
        "contentSha256": content_fingerprint(records),
    }


def _reject_parent_components(raw, label):
    value = os.fspath(raw)
    if not value or "\x00" in value:
        raise QEMUComponentError(f"{label} 为空或含 NUL")
    if ".." in Path(value).parts:
        raise QEMUComponentError(f"{label} 含 ..: {value}")


def _prepare_file_target(raw, label, suffix=None):
    _reject_parent_components(raw, label)
    absolute = Path(os.path.abspath(os.fspath(raw)))
    if absolute.name in ("", ".", ".."):
        raise QEMUComponentError(f"{label} 必须指向文件")
    if suffix is not None and not absolute.name.endswith(suffix):
        raise QEMUComponentError(f"{label} 必须以 {suffix} 结尾")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    try:
        parent = absolute.parent.resolve(strict=True)
    except OSError as exc:
        raise QEMUComponentError(f"{label} 父目录不可用: {absolute.parent}") from exc
    target = parent / absolute.name
    if target.is_symlink():
        raise QEMUComponentError(f"{label} 不能是符号链接: {target}")
    if target.exists() and not target.is_file():
        raise QEMUComponentError(f"{label} 不是 regular file: {target}")
    return target


def _same_existing_file(left, right):
    try:
        return os.path.samefile(left, right)
    except OSError:
        return os.path.abspath(os.fspath(left)) == os.path.abspath(os.fspath(right))


def assemble_lock(entry_paths, output):
    if not isinstance(entry_paths, (list, tuple)) or len(entry_paths) != 3:
        raise QEMUComponentError("assemble-lock 必须恰含三个 --entry")

    entries = {}
    source_paths = []
    source_identities = {}
    for raw_path in entry_paths:
        _reject_parent_components(raw_path, "--entry")
        supplied = Path(os.path.abspath(os.fspath(raw_path)))
        entry = load_lock(supplied)
        try:
            resolved = supplied.resolve(strict=True)
            info = resolved.stat()
        except OSError as exc:
            raise QEMUComponentError(f"--entry 无法解析: {supplied}") from exc
        identity = (info.st_dev, info.st_ino)
        if resolved in source_paths or identity in source_identities:
            raise QEMUComponentError(f"--entry 重复: {supplied}")
        platform = entry["platform"]
        if platform in entries:
            raise QEMUComponentError(f"--entry platform 重复: {platform}")
        source_paths.append(resolved)
        source_identities[identity] = platform
        entries[platform] = entry

    if set(entries) != set(SUPPORTED_PLATFORMS):
        raise QEMUComponentError(
            "assemble-lock platforms 必须恰为 " +
            "/".join(SUPPORTED_PLATFORMS)
        )
    total = validate_total_lock({
        "schema": 1,
        "component": "qemu",
        "platforms": entries,
    })
    target = _prepare_file_target(output, "--output", suffix=".json")
    if any(_same_existing_file(target, source) for source in source_paths):
        raise QEMUComponentError("--output 不能与 --entry 是同一文件")
    au.atomic_write_json(target, total, mode=0o644)
    return total


def select_lock(lock_path, platform, output):
    if platform not in SUPPORTED_PLATFORMS:
        raise QEMUComponentError(f"不支持的 platform: {platform!r}")
    _reject_parent_components(lock_path, "--lock")
    source = Path(os.path.abspath(os.fspath(lock_path)))
    total = load_total_lock(source)
    target = _prepare_file_target(output, "--output", suffix=".json")
    if _same_existing_file(target, source):
        raise QEMUComponentError("--output 不能与 --lock 是同一文件")
    entry = total["platforms"][platform]
    au.atomic_write_json(target, entry, mode=0o644)
    return entry


def _prepare_payload_root(raw):
    _reject_parent_components(raw, "--payload")
    supplied = Path(os.path.abspath(os.fspath(raw)))
    if supplied.is_symlink():
        raise QEMUComponentError(f"payload 不能是符号链接: {supplied}")
    try:
        root = supplied.resolve(strict=True)
    except OSError as exc:
        raise QEMUComponentError(f"payload 不存在: {supplied}") from exc
    if not root.is_dir():
        raise QEMUComponentError(f"payload 不是目录: {root}")

    try:
        entries = sorted(os.scandir(root), key=lambda entry: entry.name)
    except OSError as exc:
        raise QEMUComponentError(f"无法读取 payload: {root}: {exc}") from exc
    names = [entry.name for entry in entries]
    if names != ["bin", "lib", "share"]:
        raise QEMUComponentError(
            f"payload 顶层必须恰为 bin/lib/share: {names}"
        )
    for entry in entries:
        info = entry.stat(follow_symlinks=False)
        if stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode):
            raise QEMUComponentError(
                f"payload 顶层必须是目录: {entry.path}"
            )
    return root


def _scan_payload(payload, metadata_records):
    root = _prepare_payload_root(payload)
    found = []

    def walk(directory, parts):
        try:
            entries = sorted(os.scandir(directory), key=lambda entry: entry.name)
        except OSError as exc:
            raise QEMUComponentError(f"无法读取 payload 目录 {directory}: {exc}") from exc
        for entry in entries:
            child_parts = (*parts, entry.name)
            relative = "/".join(child_parts)
            _normalize_relative(relative, "payload path")
            info = entry.stat(follow_symlinks=False)
            if stat.S_ISLNK(info.st_mode):
                raise QEMUComponentError(f"payload 含符号链接: {entry.path}")
            path = Path(entry.path)
            if stat.S_ISDIR(info.st_mode):
                walk(path, child_parts)
                continue
            if not stat.S_ISREG(info.st_mode):
                raise QEMUComponentError(f"payload 含特殊文件: {entry.path}")
            archive_path = "qemu/" + relative
            found.append(PayloadFile(
                relative=relative,
                archive_path=archive_path,
                source=path,
                size=int(info.st_size),
                sha256="",
                mode=stat.S_IMODE(info.st_mode),
                identity=_stat_identity(info),
            ))

    walk(root, ())
    found.sort(key=lambda item: item.archive_path)
    _validate_path_collisions(
        [item.archive_path for item in found], "payload path"
    )

    expected = {record["path"]: record for record in metadata_records}
    actual = {item.archive_path: item for item in found}
    if set(actual) != set(expected):
        raise QEMUComponentError(
            "payload 文件集不符: "
            f"missing={sorted(set(expected) - set(actual))}, "
            f"extra={sorted(set(actual) - set(expected))}"
        )

    for item in found:
        record = expected[item.archive_path]
        if item.size != record["size"]:
            raise QEMUComponentError(
                f"payload size 不符: {item.archive_path} "
                f"({item.size} != {record['size']})"
            )
        try:
            item.sha256 = au.sha256_file(item.source)
        except OSError as exc:
            raise QEMUComponentError(f"无法哈希 payload 文件: {item.source}: {exc}") from exc
        if item.sha256 != record["sha256"]:
            raise QEMUComponentError(f"payload SHA256 不符: {item.archive_path}")
        try:
            after = item.source.lstat()
        except OSError as exc:
            raise QEMUComponentError(f"payload 文件在读取时消失: {item.source}") from exc
        if (_stat_identity(after) != item.identity or
                stat.S_IMODE(after.st_mode) != item.mode or
                not stat.S_ISREG(after.st_mode)):
            raise QEMUComponentError(f"payload 文件在读取时发生变化: {item.source}")

    by_path = {item.archive_path: item for item in found}
    for path in REQUIRED_EXECUTABLES:
        if not (by_path[path].mode & stat.S_IXUSR):
            raise QEMUComponentError(f"payload QEMU 程序不可执行: {path}")
    return found


def _hash_stream(stream):
    digest = hashlib.sha256()
    size = 0
    while True:
        chunk = stream.read(au.CHUNK_SIZE)
        if not chunk:
            break
        digest.update(chunk)
        size += len(chunk)
    return size, digest.hexdigest()


def _write_component_archive(path, metadata_bytes, payload_files):
    try:
        with au.atomic_zipfile(path, zipfile.ZIP_DEFLATED, 6) as archive:
            au.write_zip_bytes(
                archive,
                metadata_bytes,
                METADATA_MEMBER,
                level=6,
                mode=0o644,
            )
            for item in payload_files:
                au.write_zip_file(
                    archive,
                    item.source,
                    item.archive_path,
                    level=6,
                    mode=item.mode,
                )
                try:
                    current = item.source.lstat()
                except OSError as exc:
                    raise QEMUComponentError(
                        f"payload 文件在打包时消失: {item.source}"
                    ) from exc
                if (_stat_identity(current) != item.identity or
                        stat.S_IMODE(current.st_mode) != item.mode or
                        not stat.S_ISREG(current.st_mode)):
                    raise QEMUComponentError(
                        f"payload 文件在打包时发生变化: {item.source}"
                    )
    except zipfile.BadZipFile as exc:
        raise QEMUComponentError(f"ZIP 创建失败: {exc}") from exc


def _validate_zip_info(info, expected_size, path):
    if info.filename != path:
        raise QEMUComponentError(f"ZIP 成员路径不符: {info.filename!r}")
    if info.date_time != au.FIXED_ZIP_TIME:
        raise QEMUComponentError(f"ZIP 成员时间非确定性: {path}")
    if info.compress_type != zipfile.ZIP_DEFLATED:
        raise QEMUComponentError(f"ZIP 成员压缩方式非法: {path}")
    if info.flag_bits & 0x1:
        raise QEMUComponentError(f"ZIP 成员不得加密: {path}")
    if info.create_system != 3:
        raise QEMUComponentError(f"ZIP 成员不是 Unix 属性: {path}")
    raw_mode = (info.external_attr >> 16) & 0xFFFF
    if not stat.S_ISREG(raw_mode):
        raise QEMUComponentError(f"ZIP 成员不是 regular file: {path}")
    mode = stat.S_IMODE(raw_mode)
    if path == METADATA_MEMBER and mode != 0o644:
        raise QEMUComponentError("component metadata mode 必须为 0644")
    if path in REQUIRED_EXECUTABLES and not (mode & stat.S_IXUSR):
        raise QEMUComponentError(f"ZIP QEMU 程序执行位缺失: {path}")
    if info.file_size != expected_size:
        raise QEMUComponentError(
            f"ZIP 成员 size 不符: {path} ({info.file_size} != {expected_size})"
        )
    return mode


def _read_and_hash_member(archive, info):
    digest = hashlib.sha256()
    size = 0
    try:
        with archive.open(info, "r") as stream:
            while True:
                chunk = stream.read(au.CHUNK_SIZE)
                if not chunk:
                    break
                digest.update(chunk)
                size += len(chunk)
    except (OSError, RuntimeError, zipfile.BadZipFile) as exc:
        raise QEMUComponentError(
            f"ZIP 成员读取失败: {info.filename}: {exc}"
        ) from exc
    if size != info.file_size:
        raise QEMUComponentError(
            f"ZIP 成员读取 size 不符: {info.filename} ({size} != {info.file_size})"
        )
    return size, digest.hexdigest()


def _validate_archive(archive, lock):
    if archive.comment:
        raise QEMUComponentError("ZIP archive comment 必须为空")
    infos = archive.infolist()
    names = [info.filename for info in infos]
    for name in names:
        _normalize_relative(name, "ZIP member")
    if len(names) != len(set(names)):
        raise QEMUComponentError("ZIP 含重复成员")
    _validate_path_collisions(names, "ZIP member")
    if not names or names[0] != METADATA_MEMBER:
        raise QEMUComponentError(
            f"ZIP 首成员必须是 {METADATA_MEMBER}"
        )

    by_name = {info.filename: info for info in infos}
    metadata_info = by_name[METADATA_MEMBER]
    _validate_zip_info(
        metadata_info, lock["metadata"]["size"], METADATA_MEMBER
    )
    _metadata_size, metadata_digest = _read_and_hash_member(
        archive, metadata_info
    )
    if metadata_digest != lock["metadata"]["sha256"]:
        raise QEMUComponentError("component metadata SHA256 与 lock 不符")
    try:
        with archive.open(metadata_info, "r") as stream:
            metadata_bytes = stream.read()
    except (OSError, RuntimeError, zipfile.BadZipFile) as exc:
        raise QEMUComponentError(f"component metadata 读取失败: {exc}") from exc
    if len(metadata_bytes) != lock["metadata"]["size"]:
        raise QEMUComponentError("component metadata size 与 lock 不符")
    metadata = _parse_json_bytes(metadata_bytes, "component metadata")
    metadata_info_value = validate_metadata(metadata, lock["platform"])
    if metadata.get("version") != lock["qemuVersion"]:
        raise QEMUComponentError(
            "component metadata version 与 lock qemuVersion 不符"
        )
    if metadata_info_value["contentSha256"] != lock["contentSha256"]:
        raise QEMUComponentError("component metadata contentSha256 与 lock 不符")

    records = metadata_info_value["records"]
    expected_names = [METADATA_MEMBER] + [record["path"] for record in records]
    if names != expected_names:
        raise QEMUComponentError(
            "ZIP 成员集不符: "
            f"missing={sorted(set(expected_names) - set(names))}, "
            f"extra={sorted(set(names) - set(expected_names))}, "
            "order_must_be_canonical=true"
        )

    record_by_path = {record["path"]: record for record in records}
    for path in expected_names[1:]:
        record = record_by_path[path]
        info = by_name[path]
        _validate_zip_info(info, record["size"], path)
        size, digest = _read_and_hash_member(archive, info)
        if size != record["size"] or digest != record["sha256"]:
            raise QEMUComponentError(
                f"ZIP 成员内容不符: {path} "
                f"size={size}, sha256={digest}"
            )

    return VerifiedArchive(
        archive=archive,
        infos=by_name,
        metadata=metadata,
        metadata_bytes=metadata_bytes,
        records=records,
        lock=lock,
    )


@contextlib.contextmanager
def _verified_archive(path, lock, asset_name=None):
    supplied = Path(os.path.abspath(os.fspath(path)))
    supplied_asset = asset_name or supplied.name
    if supplied_asset != lock["archive"]["asset"]:
        raise QEMUComponentError(
            f"archive 文件名与 lock asset 不符: "
            f"{supplied_asset!r} != {lock['archive']['asset']!r}"
        )
    with _open_regular_binary(supplied, "archive") as (stream, info):
        if info.st_size != lock["archive"]["size"]:
            raise QEMUComponentError(
                f"archive size 与 lock 不符: "
                f"{info.st_size} != {lock['archive']['size']}"
            )
        stream.seek(0)
        size, digest = _hash_stream(stream)
        if size != lock["archive"]["size"] or digest != lock["archive"]["sha256"]:
            raise QEMUComponentError(
                f"archive SHA256 与 lock 不符: size={size}, sha256={digest}"
            )
        stream.seek(0)
        try:
            with zipfile.ZipFile(stream, "r", allowZip64=True) as archive:
                verified = _validate_archive(archive, lock)
                yield verified
        except zipfile.BadZipFile as exc:
            raise QEMUComponentError(f"archive 不是有效 ZIP: {exc}") from exc
        finally:
            stream.seek(0)


def _json_bytes(value):
    return (json.dumps(
        value,
        ensure_ascii=False,
        indent=2,
        sort_keys=True,
        allow_nan=False,
    ) + "\n").encode("utf-8")


def _fsync_directory(path):
    try:
        descriptor = os.open(path, os.O_RDONLY)
    except OSError:
        return
    try:
        os.fsync(descriptor)
    except OSError:
        pass
    finally:
        os.close(descriptor)


def _commit_file(source, target):
    target = Path(target)
    backup = None
    if target.exists() or target.is_symlink():
        if target.is_symlink() or not target.is_file():
            raise QEMUComponentError(f"输出不能替换非 regular file: {target}")
        descriptor, raw_backup = tempfile.mkstemp(
            prefix=f".{target.name}.backup-", dir=target.parent
        )
        os.close(descriptor)
        backup = Path(raw_backup)
        backup.unlink()
        os.replace(target, backup)
    try:
        os.replace(source, target)
        os.chmod(target, 0o644)
        _fsync_directory(target.parent)
    except BaseException:
        if backup is not None and backup.exists():
            os.replace(backup, target)
        raise
    if backup is not None:
        with contextlib.suppress(OSError):
            backup.unlink()


def pack_component(platform, payload, metadata_path, component_version,
                   release_tag, source_commit, runner, output, lock_entry):
    if platform not in SUPPORTED_PLATFORMS:
        raise QEMUComponentError(f"不支持的 platform: {platform!r}")
    metadata_bytes, metadata = _read_json(metadata_path, "QEMU metadata")
    metadata_value = validate_metadata(metadata, platform)
    qemu_version = metadata_value["version"]
    if component_version != component_version.strip():
        raise QEMUComponentError("component version 含首尾空白")
    prefix = qemu_version + "-r"
    if (not isinstance(component_version, str) or
            not component_version.startswith(prefix) or
            REVISION_RE.fullmatch(component_version[len(prefix):]) is None):
        raise QEMUComponentError(
            f"component version 必须匹配 metadata.version={qemu_version}: "
            f"{component_version!r}"
        )
    if release_tag != expected_release_tag(component_version, platform):
        raise QEMUComponentError(
            f"release tag 必须为 {expected_release_tag(component_version, platform)}"
        )
    if not isinstance(source_commit, str) or COMMIT_RE.fullmatch(source_commit) is None:
        raise QEMUComponentError("source commit 必须是 40 位 hex")
    if (not isinstance(runner, str) or not runner or
            runner != runner.strip() or
            any(ord(character) < 32 or ord(character) == 127
                for character in runner)):
        raise QEMUComponentError(f"runner 非法: {runner!r}")

    output_target = _prepare_file_target(output, "--output", suffix=".zip")
    lock_target = _prepare_file_target(lock_entry, "--lock-entry", suffix=".json")
    if output_target == lock_target:
        raise QEMUComponentError("--output 与 --lock-entry 不能是同一文件")
    if output_target.name != expected_asset(component_version, platform):
        raise QEMUComponentError(
            f"--output basename 必须为 {expected_asset(component_version, platform)}"
        )

    payload_files = _scan_payload(payload, metadata_value["records"])
    descriptor, temporary_name = tempfile.mkstemp(
        prefix=f".{output_target.name}.", suffix=".tmp", dir=output_target.parent
    )
    os.close(descriptor)
    temporary = Path(temporary_name)
    temporary.unlink()
    try:
        _write_component_archive(temporary, metadata_bytes, payload_files)
        archive_size = temporary.stat().st_size
        archive_sha256 = au.sha256_file(temporary)
        lock = {
            "platform": platform,
            "componentVersion": component_version,
            "qemuVersion": qemu_version,
            "releaseTag": release_tag,
            "sourceCommit": source_commit,
            "runner": runner,
            "archive": {
                "asset": output_target.name,
                "size": archive_size,
                "sha256": archive_sha256,
            },
            "metadata": {
                "size": len(metadata_bytes),
                "sha256": hashlib.sha256(metadata_bytes).hexdigest(),
            },
            "contentSha256": metadata_value["contentSha256"],
        }
        validate_lock(lock)
        with _verified_archive(
            temporary, lock, asset_name=output_target.name
        ) as _verified:
            pass
        _commit_file(temporary, output_target)
        au.atomic_write_json(lock_target, lock, mode=0o644)
        return lock
    finally:
        with contextlib.suppress(OSError):
            temporary.unlink()


def verify_archive(archive, lock_entry):
    lock = load_lock(lock_entry)
    with _verified_archive(archive, lock) as verified:
        return verified.lock


def _prepare_output_directory(raw):
    _reject_parent_components(raw, "--output")
    supplied = Path(os.path.abspath(os.fspath(raw)))
    if supplied.name in ("", ".", ".."):
        raise QEMUComponentError("--output 必须指向目录")
    supplied.parent.mkdir(parents=True, exist_ok=True)
    try:
        parent = supplied.parent.resolve(strict=True)
    except OSError as exc:
        raise QEMUComponentError(f"输出父目录不可用: {supplied.parent}") from exc
    target = parent / supplied.name
    if target.is_symlink():
        raise QEMUComponentError(f"输出目录不能是符号链接: {target}")
    if target.exists() and not target.is_dir():
        raise QEMUComponentError(f"输出路径不是目录: {target}")
    return target


def _extract_verified(verified, output):
    target = _prepare_output_directory(output)
    staging = Path(tempfile.mkdtemp(
        prefix=f".{target.name}.stage-", dir=target.parent
    ))
    os.chmod(staging, 0o755)
    records = {record["path"]: record for record in verified.records}
    committed = False
    try:
        for path in [METADATA_MEMBER] + [record["path"] for record in verified.records]:
            info = verified.infos[path]
            relative_parts = path.split("/")
            destination = staging.joinpath(*relative_parts)
            destination.parent.mkdir(parents=True, exist_ok=True, mode=0o755)
            raw_mode = (info.external_attr >> 16) & 0xFFFF
            mode = stat.S_IMODE(raw_mode)
            flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
            if hasattr(os, "O_NOFOLLOW"):
                flags |= os.O_NOFOLLOW
            descriptor = os.open(destination, flags, 0o600)
            digest = hashlib.sha256()
            size = 0
            try:
                with verified.archive.open(info, "r") as source:
                    with os.fdopen(descriptor, "wb", closefd=True) as output_stream:
                        descriptor = -1
                        while True:
                            chunk = source.read(au.CHUNK_SIZE)
                            if not chunk:
                                break
                            output_stream.write(chunk)
                            digest.update(chunk)
                            size += len(chunk)
                        output_stream.flush()
                        os.fsync(output_stream.fileno())
                        os.fchmod(output_stream.fileno(), mode)
            finally:
                if descriptor >= 0:
                    os.close(descriptor)
            if path == METADATA_MEMBER:
                expected_size = verified.lock["metadata"]["size"]
                expected_digest = verified.lock["metadata"]["sha256"]
            else:
                expected_size = records[path]["size"]
                expected_digest = records[path]["sha256"]
            if size != expected_size or digest.hexdigest() != expected_digest:
                raise QEMUComponentError(f"解包成员在读取时变化: {path}")

        for directory in sorted(
                (path for path in staging.rglob("*") if path.is_dir()),
                key=lambda path: len(path.parts),
                reverse=True):
            os.chmod(directory, 0o755)
            _fsync_directory(directory)
        _fsync_directory(staging)

        backup = None
        if target.exists():
            backup = target.parent / (
                f".{target.name}.backup-{secrets.token_hex(8)}"
            )
            os.replace(target, backup)
        try:
            os.replace(staging, target)
            committed = True
            _fsync_directory(target.parent)
        except BaseException:
            if backup is not None and backup.exists() and not target.exists():
                os.replace(backup, target)
            raise
        if backup is not None:
            shutil.rmtree(backup)
        return target
    finally:
        if not committed and staging.exists():
            shutil.rmtree(staging)


def extract_archive(archive, lock_entry, output):
    lock = load_lock(lock_entry)
    with _verified_archive(archive, lock) as verified:
        return _extract_verified(verified, output)


def verify_fragment(lock_entry, metadata_path, fragment_path):
    lock = load_lock(lock_entry)
    metadata_bytes, metadata = _read_json(metadata_path, "QEMU metadata")
    if (len(metadata_bytes) != lock["metadata"]["size"] or
            hashlib.sha256(metadata_bytes).hexdigest() != lock["metadata"]["sha256"]):
        raise QEMUComponentError("外部 metadata size/SHA256 与 lock 不符")
    metadata_value = validate_metadata(metadata, lock["platform"])
    if (metadata_value["version"] != lock["qemuVersion"] or
            metadata_value["contentSha256"] != lock["contentSha256"]):
        raise QEMUComponentError("外部 metadata version/contentSha256 与 lock 不符")

    _fragment_bytes, fragment = _read_json(fragment_path, "components fragment")
    _require_exact_keys(fragment, FRAGMENT_KEYS, "components fragment")
    if (not isinstance(fragment.get("schema"), int) or
            isinstance(fragment.get("schema"), bool) or
            fragment.get("schema") != 1):
        raise QEMUComponentError("components fragment schema 必须为 1")
    if fragment.get("platform") != lock["platform"]:
        raise QEMUComponentError("components fragment platform 与 lock 不符")
    components = fragment.get("components")
    if not isinstance(components, list):
        raise QEMUComponentError("components fragment components 必须是数组")
    qemu_nodes = [
        component for component in components
        if isinstance(component, dict) and component.get("id") == "qemu"
    ]
    if len(qemu_nodes) != 1:
        raise QEMUComponentError("components fragment 必须恰含一个 qemu 节点")
    qemu = qemu_nodes[0]
    fragment_records = _validate_file_records(
        qemu.get("files"), "fragment qemu.files"
    )
    if fragment_records != metadata_value["records"]:
        raise QEMUComponentError("fragment qemu.files 与 metadata.files 不符")
    fragment_version = _validate_qemu_version(
        qemu.get("version"), "fragment qemu.version"
    )
    if fragment_version != metadata_value["version"]:
        raise QEMUComponentError("fragment qemu.version 与 metadata.version 不符")
    expected_size = sum(record["size"] for record in metadata_value["records"])
    if (_validate_size(qemu.get("size"), "fragment qemu.size", positive=False) !=
            expected_size):
        raise QEMUComponentError(
            f"fragment qemu.size 与 metadata files 总大小不符: "
            f"{qemu.get('size')!r} != {expected_size}"
        )
    if content_fingerprint(fragment_records) != lock["contentSha256"]:
        raise QEMUComponentError("fragment qemu contentSha256 与 lock 不符")
    return qemu


def _add_lock_argument(parser):
    parser.add_argument("--lock-entry", required=True, help="QEMU component lock JSON")


def parse_arguments(argv=None):
    parser = argparse.ArgumentParser(
        description="打包、验证并管理原生 QEMU component lock"
    )
    commands = parser.add_subparsers(dest="action", required=True)

    pack = commands.add_parser("pack", help="打包 stage-qemu 输出")
    pack.add_argument("--platform", required=True, choices=SUPPORTED_PLATFORMS)
    pack.add_argument("--payload", required=True, help="直接含 bin/lib/share 的目录")
    pack.add_argument("--metadata", required=True, help="stage-qemu schema 1 JSON")
    pack.add_argument("--component-version", required=True)
    pack.add_argument("--release-tag", required=True)
    pack.add_argument("--source-commit", required=True)
    pack.add_argument("--runner", required=True)
    pack.add_argument("--output", required=True, help="component ZIP")
    _add_lock_argument(pack)

    verify = commands.add_parser("verify-archive", help="验证 component ZIP")
    verify.add_argument("--archive", required=True)
    _add_lock_argument(verify)

    extract = commands.add_parser("extract", help="验证后原子解包 component ZIP")
    extract.add_argument("--archive", required=True)
    _add_lock_argument(extract)
    extract.add_argument("--output", required=True)

    fragment = commands.add_parser(
        "verify-fragment", help="核对 metadata、lock 与 components fragment"
    )
    _add_lock_argument(fragment)
    fragment.add_argument("--metadata", required=True)
    fragment.add_argument("--fragment", required=True)

    assemble = commands.add_parser("assemble-lock", help="组装三平台 QEMU 总锁")
    assemble.add_argument(
        "--entry", action="append", required=True, dest="entries",
        help="单平台 lock entry；必须恰提供三次",
    )
    assemble.add_argument("--output", required=True, help="QEMU 总锁 JSON")

    select = commands.add_parser("select-lock", help="从 QEMU 总锁选择平台 entry")
    select.add_argument("--lock", required=True, help="QEMU 总锁 JSON")
    select.add_argument(
        "--platform", required=True, choices=SUPPORTED_PLATFORMS
    )
    select.add_argument("--output", required=True, help="单平台 lock entry JSON")
    return parser, parser.parse_args(argv)


def main(argv=None):
    parser, args = parse_arguments(argv)
    try:
        if args.action == "pack":
            lock = pack_component(
                args.platform,
                args.payload,
                args.metadata,
                args.component_version,
                args.release_tag,
                args.source_commit,
                args.runner,
                args.output,
                args.lock_entry,
            )
            print(
                f"{args.output}: asset={lock['archive']['asset']}, "
                f"version={lock['componentVersion']}, "
                f"contentSha256={lock['contentSha256']}"
            )
        elif args.action == "verify-archive":
            lock = verify_archive(args.archive, args.lock_entry)
            print(
                f"verified {args.archive}: platform={lock['platform']}, "
                f"version={lock['componentVersion']}"
            )
        elif args.action == "extract":
            output = extract_archive(args.archive, args.lock_entry, args.output)
            print(f"extracted {args.archive}: output={output}")
        elif args.action == "verify-fragment":
            qemu = verify_fragment(
                args.lock_entry, args.metadata, args.fragment
            )
            print(f"verified fragment: qemu_files={len(qemu['files'])}")
        elif args.action == "assemble-lock":
            total = assemble_lock(args.entries, args.output)
            print(
                f"{args.output}: component={total['component']}, "
                f"platforms={','.join(total['platforms'])}"
            )
        else:
            entry = select_lock(args.lock, args.platform, args.output)
            print(
                f"{args.output}: platform={entry['platform']}, "
                f"version={entry['componentVersion']}"
            )
    except (QEMUComponentError, OSError, ValueError, TypeError,
            zipfile.BadZipFile, zipfile.LargeZipFile) as exc:
        parser.exit(1, f"qemu-component: {exc}\n")


if __name__ == "__main__":
    main()

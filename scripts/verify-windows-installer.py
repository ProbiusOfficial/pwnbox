#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""验证 Windows appended SFX 安装器。

安装器格式由 ``make-installer.py`` 产生：

    <slim pwnbox.exe><payload.zip>\nPWNBOX-PAYLOAD-V1:<payload offset>\n

验证器只读取 ZIP，不把成员解压到文件系统。manifest 可以是本地路径或
HTTP(S) URL；安装器也可以是本地路径或 URL。若使用 URL，文件会先以有界
块流式下载到临时目录。LICENSE/NOTICE 是生成器固定加入、但当前 schema 4
manifest 没有逐文件节点的仓库文件，因此默认从本脚本所在的仓库根目录读取；
可用 ``--license-dir`` 指定与待验证版本匹配的 checkout。

示例：

    python scripts/verify-windows-installer.py \
        --installer out/release/pwnbox-full-setup-0.1.6-win64.exe \
        --manifest out/components/manifest.json

    python scripts/verify-windows-installer.py \
        --installer https://github.com/ProbiusOfficial/pwnbox/releases/download/v0.1.6/pwnbox-full-setup-0.1.6-win64.exe \
        --manifest https://github.com/ProbiusOfficial/pwnbox/releases/download/v0.1.6/manifest.json \
        --json
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import struct
import sys
import tempfile
import unicodedata
import urllib.parse
import urllib.request
import zipfile
import zlib
from collections import OrderedDict

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import artifact_utils as au  # noqa: E402


CHANNEL = "windows-amd64"
PLATFORM = "windows"
ARCH = "amd64"
MARKER = b"\nPWNBOX-PAYLOAD-V1:"
EOCD = struct.Struct("<4s4H2LH")
CHUNK_SIZE = getattr(au, "CHUNK_SIZE", 8 << 20)
CATEGORIES = ("app", "runtime", "qemu", "kernel", "image", "license")
SHA256_RE = re.compile(r"[0-9a-f]{64}\Z")
DRIVE_RE = re.compile(r"^[A-Za-z]:")


class VerificationError(Exception):
    """安装器或 manifest 不满足发布契约。"""


class ExpectedMember:
    __slots__ = ("path", "category", "size", "sha256", "source")

    def __init__(self, path, category, size, sha256, source):
        self.path = path
        self.category = category
        self.size = size
        self.sha256 = sha256
        self.source = source


def _error(message):
    raise VerificationError(message)


def _is_url(value):
    try:
        parsed = urllib.parse.urlparse(os.fspath(value))
    except (TypeError, ValueError):
        return False
    return parsed.scheme.lower() in ("http", "https") and bool(parsed.netloc)


def _materialize(source, directory, label, timeout):
    """Return a local path for a local regular file or an HTTP(S) URL."""
    source = os.fspath(source)
    if not _is_url(source):
        path = os.path.abspath(source)
        try:
            info = os.lstat(path)
        except OSError as exc:
            _error("{} 不存在: {} ({})".format(label, source, exc))
        if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
            _error("{} 必须是 regular file: {}".format(label, source))
        return path

    target = os.path.join(directory, label + ".download")
    request = urllib.request.Request(
        source,
        headers={"User-Agent": "pwnbox-installer-verifier/1"},
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response, \
                open(target, "wb") as output:
            shutil.copyfileobj(response, output, CHUNK_SIZE)
    except Exception as exc:
        _error("{} 下载失败: {} ({})".format(label, source, exc))
    return target


def _regular_file(path, label):
    try:
        info = os.lstat(path)
    except OSError as exc:
        _error("{} 不存在: {} ({})".format(label, path, exc))
    if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
        _error("{} 必须是 regular file: {}".format(label, path))
    return info


def _sha256_and_size(path, label):
    _regular_file(path, label)
    try:
        size = os.path.getsize(path)
        digest = au.sha256_file(path)
    except (OSError, ValueError) as exc:
        _error("{} 读取失败: {} ({})".format(label, path, exc))
    return size, digest


def _required_metadata(record, label):
    if not isinstance(record, dict):
        _error(label + " 不是对象")
    size = record.get("size")
    digest = record.get("sha256")
    if isinstance(size, bool) or not isinstance(size, int) or size < 0:
        _error(label + " size 必须是非负整数")
    if not isinstance(digest, str) or SHA256_RE.fullmatch(digest) is None:
        _error(label + " sha256 必须是小写 SHA256")
    return size, digest


def _safe_archive_path(value, label):
    """Validate the exact POSIX spelling used in the final payload ZIP."""
    if not isinstance(value, str):
        _error(label + " 路径必须是字符串")
    if not value or "\x00" in value:
        _error(label + " 路径为空或含有 NUL")
    if value != unicodedata.normalize("NFC", value):
        _error(label + " 路径不是 NFC: {!r}".format(value))
    if "\\" in value:
        _error(label + " 路径含反斜杠别名: {!r}".format(value))
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        _error(label + " 路径含控制字符")
    if value.startswith("/") or DRIVE_RE.match(value) or ":" in value:
        _error(label + " 不允许绝对路径/盘符: {!r}".format(value))
    parts = value.split("/")
    if any(part in ("", ".", "..") for part in parts):
        _error(label + " 不是规范相对路径: {!r}".format(value))
    if any(part.endswith((" ", ".")) for part in parts):
        _error(label + " 路径组件以空格或句点结尾: {!r}".format(value))
    return value


def _collision_key(path):
    return unicodedata.normalize("NFC", path).casefold()


def _add_expected(expected, collision_owner, path, category, size, digest, source):
    path = _safe_archive_path(path, "manifest " + category)
    key = _collision_key(path)
    previous = collision_owner.get(key)
    if previous is not None:
        if previous == path:
            _error("manifest 成员重复: {}".format(path))
        _error("manifest 成员大小写/NFC 冲突: {!r} vs {!r}".format(previous, path))
    collision_owner[key] = path
    expected[path] = ExpectedMember(path, category, size, digest, source)


def _component_records(component, component_id):
    records = component.get("files")
    if not isinstance(records, list) or not records:
        _error("manifest 组件 {} 缺少 files 清单".format(component_id))
    result = []
    seen = {}
    for index, record in enumerate(records):
        if not isinstance(record, dict):
            _error("manifest 组件 {} files[{}] 不是对象".format(component_id, index))
        path = _safe_archive_path(
            record.get("path"), "manifest 组件 {} files[{}]".format(component_id, index)
        )
        key = _collision_key(path)
        old = seen.get(key)
        if old is not None:
            if old == path:
                _error("manifest 组件 {} 成员重复: {}".format(component_id, path))
            _error("manifest 组件 {} 成员大小写/NFC 冲突: {!r} vs {!r}".format(
                component_id, old, path
            ))
        seen[key] = path
        size, digest = _required_metadata(
            record, "manifest 组件 {} 成员 {}".format(component_id, path)
        )
        result.append((path, size, digest))
    return result


def _select_component(components, component_id, implicit=True):
    candidates = []
    for component in components:
        if not isinstance(component, dict) or component.get("id") != component_id:
            continue
        score = au.component_platform_score(
            component, PLATFORM, ARCH, implicit=implicit
        )
        if score >= 0:
            candidates.append((score, component))
    if not candidates:
        _error("manifest 缺少适用于 Windows amd64 的组件: " + component_id)
    best_score = max(score for score, _component in candidates)
    best = [component for score, component in candidates if score == best_score]
    if len(best) != 1:
        _error("manifest 组件 {} 在 Windows amd64 上有多个同优先级定义".format(component_id))
    return best[0]


def _license_records(expected, collision_owner, license_dir):
    license_dir = os.path.abspath(os.fspath(license_dir))
    for name in ("LICENSE", "NOTICE"):
        path = os.path.join(license_dir, name)
        size, digest = _sha256_and_size(path, "许可文件 " + name)
        _add_expected(
            expected, collision_owner, name, "license", size, digest,
            "repository:" + name,
        )


def derive_expected_members(manifest, license_dir):
    """Derive the exact payload member set written by make-installer.py."""
    try:
        schema = int(manifest.get("schema", 0)) if isinstance(manifest, dict) else 0
    except (TypeError, ValueError):
        schema = 0
    if schema < 3:
        _error("验证 Windows full 需要 schema 3 或 4 manifest")
    try:
        app, components, available = au.manifest_target(manifest, PLATFORM, ARCH)
    except (TypeError, ValueError) as exc:
        _error("manifest Windows channel 无效: {}".format(exc))
    if not available or not isinstance(app, dict):
        _error("manifest 缺少 windows-amd64 channel")
    if app.get("asset") != "pwnbox.exe":
        _error("Windows manifest app.asset 必须是 pwnbox.exe")
    _required_metadata(app, "manifest Windows app")
    if not isinstance(components, list):
        _error("manifest Windows components 不是数组")

    expected = {}
    collision_owner = {}
    app_size, app_digest = _required_metadata(app, "manifest Windows app")
    _add_expected(
        expected, collision_owner, "pwnbox.exe", "app", app_size, app_digest,
        "manifest:windows-amd64.app",
    )

    implicit = schema >= 4
    runtime = _select_component(components, "runtime", implicit=implicit)
    qemu = _select_component(components, "qemu", implicit=implicit)
    kernel = _select_component(components, "kernel", implicit=implicit)
    image = _select_component(components, "image", implicit=implicit)

    for component, component_id in ((runtime, "runtime"), (qemu, "qemu"), (kernel, "kernel")):
        if component.get("kind") != "zip":
            _error("manifest 组件 {} kind 必须是 zip".format(component_id))
        _required_metadata(component, "manifest 组件 " + component_id)

    for path, size, digest in _component_records(runtime, "runtime"):
        _add_expected(
            expected, collision_owner, path, "runtime", size, digest,
            "manifest:runtime.files",
        )

    for path, size, digest in _component_records(qemu, "qemu"):
        if not path.startswith("qemu/"):
            _error("manifest qemu 成员必须位于 qemu/: " + path)
        _add_expected(
            expected, collision_owner, path, "qemu", size, digest,
            "manifest:qemu.files",
        )

    for path, size, digest in _component_records(kernel, "kernel"):
        if path == "kernels/current":
            continue
        if not (path.startswith("initramfs/") or path.startswith("kernels/")):
            _error("manifest kernel 成员路径异常: " + path)
        mapped = "assets/" + path.rsplit("/", 1)[-1]
        _add_expected(
            expected, collision_owner, mapped, "kernel", size, digest,
            "manifest:kernel.files:" + path,
        )

    if image.get("kind") != "file":
        _error("manifest image 组件 kind 必须是 file")
    component_size, component_digest = _required_metadata(image, "manifest 组件 image")
    records = image.get("files")
    if not isinstance(records, list) or len(records) != 1 or not isinstance(records[0], dict):
        _error("manifest image 组件 files 必须恰有一项")
    image_path = _safe_archive_path(records[0].get("path"), "manifest image 成员")
    record_size, record_digest = _required_metadata(records[0], "manifest image 成员")
    if (record_size, record_digest) != (component_size, component_digest):
        _error("manifest image 组件与成员 size/SHA256 不一致")
    mapped_image = "assets/" + image_path.rsplit("/", 1)[-1]
    _add_expected(
        expected, collision_owner, mapped_image, "image", record_size, record_digest,
        "manifest:image.files:" + image_path,
    )

    _license_records(expected, collision_owner, license_dir)
    return app, expected


def _read_tail(path, length):
    size = os.path.getsize(path)
    with open(path, "rb") as stream:
        stream.seek(max(0, size - length))
        return stream.read(), size - min(size, length)


def _parse_terminal_marker(path):
    size = os.path.getsize(path)
    if size < len(MARKER) + 2:
        _error("安装器没有完整 terminal marker")
    tail_length = min(size, 4096)
    tail, tail_start = _read_tail(path, tail_length)
    pattern = re.compile(re.escape(MARKER) + rb"([1-9][0-9]*)\n\Z")
    matches = list(pattern.finditer(tail))
    literal_starts = []
    search_from = 0
    while True:
        found = tail.find(MARKER, search_from)
        if found < 0:
            break
        literal_starts.append(found)
        search_from = found + 1
    if len(matches) != 1 or len(literal_starts) != 1 or literal_starts[0] != matches[0].start():
        _error("terminal marker 格式错误或尾部不唯一")
    match = matches[0]
    marker_start = tail_start + match.start()
    marker_end = tail_start + match.end()
    if marker_end != size:
        _error("terminal marker 不在文件末尾")
    raw_offset = match.group(1)
    try:
        offset = int(raw_offset.decode("ascii"))
    except (UnicodeDecodeError, ValueError):
        _error("terminal marker offset 不是十进制整数")
    if offset <= 0 or offset >= size:
        _error("terminal marker offset 越界: {}".format(offset))
    marker = tail[match.start():match.end()]
    return offset, marker_start, marker


def _validate_eocd(path, offset, marker_start):
    eocd_start = marker_start - EOCD.size
    if eocd_start < offset:
        _error("terminal marker 前没有完整 ZIP EOCD")
    with open(path, "rb") as stream:
        stream.seek(eocd_start)
        record = stream.read(EOCD.size)
        if len(record) != EOCD.size:
            _error("ZIP EOCD 截断")
        try:
            (signature, disk, cd_disk, disk_entries, total_entries,
             cd_size, cd_offset, comment_size) = EOCD.unpack(record)
        except struct.error as exc:
            _error("ZIP EOCD 无法解析: {}".format(exc))
        if signature != b"PK\x05\x06":
            _error("terminal marker 未紧邻 ZIP EOCD")
        if comment_size != 0:
            _error("ZIP EOCD comment 必须为空")
        if disk != 0 or cd_disk != 0 or disk_entries != total_entries:
            _error("ZIP 不允许多卷 central directory")
        if total_entries in (0xFFFF,) or cd_size in (0xFFFFFFFF,) or cd_offset in (0xFFFFFFFF,):
            _error("ZIP64 EOCD 需要由生成器明确支持")
        expected_end = offset + cd_offset + cd_size
        if expected_end != eocd_start:
            _error(
                "ZIP central directory 边界不符: offset {} + cd {} + {} != EOCD {}".format(
                    offset, cd_offset, cd_size, eocd_start
                )
            )
        stream.seek(offset)
        if stream.read(4) != b"PK\x03\x04":
            _error("marker offset 没有指向 ZIP local header")
    return {
        "eocd_start": eocd_start,
        "central_directory_offset": offset + cd_offset,
        "central_directory_size": cd_size,
        "entry_count": total_entries,
    }


def _scan_hashes_and_marker(path, offset, marker_start):
    size = os.path.getsize(path)
    max_digits = max(1, len(str(size)))
    pattern = re.compile(
        re.escape(MARKER)
        + rb"([1-9][0-9]{0," + str(max_digits - 1).encode("ascii") + rb"})\n"
    )
    full_digest = hashlib.sha256()
    prefix_digest = hashlib.sha256()
    payload_digest = hashlib.sha256()
    marker_starts = set()
    carry = b""
    position = 0
    overlap = len(MARKER) + max_digits + 2
    try:
        with open(path, "rb") as stream:
            while True:
                data = stream.read(CHUNK_SIZE)
                if not data:
                    break
                end = position + len(data)
                full_digest.update(data)
                if position < offset:
                    prefix_digest.update(data[:max(0, min(len(data), offset - position))])
                payload_start = max(position, offset)
                payload_end = min(end, marker_start)
                if payload_end > payload_start:
                    payload_digest.update(
                        data[payload_start - position:payload_end - position]
                    )

                window = carry + data
                window_start = position - len(carry)
                for match in pattern.finditer(window):
                    marker_starts.add(window_start + match.start())
                carry = window[-overlap:]
                position = end
    except OSError as exc:
        _error("读取安装器失败: {}".format(exc))
    if position != size:
        _error("安装器在验证期间大小发生变化")
    # A valid record can end at EOF; the streaming pattern intentionally has
    # no end anchor, so the terminal record is included in marker_starts.
    return {
        "size": size,
        "prefix_sha256": prefix_digest.hexdigest(),
        "payload_sha256": payload_digest.hexdigest(),
        "installer_sha256": full_digest.hexdigest(),
        "marker_starts": marker_starts,
    }


def _validate_zip_member_info(info):
    raw_name = getattr(info, "orig_filename", info.filename)
    if raw_name != info.filename or "\x00" in raw_name:
        _error("ZIP 成员含 NUL 或文件名被截断: {!r}".format(raw_name))
    name = _safe_archive_path(info.filename, "ZIP 成员")
    if info.is_dir() or name.endswith("/"):
        _error("ZIP 不允许目录成员: " + name)
    if info.flag_bits & 0x1:
        _error("ZIP 成员不能加密: " + name)

    raw_mode = (int(info.external_attr) >> 16) & 0xFFFF
    file_type = stat.S_IFMT(raw_mode)
    if file_type not in (0, stat.S_IFREG):
        _error("ZIP 成员不是 regular file（symlink/special）: " + name)
    if info.create_system == 0 and (int(info.external_attr) & 0x10):
        _error("ZIP DOS 目录成员: " + name)
    return name


def _read_member_digest(archive, info, expected):
    digest = hashlib.sha256()
    actual_size = 0
    try:
        with archive.open(info, "r") as stream:
            while True:
                data = stream.read(CHUNK_SIZE)
                if not data:
                    break
                actual_size += len(data)
                digest.update(data)
    except (OSError, RuntimeError, ValueError, EOFError, zipfile.BadZipFile, zlib.error) as exc:
        _error("ZIP 成员读取/CRC 失败 {}: {}".format(expected.path, exc))
    actual_digest = digest.hexdigest()
    if actual_size != expected.size:
        _error(
            "ZIP 成员大小不符 {}: {} != manifest {}".format(
                expected.path, actual_size, expected.size
            )
        )
    if actual_digest != expected.sha256:
        _error(
            "ZIP 成员 SHA256 不符 {}: {} != manifest {}".format(
                expected.path, actual_digest, expected.sha256
            )
        )
    return actual_size, actual_digest


def _verify_zip(path, offset, marker_start, expected):
    try:
        archive = zipfile.ZipFile(path, "r", allowZip64=True)
    except (OSError, zipfile.BadZipFile, ValueError, NotImplementedError) as exc:
        _error("appended ZIP 无法打开: {}".format(exc))

    try:
        eocd = _validate_eocd(path, offset, marker_start)
        if archive.start_dir != eocd["central_directory_offset"]:
            _error("ZIP central directory offset 与 marker offset 不一致")
        infos = archive.infolist()
        if len(infos) != eocd["entry_count"]:
            _error("ZIP EOCD 成员数与 central directory 不一致")

        actual = {}
        collision_owner = {}
        for info in infos:
            name = _validate_zip_member_info(info)
            key = _collision_key(name)
            previous = collision_owner.get(key)
            if previous is not None:
                if previous == name:
                    _error("ZIP 成员重复: " + name)
                _error("ZIP 成员大小写/NFC 冲突: {!r} vs {!r}".format(previous, name))
            collision_owner[key] = name
            if info.header_offset < offset or info.header_offset >= eocd["central_directory_offset"]:
                _error("ZIP 成员 local header 越界: " + name)
            if name not in expected:
                # Keep the name in the map so the final error can report the
                # complete extra set; unsafe names have already been rejected.
                actual[name] = info
            else:
                actual[name] = info

        expected_names = set(expected)
        actual_names = set(actual)
        missing = sorted(expected_names - actual_names)
        extra = sorted(actual_names - expected_names)
        if missing or extra:
            parts = []
            if missing:
                parts.append("缺少: " + ", ".join(missing))
            if extra:
                parts.append("清单外: " + ", ".join(extra))
            _error("ZIP 成员集合不符（{}）".format("；".join(parts)))

        try:
            bad_member = archive.testzip()
        except Exception as exc:
            _error("ZIP testzip/CRC 失败: {}".format(exc))
        if bad_member is not None:
            _error("ZIP testzip/CRC 失败成员: " + str(bad_member))

        actual_records = []
        for name in sorted(expected):
            size, digest = _read_member_digest(archive, actual[name], expected[name])
            actual_records.append({
                "path": name,
                "category": expected[name].category,
                "size": size,
                "sha256": digest,
            })
        return eocd, actual_records
    finally:
        archive.close()


def _category_counts(records):
    counts = OrderedDict((category, 0) for category in CATEGORIES)
    for record in records:
        counts[record["category"]] += 1
    return counts


def _member_evidence_digest(records):
    digest = hashlib.sha256()
    for record in sorted(records, key=lambda item: item["path"]):
        digest.update(au.canonical_json({
            "category": record["category"],
            "path": record["path"],
            "sha256": record["sha256"],
            "size": record["size"],
        }).encode("utf-8"))
        digest.update(b"\n")
    return digest.hexdigest()


def _validate_bundle_if_present(manifest, installer_size, installer_digest, version):
    channels = manifest.get("channels")
    channel = channels.get(CHANNEL) if isinstance(channels, dict) else None
    bundles = channel.get("bundles") if isinstance(channel, dict) else None
    bundle = bundles.get("full") if isinstance(bundles, dict) else None
    if bundle is None:
        return False
    if not isinstance(bundle, dict):
        _error("manifest windows-amd64 bundles.full 不是对象")
    if bundle.get("version") != version:
        _error("manifest full bundle version 与 app 不一致")
    if bundle.get("size") != installer_size:
        _error("manifest full bundle size 与安装器不一致")
    if str(bundle.get("sha256") or "") != installer_digest:
        _error("manifest full bundle SHA256 与安装器不一致")
    return True


def verify_installer(installer, manifest, license_dir=None, slim=None, timeout=60):
    """Verify an installer and return a JSON-serializable evidence report."""
    if timeout <= 0:
        _error("timeout 必须为正数")
    license_dir = license_dir or os.path.dirname(SCRIPT_DIR)
    with tempfile.TemporaryDirectory(prefix="pwnbox-installer-verify-") as temporary:
        installer_path = _materialize(installer, temporary, "installer", timeout)
        manifest_path = _materialize(manifest, temporary, "manifest", timeout)
        slim_path = (
            _materialize(slim, temporary, "slim", timeout)
            if slim is not None else None
        )

        manifest_size, manifest_digest = _sha256_and_size(manifest_path, "manifest")
        try:
            loaded_manifest = au.load_manifest(manifest_path, minimum_schema=3)
        except (OSError, ValueError, TypeError, json.JSONDecodeError) as exc:
            _error("manifest 无法解析: {}".format(exc))

        app, expected = derive_expected_members(loaded_manifest, license_dir)
        app_size, app_digest = _required_metadata(app, "manifest Windows app")
        offset, marker_start, marker = _parse_terminal_marker(installer_path)
        if offset != app_size:
            _error(
                "terminal marker offset 不等于 slim pwnbox.exe 前缀大小: {} != {}".format(
                    offset, app_size
                )
            )
        _validate_eocd(installer_path, offset, marker_start)

        if slim_path is not None:
            slim_size, slim_digest = _sha256_and_size(slim_path, "slim pwnbox.exe")
            if slim_size != offset:
                _error("slim pwnbox.exe 大小与 marker offset 不一致")
            if slim_digest != app_digest:
                _error("slim pwnbox.exe SHA256 与 manifest app 不一致")
            # A same-size prefix is compared byte-for-byte when the caller
            # supplies the slim artifact; the manifest SHA remains the trust
            # anchor when it is omitted.
            _compare_installer_prefix(slim_path, installer_path, offset)

        hashes = _scan_hashes_and_marker(installer_path, offset, marker_start)
        if hashes["size"] <= marker_start:
            _error("安装器大小在 marker 前后不一致")
        if hashes["prefix_sha256"] != app_digest:
            _error("安装器前缀 SHA256 与 manifest Windows app 不一致")
        if len(hashes["marker_starts"]) != 1 or next(iter(hashes["marker_starts"])) != marker_start:
            _error("合法 terminal marker 记录不唯一")

        eocd, records = _verify_zip(installer_path, offset, marker_start, expected)
        counts = _category_counts(records)
        installer_size = hashes["size"]
        installer_digest = hashes["installer_sha256"]
        version = app.get("version")
        bundle_validated = _validate_bundle_if_present(
            loaded_manifest, installer_size, installer_digest, version
        )

        report = OrderedDict([
            ("status", "ok"),
            ("channel", CHANNEL),
            ("version", version),
            ("installer", os.fspath(installer)),
            ("manifest", os.fspath(manifest)),
            ("installer_size", installer_size),
            ("installer_sha256", installer_digest),
            ("manifest_size", manifest_size),
            ("manifest_sha256", manifest_digest),
            ("payload_offset", offset),
            ("payload_size", marker_start - offset),
            ("marker_start", marker_start),
            ("marker_sha256", hashlib.sha256(marker).hexdigest()),
            ("prefix_size", offset),
            ("prefix_sha256", hashes["prefix_sha256"]),
            ("prefix_manifest_sha256", app_digest),
            ("payload_zip_sha256", hashes["payload_sha256"]),
            ("zip_entry_count", len(records)),
            ("zip_central_directory_entries", eocd["entry_count"]),
            ("category_counts", counts),
            ("member_evidence_sha256", _member_evidence_digest(records)),
            ("crc", "ok"),
            ("bundle_manifest_match", bundle_validated),
            ("members", records),
        ])
        if slim_path is not None:
            report["slim_sha256"] = slim_digest
            report["prefix_comparison"] = "byte-for-byte+sha256"
        else:
            report["prefix_comparison"] = "manifest-sha256"
        return report


def _compare_installer_prefix(slim_path, installer_path, offset):
    slim_info = _regular_file(slim_path, "slim pwnbox.exe")
    if slim_info.st_size != offset:
        _error("slim pwnbox.exe 大小与 marker offset 不一致")
    try:
        with open(slim_path, "rb") as slim_stream, open(installer_path, "rb") as installer_stream:
            remaining = offset
            while remaining:
                left = slim_stream.read(min(CHUNK_SIZE, remaining))
                right = installer_stream.read(min(CHUNK_SIZE, remaining))
                if left != right:
                    _error("安装器前缀与 slim pwnbox.exe 逐字节不一致")
                if not left:
                    _error("安装器前缀在比较期间截断")
                remaining -= len(left)
    except OSError as exc:
        _error("安装器前缀比较失败: {}".format(exc))


def _print_human(report, stream=sys.stdout):
    print("Windows installer verification: PASS", file=stream)
    print("channel={} version={}".format(report["channel"], report["version"]), file=stream)
    print(
        "offset={} prefix_size={} payload_size={} marker_start={}".format(
            report["payload_offset"], report["prefix_size"],
            report["payload_size"], report["marker_start"],
        ), file=stream
    )
    print(
        "members={} categories={}".format(
            report["zip_entry_count"],
            " ".join(
                "{}={}".format(category, report["category_counts"][category])
                for category in CATEGORIES
            ),
        ), file=stream
    )
    print("crc={}".format(report["crc"]), file=stream)
    print("installer_sha256={}".format(report["installer_sha256"]), file=stream)
    print("manifest_sha256={}".format(report["manifest_sha256"]), file=stream)
    print("prefix_sha256={}".format(report["prefix_sha256"]), file=stream)
    print("payload_zip_sha256={}".format(report["payload_zip_sha256"]), file=stream)
    print("member_evidence_sha256={}".format(report["member_evidence_sha256"]), file=stream)


def _build_parser():
    parser = argparse.ArgumentParser(
        description="验证 Windows appended SFX 的 marker、manifest 前缀和精确 payload"
    )
    parser.add_argument(
        "--installer", "--installer-path", dest="installer", required=True,
        help="安装器本地路径或 HTTP(S) URL",
    )
    parser.add_argument(
        "--manifest", "--manifest-path", dest="manifest", required=True,
        help="schema 3/4 manifest 本地路径或 HTTP(S) URL",
    )
    parser.add_argument(
        "--slim", "--slim-exe", dest="slim",
        help="可选 slim pwnbox.exe 本地路径或 URL；提供后逐字节比较前缀",
    )
    parser.add_argument(
        "--license-dir",
        default=os.path.dirname(SCRIPT_DIR),
        help="提供 LICENSE/NOTICE 的匹配版本仓库根目录（默认脚本所在仓库）",
    )
    parser.add_argument("--timeout", type=float, default=60, help="URL 下载超时秒数（默认 60）")
    parser.add_argument("--json", action="store_true", help="输出完整 JSON evidence report")
    return parser


def main(argv=None):
    args = _build_parser().parse_args(argv)
    try:
        report = verify_installer(
            args.installer,
            args.manifest,
            license_dir=args.license_dir,
            slim=args.slim,
            timeout=args.timeout,
        )
    except VerificationError as exc:
        print("Windows installer verification: FAIL: {}".format(exc), file=sys.stderr)
        return 1
    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=False))
    else:
        _print_human(report)
    return 0


if __name__ == "__main__":
    sys.exit(main())

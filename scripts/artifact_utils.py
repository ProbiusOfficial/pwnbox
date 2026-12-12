#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Shared filesystem, cache, ZIP, and manifest helpers for release scripts."""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import posixpath
import re
import shutil
import stat
import tempfile
import zipfile

CHUNK_SIZE = 8 << 20
FIXED_ZIP_TIME = (1980, 1, 1, 0, 0, 0)
HASH_CACHE_SCHEMA = 3
ARTIFACT_CACHE_SCHEMA = 2


# ---------- values and paths ----------


def canonical_json(value):
    return json.dumps(
        value,
        ensure_ascii=False,
        sort_keys=True,
        separators=(",", ":"),
        allow_nan=False,
    )


def _digest_text(value):
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def validate_version(value):
    if not isinstance(value, str) or not re.fullmatch(
            r"[A-Za-z0-9][A-Za-z0-9._+-]*", value):
        raise ValueError("版本号含有非法路径字符: {!r}".format(value))
    return value


def normalize_rel(value):
    """Return a safe POSIX archive/manifest path."""
    if not isinstance(value, str):
        raise ValueError("路径必须是字符串")
    value = value.replace("\\", "/")
    if not value or "\x00" in value:
        raise ValueError("路径为空或含有 NUL")
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        raise ValueError("路径含有控制字符")
    if ":" in value:
        raise ValueError("路径含有非法冒号")
    if value.startswith("/") or re.match(r"^[A-Za-z]:($|/)", value):
        raise ValueError("不允许绝对路径: " + value)
    parts = [part for part in value.split("/") if part not in ("", ".")]
    if not parts or any(part == ".." for part in parts):
        raise ValueError("路径越界: " + value)
    normalized = posixpath.join(*parts)
    if normalized in ("", ".", "..") or normalized.startswith("../"):
        raise ValueError("路径越界: " + value)
    return normalized


def safe_join(root, relative):
    """Join below root and reject lexical or existing-symlink escapes."""
    rel = normalize_rel(relative)
    root_abs = os.path.abspath(os.fspath(root))
    candidate = os.path.abspath(os.path.join(root_abs, *rel.split("/")))
    try:
        if os.path.commonpath((root_abs, candidate)) != root_abs:
            raise ValueError("路径越界: " + relative)
        real_root = os.path.realpath(root_abs)
        real_candidate = os.path.realpath(candidate)
        if os.path.commonpath((real_root, real_candidate)) != real_root:
            raise ValueError("路径经符号链接越界: " + relative)
    except ValueError as exc:
        if str(exc).startswith("路径"):
            raise
        raise ValueError("路径越界: " + relative)
    return candidate


def path_key(path, root=None):
    """Return a stable path identity without storing external absolute paths."""
    full = os.path.abspath(os.fspath(path))
    base = os.path.abspath(os.fspath(root or os.getcwd()))
    try:
        if os.path.commonpath((base, full)) == base:
            return "repo/" + os.path.relpath(full, base).replace(os.sep, "/")
    except ValueError:
        pass
    external = os.path.normcase(full).replace("\\", "/")
    return "external/" + _digest_text(external)


def resolve_manifest_source(source, fallback_root):
    if source:
        raw = os.fspath(source)
        value = raw.replace("/", os.sep).replace("\\", os.sep)
        if os.path.isabs(value) or re.match(r"^[A-Za-z]:[\\/]", raw):
            return os.path.normpath(value)
        return safe_join(fallback_root, value)
    return os.path.normpath(os.fspath(fallback_root))


# ---------- hashing and caches ----------


def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def sha256_file(path):
    """Hash a file in bounded chunks and reject a file changing mid-read."""
    full = os.fspath(path)
    before = os.stat(full)
    digest = hashlib.sha256()
    with open(full, "rb") as stream:
        while True:
            chunk = stream.read(CHUNK_SIZE)
            if not chunk:
                break
            digest.update(chunk)
    after = os.stat(full)
    identity_before = (
        before.st_size,
        getattr(before, "st_mtime_ns", int(before.st_mtime * 1e9)),
        getattr(before, "st_ctime_ns", int(before.st_ctime * 1e9)),
    )
    identity_after = (
        after.st_size,
        getattr(after, "st_mtime_ns", int(after.st_mtime * 1e9)),
        getattr(after, "st_ctime_ns", int(after.st_ctime * 1e9)),
    )
    if identity_before != identity_after:
        raise OSError("文件在计算 SHA256 时发生变化: " + full)
    return digest.hexdigest()


def _stat_identity(path):
    stat = os.stat(path)
    return {
        "size": int(stat.st_size),
        "mtime_ns": int(getattr(stat, "st_mtime_ns", int(stat.st_mtime * 1e9))),
        "ctime_ns": int(getattr(stat, "st_ctime_ns", int(stat.st_ctime * 1e9))),
    }


def _context_token(value, label):
    value = str(value or "").strip().lower()
    if not value:
        raise ValueError("缓存必须显式提供 {}".format(label))
    return value


class HashCache:
    """Persistent stat-to-SHA cache partitioned by explicit target context."""

    def __init__(self, data=None, root=None, platform="", arch=""):
        self.root = os.path.abspath(os.fspath(root or os.getcwd()))
        self.platform = _context_token(platform, "platform")
        self.arch = _context_token(arch, "arch")
        if (not isinstance(data, dict) or
                data.get("schema") != HASH_CACHE_SCHEMA or
                not isinstance(data.get("entries"), dict)):
            data = {"schema": HASH_CACHE_SCHEMA, "entries": {}}
        self.data = data

    def _key(self, path):
        descriptor = {
            "platform": self.platform,
            "arch": self.arch,
            "path": path_key(path, self.root),
        }
        return "v3:" + _digest_text(canonical_json(descriptor))

    def digest(self, path):
        identity = _stat_identity(path)
        key = self._key(path)
        entry = self.data["entries"].get(key)
        if (isinstance(entry, dict) and
                entry.get("platform") == self.platform and
                entry.get("arch") == self.arch and
                entry.get("path") == path_key(path, self.root) and
                entry.get("size") == identity["size"] and
                entry.get("mtime_ns") == identity["mtime_ns"] and
                entry.get("ctime_ns") == identity["ctime_ns"] and
                re.fullmatch(r"[0-9a-f]{64}", str(entry.get("sha256") or ""))):
            return entry["sha256"]

        digest = sha256_file(path)
        record = {
            "platform": self.platform,
            "arch": self.arch,
            "path": path_key(path, self.root),
            "size": identity["size"],
            "mtime_ns": identity["mtime_ns"],
            "ctime_ns": identity["ctime_ns"],
            "sha256": digest,
        }
        self.data["entries"][key] = record
        return digest

    def export(self):
        return self.data

    def save(self, path):
        if not path:
            return
        current = read_json(path, {})
        if (isinstance(current, dict) and
                current.get("schema") == HASH_CACHE_SCHEMA and
                isinstance(current.get("entries"), dict)):
            current["entries"].update(self.data["entries"])
            self.data = current
        atomic_write_json(path, self.data)

    @classmethod
    def load(cls, path, root=None, platform="", arch=""):
        return cls(read_json(path, {}), root=root, platform=platform, arch=arch)


def cached_sha256(path, cache=None, root=None, platform="generic", arch="generic"):
    if isinstance(cache, HashCache):
        return cache.digest(path)
    if cache is None:
        return sha256_file(path)
    helper = HashCache(cache, root=root, platform=platform, arch=arch)
    digest = helper.digest(path)
    if isinstance(cache, dict):
        cache.clear()
        cache.update(helper.export())
    return digest


def artifact_key(kind, content, options=None, platform="", arch=""):
    platform = _context_token(platform, "platform")
    arch = _context_token(arch, "arch")
    return "v2|kind={}|platform={}|arch={}|content={}|options={}".format(
        re.sub(r"[^A-Za-z0-9_.-]+", "_", str(kind)),
        re.sub(r"[^A-Za-z0-9_.-]+", "_", platform),
        re.sub(r"[^A-Za-z0-9_.-]+", "_", arch),
        _digest_text(canonical_json(content)),
        _digest_text(canonical_json(options or {})),
    )


class ArtifactCache:
    """Atomic cache for generated outputs, partitioned by explicit target."""

    def __init__(self, path=None, platform="", arch="", root=None):
        self.path = path
        self.root = os.path.abspath(os.fspath(root or os.getcwd()))
        self.platform = _context_token(platform, "platform")
        self.arch = _context_token(arch, "arch")
        data = read_json(path, {}) if path else {}
        if (not isinstance(data, dict) or
                data.get("schema") != ARTIFACT_CACHE_SCHEMA or
                not isinstance(data.get("entries"), dict)):
            data = {"schema": ARTIFACT_CACHE_SCHEMA, "entries": {}}
        self.data = data

    def _entry_id(self, kind, key):
        context = canonical_json({"platform": self.platform, "arch": self.arch})
        return _digest_text("{}|{}|{}".format(kind, key, context))

    def get(self, kind, key, output, hasher=None):
        entry = self.data["entries"].get(self._entry_id(kind, key))
        if (not isinstance(entry, dict) or entry.get("key") != key or
                entry.get("platform") != self.platform or
                entry.get("arch") != self.arch or
                entry.get("output") != path_key(output, self.root) or
                not os.path.isfile(output)):
            return None
        identity = _stat_identity(output)
        if entry.get("size") != identity["size"]:
            return None
        if (entry.get("mtime_ns") == identity["mtime_ns"] and
                entry.get("ctime_ns") == identity["ctime_ns"]):
            return entry
        digest_function = getattr(hasher, "digest", hasher) if hasher else sha256_file
        digest = digest_function(output)
        if digest.lower() != str(entry.get("sha256") or "").lower():
            return None
        return entry

    def put(self, kind, key, output, digest):
        record = {
            "key": key,
            "platform": self.platform,
            "arch": self.arch,
            "output": path_key(output, self.root),
            "sha256": str(digest).lower(),
        }
        record.update(_stat_identity(output))
        self.data["entries"][self._entry_id(kind, key)] = record

    def save(self):
        if not self.path:
            return
        current = read_json(self.path, {})
        if (isinstance(current, dict) and
                current.get("schema") == ARTIFACT_CACHE_SCHEMA and
                isinstance(current.get("entries"), dict)):
            current["entries"].update(self.data["entries"])
            self.data = current
        atomic_write_json(self.path, self.data)


# ---------- JSON and atomic writes ----------


def read_json(path, default=None):
    if not path or not os.path.isfile(path):
        return default
    try:
        with open(path, "r", encoding="utf-8") as stream:
            return json.load(stream)
    except (OSError, ValueError, TypeError):
        return default


def _temp_path(path):
    full = os.path.abspath(os.fspath(path))
    parent = os.path.dirname(full) or "."
    os.makedirs(parent, exist_ok=True)
    prefix = "." + (os.path.basename(full) or "artifact") + "."
    fd, temporary = tempfile.mkstemp(prefix=prefix, suffix=".tmp", dir=parent)
    os.close(fd)
    return temporary


def _replace_temp(temporary, path, mode=None):
    if mode is not None:
        os.chmod(temporary, mode)
    os.replace(temporary, os.fspath(path))
    try:
        fd = os.open(os.path.dirname(os.path.abspath(os.fspath(path))) or ".", os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    except OSError:
        pass


def atomic_write_bytes(path, data, mode=0o644):
    temporary = _temp_path(path)
    try:
        with open(temporary, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        _replace_temp(temporary, path, mode=mode)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(temporary)
        raise


def atomic_write_text(path, text, encoding="utf-8", mode=0o644):
    atomic_write_bytes(path, text.encode(encoding), mode=mode)


def atomic_write_json(path, value, mode=0o644):
    text = json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    atomic_write_text(path, text, mode=mode)


def atomic_write_json_if_changed(path, value, mode=0o644):
    text = (json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n").encode("utf-8")
    try:
        with open(path, "rb") as stream:
            if stream.read() == text:
                return False
    except OSError:
        pass
    atomic_write_bytes(path, text, mode=mode)
    return True


@contextlib.contextmanager
def atomic_output(path, mode="wb", file_mode=0o644):
    temporary = _temp_path(path)
    try:
        with open(temporary, mode) as stream:
            yield stream
            stream.flush()
            os.fsync(stream.fileno())
        _replace_temp(temporary, path, mode=file_mode)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(temporary)
        raise


def atomic_copy_file(src, dst, mode=0o644):
    temporary = _temp_path(dst)
    try:
        with open(src, "rb") as source, open(temporary, "wb") as target:
            shutil.copyfileobj(source, target, CHUNK_SIZE)
            target.flush()
            os.fsync(target.fileno())
        _replace_temp(temporary, dst, mode=mode)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(temporary)
        raise


def atomic_link_or_copy(src, dst, mode=0o644):
    temporary = _temp_path(dst)
    linked = False
    try:
        with contextlib.suppress(OSError):
            os.unlink(temporary)
        try:
            os.link(src, temporary)
            linked = True
        except OSError:
            with open(src, "rb") as source, open(temporary, "wb") as target:
                shutil.copyfileobj(source, target, CHUNK_SIZE)
                target.flush()
                os.fsync(target.fileno())
            os.chmod(temporary, mode)
        _replace_temp(temporary, dst, mode=None if linked else mode)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(temporary)
        raise


# ---------- deterministic ZIP ----------


def zip_info(name, compress_type=zipfile.ZIP_DEFLATED, mode=0o644):
    info = zipfile.ZipInfo(normalize_rel(name), date_time=FIXED_ZIP_TIME)
    info.compress_type = compress_type
    info.create_system = 3
    # Include the Unix regular-file type as well as permission bits. Apple's
    # ditto treats a bare 0755 value as an unspecified type and extracts 0644.
    info.external_attr = (stat.S_IFREG | (int(mode) & 0o7777)) << 16
    return info


def write_zip_file(zf, source, arcname, level=6, stored=False, mode=None):
    compression = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
    info = zip_info(arcname, compression, 0o644 if mode is None else mode)
    info._compresslevel = None if stored else int(level)
    with open(source, "rb") as fin, zf.open(info, "w", force_zip64=True) as fout:
        shutil.copyfileobj(fin, fout, CHUNK_SIZE)


def write_zip_bytes(zf, data, arcname, level=6, stored=False, mode=0o644):
    compression = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
    info = zip_info(arcname, compression, mode)
    info._compresslevel = None if stored else int(level)
    zf.writestr(info, data, compress_type=compression,
                compresslevel=None if stored else int(level))


def copy_zip_entry(zf, zin, source_info, arcname=None, level=6, stored=False):
    if source_info.is_dir():
        return
    compression = zipfile.ZIP_STORED if stored else zipfile.ZIP_DEFLATED
    info = zip_info(arcname or source_info.filename, compression, 0o644)
    info._compresslevel = None if stored else int(level)
    with zin.open(source_info, "r") as fin, zf.open(info, "w", force_zip64=True) as fout:
        shutil.copyfileobj(fin, fout, CHUNK_SIZE)


@contextlib.contextmanager
def atomic_zipfile(path, compression=zipfile.ZIP_DEFLATED, compresslevel=6):
    temporary = _temp_path(path)
    try:
        with zipfile.ZipFile(
            temporary,
            "w",
            compression=compression,
            compresslevel=compresslevel,
            allowZip64=True,
        ) as archive:
            yield archive
        _replace_temp(temporary, path, mode=0o644)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(temporary)
        raise


def iter_files(root):
    """Yield regular, non-symlink files in stable relative-path order."""
    base = os.path.abspath(os.fspath(root))
    found = []
    for current, dirs, names in os.walk(base, followlinks=False):
        dirs[:] = sorted(
            name for name in dirs
            if not os.path.islink(os.path.join(current, name))
        )
        for name in sorted(names):
            full = os.path.join(current, name)
            if not os.path.islink(full) and os.path.isfile(full):
                found.append((full, os.path.relpath(full, base).replace(os.sep, "/")))
    found.sort(key=lambda pair: pair[1])
    return found


def fingerprint_entries(entries):
    digest = hashlib.sha256()
    for entry in sorted(entries, key=lambda item: item["arc"]):
        digest.update(canonical_json({
            "path": normalize_rel(entry["arc"]),
            "size": int(entry["size"]),
            "sha256": str(entry["sha256"]).lower(),
        }).encode("utf-8"))
        digest.update(b"\n")
    return digest.hexdigest()


def deduplicate_qemu_share(entries, path_field="arc"):
    """Drop only nested qemu/share/qemu files proven identical to qemu/share.

    Root ``qemu/share`` files are never removed. A nested file with no root
    counterpart, a different size, or a different digest is retained.
    Returns ``(kept, removed)`` without mutating the input list.
    """
    normalized = []
    roots = {}
    for entry in entries:
        path = normalize_rel(entry[path_field])
        copy = entry
        if path != entry[path_field]:
            copy = dict(entry)
            copy[path_field] = path
        normalized.append(copy)
        if path.startswith("qemu/share/") and not path.startswith("qemu/share/qemu/"):
            roots[path[len("qemu/share/"):]] = copy

    kept = []
    removed = []
    nested_prefix = "qemu/share/qemu/"
    for entry in normalized:
        path = entry[path_field]
        if path.startswith(nested_prefix):
            relative = path[len(nested_prefix):]
            root_entry = roots.get(relative)
            if (root_entry is not None and
                    int(root_entry.get("size", -1)) == int(entry.get("size", -2)) and
                    re.fullmatch(r"[0-9a-fA-F]{64}", str(root_entry.get("sha256") or "")) and
                    str(root_entry.get("sha256")).lower() == str(entry.get("sha256") or "").lower()):
                removed.append(entry)
                continue
        kept.append(entry)
    return kept, removed


# ---------- manifests ----------


def _normalize_os(value):
    value = str(value or "").strip().lower()
    return {
        "win": "windows", "win64": "windows", "windows64": "windows",
        "mac": "darwin", "macos": "darwin", "osx": "darwin",
    }.get(value, value)


def _normalize_arch(value):
    value = str(value or "").strip().lower().replace(" ", "")
    return {
        "x64": "amd64", "x86_64": "amd64", "x86-64": "amd64",
        "aarch64": "arm64", "i386": "386", "i686": "386",
    }.get(value, value)


def _split_platform(value):
    value = str(value or "").strip().lower()
    if not value:
        return "", "", False
    if value in ("*", "any", "all"):
        return "*", "*", True
    if value in ("win64", "windows64"):
        return "windows", "amd64", True
    if value in ("win32", "windows32"):
        return "windows", "386", True
    normalized_arch = _normalize_arch(value)
    if normalized_arch in ("amd64", "arm64", "386", "arm", "ppc64", "ppc64le", "riscv64", "s390x"):
        return "*", normalized_arch, True
    for separator in ("-", "/", ":", "_"):
        if separator in value:
            left, right = value.split(separator, 1)
            if left and right:
                return _normalize_os(left), _normalize_arch(right), True
    return _normalize_os(value), "", True


def _channel_key(value):
    platform, arch, ok = _split_platform(value)
    if not ok or platform in ("", "*") or arch in ("", "*"):
        raise ValueError("无效 channel: " + str(value))
    return platform + "-" + arch


def _validate_app(app, label):
    if not isinstance(app, dict):
        raise ValueError(label + " 不是对象")
    if not app.get("version") or not app.get("asset"):
        raise ValueError(label + " 缺少 version/asset")
    patches = app.get("patches", [])
    if patches is not None and not isinstance(patches, list):
        raise ValueError(label + ".patches 不是数组")
    for patch in patches or []:
        if not isinstance(patch, dict):
            raise ValueError(label + ".patches 含有非对象节点")


def _validate_components(components, label):
    if not isinstance(components, list):
        raise ValueError(label + " 不是数组")
    for component in components:
        if not isinstance(component, dict):
            raise ValueError(label + " 含有非对象节点")
        if "files" in component and not isinstance(component.get("files"), list):
            raise ValueError(label + " 组件 files 不是数组")


_BUNDLE_FIELDS = {
    "version", "asset", "size", "sha256", "format", "updateMode", "includes",
}
_BUNDLE_INCLUDES = ["app", "runtime", "qemu", "kernel", "image"]


def _validate_bundle(bundle, label):
    if not isinstance(bundle, dict):
        raise ValueError(label + " 不是对象")
    if set(bundle) != _BUNDLE_FIELDS:
        raise ValueError(
            label + " 字段必须恰为 version/asset/size/sha256/format/updateMode/includes"
        )

    try:
        validate_version(bundle["version"])
    except ValueError as exc:
        raise ValueError(label + ".version 无效: {}".format(exc))

    asset = bundle["asset"]
    try:
        normalized_asset = normalize_rel(asset)
    except ValueError as exc:
        raise ValueError(label + ".asset 无效: {}".format(exc))
    if normalized_asset != asset or "/" in asset:
        raise ValueError(label + ".asset 必须是规范 basename")

    size = bundle["size"]
    if not isinstance(size, int) or isinstance(size, bool) or size <= 0:
        raise ValueError(label + ".size 必须是正整数")
    if (not isinstance(bundle["sha256"], str) or
            re.fullmatch(r"[0-9a-f]{64}", bundle["sha256"]) is None):
        raise ValueError(label + ".sha256 必须是小写 SHA256")
    if bundle["format"] not in ("exe", "zip", "tar.gz"):
        raise ValueError(label + ".format 必须是 exe、zip 或 tar.gz")
    if bundle["updateMode"] != "manual":
        raise ValueError(label + ".updateMode 必须是 manual")
    if bundle["includes"] != _BUNDLE_INCLUDES:
        raise ValueError(
            label + ".includes 必须依次包含 app/runtime/qemu/kernel/image"
        )


def load_manifest(path, minimum_schema=3):
    with open(path, "r", encoding="utf-8") as stream:
        manifest = json.load(stream)
    if not isinstance(manifest, dict):
        raise ValueError("manifest 不是对象")
    try:
        schema = int(manifest.get("schema", 0))
    except (TypeError, ValueError):
        raise ValueError("manifest schema 无效")
    if schema < minimum_schema:
        raise ValueError("manifest schema 过低")
    _validate_app(manifest.get("app"), "manifest app")
    _validate_components(manifest.get("components"), "manifest components")

    if schema >= 4:
        channels = manifest.get("channels")
        if not isinstance(channels, dict) or not channels:
            raise ValueError("schema 4 manifest 缺少 channels")
        normalized = {}
        for key, channel in channels.items():
            canonical = _channel_key(key)
            if canonical in normalized:
                raise ValueError("manifest channel 重复: " + canonical)
            if not isinstance(channel, dict):
                raise ValueError("manifest channel 不是对象: " + str(key))
            _validate_app(channel.get("app"), "channel {} app".format(key))
            _validate_components(channel.get("components"), "channel {} components".format(key))
            if "bundles" in channel:
                bundles = channel["bundles"]
                if not isinstance(bundles, dict):
                    raise ValueError("channel {} bundles 不是对象".format(key))
                unknown = set(bundles) - {"full"}
                if unknown:
                    raise ValueError(
                        "channel {} bundles 含有未知节点: {}".format(
                            key, ", ".join(sorted(unknown))
                        )
                    )
                if "full" in bundles:
                    _validate_bundle(
                        bundles["full"], "channel {} bundles.full".format(key)
                    )
            normalized[canonical] = channel
        windows = normalized.get("windows-amd64")
        if windows is None:
            raise ValueError("schema 4 manifest 缺少 windows-amd64 兼容 channel")
        if (manifest.get("app") != windows.get("app") or
                manifest.get("components") != windows.get("components")):
            raise ValueError("schema 4 顶层 Windows 镜像与 channel 不一致")
    return manifest


def manifest_channels(manifest):
    """Return ``(channel, app, components)`` records in stable order."""
    if int(manifest.get("schema", 0)) >= 4:
        result = []
        for key, channel in manifest.get("channels", {}).items():
            result.append((_channel_key(key), channel["app"], channel["components"]))
        result.sort(key=lambda item: item[0])
        return result
    return [("windows-amd64", manifest.get("app") or {},
             manifest.get("components") or [])]


def manifest_references(manifest):
    """Collect every app/patch/component/bundle reference in stable order."""
    bundles = {}
    if int(manifest.get("schema", 0)) >= 4:
        for key, channel in manifest.get("channels", {}).items():
            if not isinstance(channel, dict):
                continue
            bundle_group = channel.get("bundles")
            if (isinstance(bundle_group, dict) and
                    isinstance(bundle_group.get("full"), dict)):
                bundles[_channel_key(key)] = bundle_group["full"]

    references = []
    for channel, app, components in manifest_channels(manifest):
        if app.get("asset"):
            references.append({"channel": channel, "type": "app", "node": app})
        for patch in app.get("patches") or []:
            if patch.get("asset"):
                references.append({"channel": channel, "type": "patch", "node": patch})
        for component in components:
            if component.get("asset"):
                references.append({"channel": channel, "type": "component", "node": component})
        if channel in bundles:
            references.append({"channel": channel, "type": "bundle", "node": bundles[channel]})
    return references


def _component_constraints(component):
    raw_os = (component.get("os") or component.get("goos") or
              component.get("target_os") or "")
    raw_arch = (component.get("arch") or component.get("goarch") or
                component.get("target_arch") or component.get("architecture") or "")
    direct_os, direct_arch = _normalize_os(raw_os), _normalize_arch(raw_arch)
    if raw_os and not raw_arch:
        parsed_os, parsed_arch, ok = _split_platform(raw_os)
        if ok and parsed_arch:
            direct_os, direct_arch = parsed_os, parsed_arch
    constraints = []
    if direct_os or direct_arch:
        constraints.append((direct_os, direct_arch))
    if component.get("platform"):
        parsed_os, parsed_arch, ok = _split_platform(component["platform"])
        if ok:
            constraints.append((parsed_os, parsed_arch))
    platforms = component.get("platforms")
    if platforms is not None:
        if not isinstance(platforms, list):
            return []
        for value in platforms:
            parsed_os, parsed_arch, ok = _split_platform(value)
            if ok:
                constraints.append((parsed_os, parsed_arch))
    return constraints


def component_platform_score(component, platform, arch, implicit=False):
    if not isinstance(component, dict):
        return -1
    target_os, target_arch = _normalize_os(platform), _normalize_arch(arch)
    constraints = _component_constraints(component)
    if not constraints:
        return 0 if implicit or (target_os == "windows" and target_arch == "amd64") else -1
    best = -1
    for constraint_os, constraint_arch in constraints:
        if constraint_os not in ("", "*") and constraint_os != target_os:
            continue
        if constraint_arch not in ("", "*") and constraint_arch != target_arch:
            continue
        score = 10
        if constraint_os not in ("", "*"):
            score += 2
        if constraint_arch not in ("", "*"):
            score += 2
        best = max(best, score)
    return best


def manifest_target(manifest, platform, arch):
    target = _channel_key("{}-{}".format(platform, arch))
    if int(manifest.get("schema", 0)) >= 4:
        for key, app, components in manifest_channels(manifest):
            if key == target:
                return app, components, True
        if target == "windows-amd64":
            return manifest.get("app") or {}, manifest.get("components") or [], True
        return {}, [], False
    return manifest.get("app") or {}, manifest.get("components") or [], True


def component_by_id(manifest, component_id):
    for component in manifest.get("components", []):
        if isinstance(component, dict) and component.get("id") == component_id:
            return component
    return None


def component_for_target(manifest, component_id, platform, arch):
    _app, components, available = manifest_target(manifest, platform, arch)
    if not available:
        return None
    implicit = int(manifest.get("schema", 0)) >= 4
    best = None
    best_score = -1
    for component in components:
        if not isinstance(component, dict) or component.get("id") != component_id:
            continue
        score = component_platform_score(component, platform, arch, implicit=implicit)
        if score > best_score:
            best, best_score = component, score
    return best


def verify_file(path, size=None, digest=None, hasher=None):
    if not os.path.isfile(path):
        raise FileNotFoundError(path)
    actual_size = os.path.getsize(path)
    if size is not None and int(size) != actual_size:
        raise ValueError("文件大小不符: {} ({} != {})".format(path, actual_size, size))
    hash_function = getattr(hasher, "digest", hasher) if hasher else sha256_file
    actual_digest = hash_function(path)
    if digest and actual_digest.lower() != str(digest).lower():
        raise ValueError("文件 SHA256 不符: {}".format(path))
    return actual_digest


def manifest_component_path(manifest, component_id, base, hasher=None,
                            platform="", arch=""):
    component = component_for_target(manifest, component_id, platform, arch)
    if not component:
        raise ValueError("manifest 缺少组件: " + component_id)
    asset = component.get("asset")
    if not asset:
        raise ValueError("组件没有 asset: " + component_id)
    path = safe_join(base, asset)
    verify_file(path, component.get("size"), component.get("sha256"), hasher=hasher)
    return path


def manifest_source_path(component, fallback_root):
    return resolve_manifest_source(component.get("source") or "", fallback_root)


def manifest_records(manifest, ids=None, platform="", arch=""):
    wanted = set(ids) if ids is not None else None
    _app, target_components, _available = manifest_target(manifest, platform, arch)
    component_ids = (wanted if wanted is not None else {
        component.get("id") for component in target_components
        if isinstance(component, dict)
    })
    records = []
    for component_id in component_ids:
        component = component_for_target(manifest, component_id, platform, arch)
        if component is None:
            continue
        files = [dict(item) for item in (component.get("files") or [])
                 if isinstance(item, dict)]
        files.sort(key=lambda item: str(item.get("path", "")))
        records.append({
            "id": component.get("id"),
            "version": component.get("version"),
            "asset": component.get("asset"),
            "kind": component.get("kind"),
            "size": component.get("size"),
            "sha256": component.get("sha256"),
            "files": files,
        })
    records.sort(key=lambda item: str(item.get("id")))
    return records

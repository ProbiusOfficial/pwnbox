#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Stage a relocatable x86_64 QEMU from the native platform package manager.

Usage:
    python scripts/stage-qemu.py --platform darwin-arm64 \
        --output out/stage/qemu --metadata out/state/qemu-darwin-arm64.json
    python scripts/stage-qemu.py verify --platform darwin-arm64 \
        --output out/stage/qemu --metadata out/state/qemu-darwin-arm64.json
"""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import json
import os
import re
import secrets
import shutil
import stat
import struct
import subprocess
import sysconfig
import tempfile
from dataclasses import dataclass
from pathlib import Path, PurePosixPath


SUPPORTED_PLATFORMS = {
    "darwin-amd64": ("darwin", "amd64"),
    "darwin-arm64": ("darwin", "arm64"),
    "linux-amd64": ("linux", "amd64"),
}
GUEST_ARCH = "x86_64"
CHUNK_SIZE = 8 << 20
UPSTREAM_URL = "https://www.qemu.org/"
SOURCE_URL = "https://gitlab.com/qemu-project/qemu"
SYSTEM_MACHO_PREFIXES = (
    "/System/Library/",
    "/Library/Apple/System/Library/",
    "/usr/lib/",
)
GLIBC_CORE_PREFIXES = (
    "ld-linux",
    "libanl.so",
    "libc.so",
    "libdl.so",
    "libm.so",
    "libmvec.so",
    "libnss_",
    "libpthread.so",
    "libresolv.so",
    "librt.so",
    "libthread_db.so",
    "libutil.so",
)
QEMU_VERSION_RE = re.compile(r"QEMU emulator version ([0-9][0-9A-Za-z.+-]*)")
QEMU_IMG_VERSION_RE = re.compile(r"qemu-img version ([0-9][0-9A-Za-z.+-]*)")


class StageError(RuntimeError):
    pass


@dataclass(frozen=True)
class Target:
    name: str
    os_name: str
    arch: str


@dataclass(frozen=True)
class CopyRecord:
    source: Path
    destination: Path
    relative: str


@dataclass(frozen=True)
class MachNode:
    source: Path
    destination: Path
    executable_source: Path


@dataclass
class BuildResult:
    version: str
    source: dict
    license: dict


def command_text(arguments):
    return " ".join(str(item) for item in arguments)


def run_command(arguments, *, env=None, timeout=120, check=True):
    try:
        result = subprocess.run(
            [os.fspath(item) for item in arguments],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            errors="replace",
            env=env,
            timeout=timeout,
            check=False,
        )
    except OSError as exc:
        raise StageError(f"无法执行 {command_text(arguments)}: {exc}") from exc
    except subprocess.TimeoutExpired as exc:
        raise StageError(f"命令超时: {command_text(arguments)}") from exc
    if check and result.returncode != 0:
        output = "\n".join(
            part.strip() for part in (result.stdout, result.stderr) if part.strip()
        )
        suffix = f"\n{output}" if output else ""
        raise StageError(
            f"命令失败（exit {result.returncode}）: {command_text(arguments)}{suffix}"
        )
    return result


def normalize_relative(value):
    if not isinstance(value, str):
        raise StageError("内部路径必须是字符串")
    if not value or "\x00" in value or "\\" in value:
        raise StageError(f"非法相对路径: {value!r}")
    path = PurePosixPath(value)
    if path.is_absolute() or any(part in ("", ".", "..") for part in path.parts):
        raise StageError(f"相对路径越界: {value!r}")
    normalized = path.as_posix()
    if normalized in ("", ".", "..") or normalized.startswith("../"):
        raise StageError(f"相对路径越界: {value!r}")
    return normalized


def is_within(path, root):
    try:
        return os.path.commonpath((os.fspath(path), os.fspath(root))) == os.fspath(root)
    except ValueError:
        return False


def safe_join(root, relative):
    relative = normalize_relative(relative)
    base = Path(root).resolve(strict=True)
    candidate = base.joinpath(*relative.split("/"))
    candidate_abs = Path(os.path.abspath(candidate))
    if not is_within(candidate_abs, base):
        raise StageError(f"路径越界: {relative}")
    current = base
    for part in relative.split("/")[:-1]:
        current = current / part
        if current.exists() or current.is_symlink():
            if current.is_symlink():
                raise StageError(f"目标路径含有符号链接: {relative}")
            if not current.is_dir():
                raise StageError(f"目标父路径不是目录: {relative}")
    return candidate_abs


def reject_parent_components(raw, label):
    value = os.fspath(raw)
    if not value or "\x00" in value:
        raise StageError(f"{label} 为空或含有 NUL")
    if ".." in Path(value).parts:
        raise StageError(f"{label} 含有 ..: {value}")


def prepare_output_target(raw):
    reject_parent_components(raw, "--output")
    absolute = Path(os.path.abspath(os.fspath(raw)))
    if absolute.name in ("", ".", ".."):
        raise StageError("--output 必须指向 qemu 目录")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    parent = absolute.parent.resolve(strict=True)
    target = parent / absolute.name
    if target.is_symlink():
        raise StageError(f"输出目录不能是符号链接: {target}")
    if target.exists() and not target.is_dir():
        raise StageError(f"输出路径不是目录: {target}")
    return target


def prepare_metadata_target(raw):
    reject_parent_components(raw, "--metadata")
    absolute = Path(os.path.abspath(os.fspath(raw)))
    if absolute.name in ("", ".", ".."):
        raise StageError("--metadata 必须指向 JSON 文件")
    absolute.parent.mkdir(parents=True, exist_ok=True)
    parent = absolute.parent.resolve(strict=True)
    target = parent / absolute.name
    if target.is_symlink():
        raise StageError(f"metadata 不能是符号链接: {target}")
    if target.exists() and (target.is_dir() or not target.is_file()):
        raise StageError(f"metadata 不是 regular file: {target}")
    return target


def existing_output_target(raw):
    reject_parent_components(raw, "--output")
    supplied = Path(os.path.abspath(os.fspath(raw)))
    if supplied.is_symlink():
        raise StageError(f"输出目录不能是符号链接: {supplied}")
    try:
        target = supplied.resolve(strict=True)
    except OSError as exc:
        raise StageError(f"输出目录不存在: {supplied}") from exc
    if not target.is_dir():
        raise StageError(f"输出路径不是目录: {target}")
    return target


def existing_metadata_target(raw):
    reject_parent_components(raw, "--metadata")
    supplied = Path(os.path.abspath(os.fspath(raw)))
    if supplied.is_symlink():
        raise StageError(f"metadata 不能是符号链接: {supplied}")
    try:
        target = supplied.resolve(strict=True)
    except OSError as exc:
        raise StageError(f"metadata 不存在: {supplied}") from exc
    if not target.is_file():
        raise StageError(f"metadata 不是 regular file: {target}")
    return target


def package_source(path, allowed_roots, *, allow_alias=False, label="源文件"):
    supplied = Path(path)
    if supplied.is_symlink() and not allow_alias:
        raise StageError(f"{label} 是符号链接: {supplied}")
    try:
        resolved = supplied.resolve(strict=True)
    except OSError as exc:
        raise StageError(f"{label} 不存在: {supplied}") from exc
    info = resolved.stat()
    if not stat.S_ISREG(info.st_mode):
        raise StageError(f"{label} 不是 regular file: {resolved}")
    roots = [Path(root).resolve(strict=True) for root in allowed_roots]
    if roots and not any(is_within(resolved, root) for root in roots):
        raise StageError(f"{label} 越出受信根目录: {resolved}")
    return resolved


def hash_file(path):
    path = Path(path)
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or path.is_symlink():
        raise StageError(f"需要 regular file: {path}")
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(CHUNK_SIZE), b""):
            digest.update(chunk)
    after = path.stat()
    before_identity = (
        info.st_size,
        getattr(info, "st_mtime_ns", int(info.st_mtime * 1e9)),
        getattr(info, "st_ctime_ns", int(info.st_ctime * 1e9)),
    )
    after_identity = (
        after.st_size,
        getattr(after, "st_mtime_ns", int(after.st_mtime * 1e9)),
        getattr(after, "st_ctime_ns", int(after.st_ctime * 1e9)),
    )
    if before_identity != after_identity:
        raise StageError(f"文件在计算 SHA256 时发生变化: {path}")
    return digest.hexdigest()


def copy_regular(source, destination, *, allowed_roots, mode=None, allow_alias=False):
    source = package_source(
        source, allowed_roots, allow_alias=allow_alias, label="待复制文件"
    )
    destination = Path(destination)
    destination.parent.mkdir(parents=True, exist_ok=True)
    if destination.exists() or destination.is_symlink():
        raise StageError(f"目标文件重复或已是符号链接: {destination}")
    source_mode = stat.S_IMODE(source.stat().st_mode)
    output_mode = mode if mode is not None else (0o755 if source_mode & 0o111 else 0o644)
    try:
        with source.open("rb") as input_stream, destination.open("xb") as output_stream:
            shutil.copyfileobj(input_stream, output_stream, CHUNK_SIZE)
            output_stream.flush()
            os.fsync(output_stream.fileno())
        os.chmod(destination, output_mode)
    except BaseException:
        with contextlib.suppress(OSError):
            destination.unlink()
        raise
    return CopyRecord(source, destination, destination.name)


def copy_tree(source_root, destination_root, *, allowed_roots, dereference=False,
              selector=None):
    supplied = Path(source_root)
    try:
        source_root = supplied.resolve(strict=True)
    except OSError as exc:
        raise StageError(f"源目录不存在: {supplied}") from exc
    roots = [Path(root).resolve(strict=True) for root in allowed_roots]
    if not source_root.is_dir() or not any(
            is_within(source_root, root) for root in roots):
        raise StageError(f"源目录越出受信根目录: {source_root}")
    destination_root = Path(destination_root)
    destination_root.mkdir(parents=True, exist_ok=True)
    records = []

    def walk(current_source, relative_parts):
        try:
            entries = sorted(os.scandir(current_source), key=lambda item: item.name)
        except OSError as exc:
            raise StageError(f"无法读取源目录 {current_source}: {exc}") from exc
        for entry in entries:
            child_parts = (*relative_parts, entry.name)
            relative = normalize_relative("/".join(child_parts))
            source = Path(entry.path)
            info = entry.stat(follow_symlinks=False)
            if stat.S_ISLNK(info.st_mode):
                if not dereference:
                    raise StageError(f"源目录含有符号链接: {source}")
                try:
                    resolved = source.resolve(strict=True)
                except OSError as exc:
                    raise StageError(f"源符号链接无法解析: {source}") from exc
                if not any(is_within(resolved, root) for root in roots):
                    raise StageError(f"源符号链接越出受信根目录: {source} -> {resolved}")
                if resolved.is_dir():
                    raise StageError(f"源目录含有目录符号链接: {source} -> {resolved}")
                info = resolved.stat()
                source = resolved
            if stat.S_ISDIR(info.st_mode):
                (destination_root.joinpath(*child_parts)).mkdir(
                    parents=True, exist_ok=True
                )
                walk(source, child_parts)
                continue
            if not stat.S_ISREG(info.st_mode):
                raise StageError(f"源目录含有特殊文件: {source}")
            if selector is not None and not selector(relative):
                continue
            destination = safe_join(destination_root, relative)
            source_mode = stat.S_IMODE(source.stat().st_mode)
            mode = 0o755 if source_mode & 0o111 else 0o644
            record = copy_regular(
                source,
                destination,
                allowed_roots=roots,
                mode=mode,
                allow_alias=True,
            )
            records.append(CopyRecord(record.source, record.destination, relative))

    walk(source_root, ())
    return records


def write_text(root, relative, text, mode=0o644):
    destination = safe_join(root, relative)
    destination.parent.mkdir(parents=True, exist_ok=True)
    if destination.exists() or destination.is_symlink():
        raise StageError(f"生成文件与现有文件冲突: {destination}")
    with destination.open("x", encoding="utf-8", newline="\n") as stream:
        stream.write(text)
        stream.flush()
        os.fsync(stream.fileno())
    os.chmod(destination, mode)
    return destination


def detect_host():
    os_name = {"Darwin": "darwin", "Linux": "linux"}.get(platform_system())
    arch = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "arm64": "arm64",
        "aarch64": "arm64",
    }.get(platform_machine().strip().lower())
    if os_name is None or arch is None:
        raise StageError(
            f"不支持的宿主平台: {platform_system()}/{platform_machine()}"
        )
    return os_name, arch


def platform_system():
    import platform

    return platform.system()


def platform_machine():
    import platform

    return platform.machine()


def validate_target(target):
    host_os, host_arch = detect_host()
    if (host_os, host_arch) != (target.os_name, target.arch):
        raise StageError(
            "QEMU 必须在原生 runner 上组装："
            f"target={target.name}, host={host_os}-{host_arch}"
        )


def binary_architectures(path):
    with Path(path).open("rb") as stream:
        data = stream.read(4096)
    if len(data) < 20:
        raise StageError(f"二进制文件过小: {path}")
    if data[:4] == b"\x7fELF":
        endian = "<" if data[5] == 1 else ">" if data[5] == 2 else None
        if endian is None:
            raise StageError(f"ELF 字节序无效: {path}")
        machine = struct.unpack_from(endian + "H", data, 18)[0]
        architecture = {62: "amd64", 183: "arm64"}.get(machine)
        if architecture is None:
            raise StageError(f"不支持的 ELF machine={machine}: {path}")
        return {architecture}

    magic = data[:4]
    thin = {
        b"\xce\xfa\xed\xfe": ("<", 7),
        b"\xcf\xfa\xed\xfe": ("<", 7),
        b"\xfe\xed\xfa\xce": (">", 7),
        b"\xfe\xed\xfa\xcf": (">", 7),
    }
    if magic in thin:
        endian, _header_size = thin[magic]
        cpu_type = struct.unpack_from(endian + "I", data, 4)[0]
        architecture = {
            0x01000007: "amd64",
            0x0100000C: "arm64",
        }.get(cpu_type)
        if architecture is None:
            raise StageError(f"不支持的 Mach-O cputype=0x{cpu_type:x}: {path}")
        return {architecture}

    fat_formats = {
        b"\xca\xfe\xba\xbe": (">", 20),
        b"\xbe\xba\xfe\xca": ("<", 20),
        b"\xca\xfe\xba\xbf": (">", 32),
        b"\xbf\xba\xfe\xca": ("<", 32),
    }
    if magic in fat_formats:
        endian, entry_size = fat_formats[magic]
        count = struct.unpack_from(endian + "I", data, 4)[0]
        if count > 32 or 8 + count * entry_size > len(data):
            raise StageError(f"Mach-O fat header 无效: {path}")
        result = set()
        for index in range(count):
            cpu_type = struct.unpack_from(endian + "I", data, 8 + index * entry_size)[0]
            architecture = {
                0x01000007: "amd64",
                0x0100000C: "arm64",
            }.get(cpu_type)
            if architecture:
                result.add(architecture)
        if not result:
            raise StageError(f"Mach-O fat binary 没有受支持架构: {path}")
        return result
    raise StageError(f"既不是 ELF 也不是 Mach-O: {path}")


def validate_binary_architecture(path, target):
    architectures = binary_architectures(path)
    if target.arch not in architectures:
        raise StageError(
            f"二进制架构与 target 不符: {path} "
            f"target={target.arch}, binary={','.join(sorted(architectures))}"
        )


def parse_qemu_version(output, image=False):
    pattern = QEMU_IMG_VERSION_RE if image else QEMU_VERSION_RE
    match = pattern.search(output)
    if not match:
        raise StageError(f"无法解析 QEMU 版本: {output.strip()}")
    return match.group(1)


def source_qemu_version(system_binary, image_binary):
    system_output = run_command([system_binary, "--version"], timeout=30).stdout
    image_output = run_command([image_binary, "--version"], timeout=30).stdout
    version = parse_qemu_version(system_output)
    image_version = parse_qemu_version(image_output, image=True)
    if version != image_version:
        raise StageError(
            f"qemu-system 与 qemu-img 版本不一致: {version} != {image_version}"
        )
    return version


def mac_firmware_selected(relative):
    parts = PurePosixPath(relative).parts
    name = parts[-1]
    if parts[0] == "keymaps":
        return True
    if parts[0] == "firmware":
        return "i386" in name or "x86_64" in name
    if len(parts) != 1:
        return False
    patterns = (
        r"bios(?:-256k|-microvm)?\.bin",
        r"edk2-(?:i386|x86_64)-.+\.fd",
        r"edk2-licenses\.txt",
        r"efi-.+\.rom",
        r"kvmvapic\.bin",
        r"linuxboot(?:_dma)?\.bin",
        r"multiboot(?:_dma)?\.bin",
        r"pvh\.bin",
        r"qboot\.rom",
        r"pxe-.+\.rom",
        r"smbios\.bin",
        r"vgabios(?:-.+)?\.bin",
        r"qemu_vga\.ndrv",
    )
    return any(re.fullmatch(pattern, name) for pattern in patterns)


def is_macho(path):
    try:
        with Path(path).open("rb") as stream:
            magic = stream.read(4)
    except OSError:
        return False
    return magic in {
        b"\xce\xfa\xed\xfe", b"\xcf\xfa\xed\xfe",
        b"\xfe\xed\xfa\xce", b"\xfe\xed\xfa\xcf",
        b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca",
        b"\xca\xfe\xba\xbf", b"\xbf\xba\xfe\xca",
    }


def is_elf(path):
    try:
        with Path(path).open("rb") as stream:
            return stream.read(4) == b"\x7fELF"
    except OSError:
        return False


def mach_dependencies(path):
    output = run_command(["otool", "-L", path], timeout=30).stdout
    dependencies = []
    for line in output.splitlines()[1:]:
        match = re.match(r"^\s*(.+?) \(compatibility version ", line)
        if match:
            dependencies.append(match.group(1))
    return dependencies


def mach_rpaths(path):
    output = run_command(["otool", "-l", path], timeout=30).stdout
    result = []
    in_rpath = False
    for line in output.splitlines():
        stripped = line.strip()
        if stripped == "cmd LC_RPATH":
            in_rpath = True
            continue
        if in_rpath and stripped.startswith("path "):
            value = stripped[5:].split(" (offset ", 1)[0]
            result.append(value)
            in_rpath = False
        elif stripped == "cmdsize" and in_rpath:
            continue
    return result


def system_mach_dependency(value):
    return value.startswith(SYSTEM_MACHO_PREFIXES)


def resolve_mach_dependency(value, source, executable_source, brew_root, rpaths):
    if value.startswith("/"):
        candidates = [Path(value)]
    elif value.startswith("@loader_path/"):
        candidates = [source.parent / value[len("@loader_path/"):]]
    elif value.startswith("@executable_path/"):
        candidates = [
            executable_source.parent / value[len("@executable_path/"):]
        ]
    elif value.startswith("@rpath/"):
        suffix = value[len("@rpath/"):]
        candidates = []
        for rpath in rpaths:
            expanded = rpath
            if expanded.startswith("@loader_path/"):
                expanded = source.parent / expanded[len("@loader_path/"):]
            elif expanded == "@loader_path":
                expanded = source.parent
            elif expanded.startswith("@executable_path/"):
                expanded = executable_source.parent / expanded[len("@executable_path/"):]
            elif expanded == "@executable_path":
                expanded = executable_source.parent
            candidate_path = Path(expanded) / suffix
            candidates.append(candidate_path)
        candidates.append(source.parent / suffix)
    else:
        raise StageError(f"不支持的 Mach-O install name: {value}")

    for candidate in candidates:
        try:
            resolved = candidate.resolve(strict=True)
        except OSError:
            continue
        if is_within(resolved, brew_root) and resolved.is_file():
            return package_source(
                candidate,
                [brew_root],
                allow_alias=True,
                label="Mach-O 依赖",
            )
    raise StageError(f"无法从 Homebrew 根目录解析 Mach-O 依赖 {value}: {source}")


def collect_mac_dependencies(root, initial_nodes, brew_root):
    nodes = list(initial_nodes)
    source_to_destination = {}
    destination_sources = {}
    for node in nodes:
        source_to_destination[node.source] = node.destination
        destination_sources[node.destination] = node.source

    rewrites = {}
    index = 0
    while index < len(nodes):
        node = nodes[index]
        index += 1
        rpaths = mach_rpaths(node.source)
        for install_name in mach_dependencies(node.source):
            if system_mach_dependency(install_name):
                continue
            dependency_source = resolve_mach_dependency(
                install_name,
                node.source,
                node.executable_source,
                brew_root,
                rpaths,
            )
            dependency_destination = source_to_destination.get(dependency_source)
            if dependency_destination is None:
                name = Path(install_name).name
                if name in ("", ".", ".."):
                    raise StageError(f"Mach-O 依赖名非法: {install_name}")
                dependency_destination = safe_join(root, f"lib/{name}")
                if dependency_destination.exists():
                    other_source = destination_sources.get(dependency_destination)
                    if (other_source is None or
                            hash_file(other_source) != hash_file(dependency_source)):
                        raise StageError(
                            f"Mach-O 依赖 basename 冲突: {dependency_destination.name}"
                        )
                else:
                    copy_regular(
                        dependency_source,
                        dependency_destination,
                        allowed_roots=[brew_root],
                        mode=0o644,
                        allow_alias=True,
                    )
                source_to_destination[dependency_source] = dependency_destination
                destination_sources[dependency_destination] = dependency_source
                nodes.append(MachNode(
                    dependency_source,
                    dependency_destination,
                    node.executable_source,
                ))
            rewrites.setdefault(node.destination, {})[install_name] = dependency_destination
    return nodes, rewrites


def rewrite_mac_nodes(root, nodes, rewrites):
    install_name_tool = shutil.which("install_name_tool")
    codesign = shutil.which("codesign")
    if not install_name_tool or not codesign:
        raise StageError("macOS 需要 install_name_tool 与 codesign")

    unique_nodes = {}
    for node in nodes:
        unique_nodes[node.destination] = node
    for destination in sorted(unique_nodes, key=lambda item: item.as_posix()):
        os.chmod(destination, stat.S_IMODE(destination.stat().st_mode) | stat.S_IWUSR)
        for old_name, dependency_destination in sorted(
                rewrites.get(destination, {}).items()):
            relative = os.path.relpath(dependency_destination, destination.parent)
            replacement = "@loader_path/" + relative.replace(os.sep, "/")
            run_command([
                install_name_tool,
                "-change",
                old_name,
                replacement,
                destination,
            ])
        if "lib" in destination.relative_to(root).parts:
            run_command([
                install_name_tool,
                "-id",
                "@loader_path/" + destination.name,
                destination,
            ])

    def sign_order(path):
        relative = path.relative_to(root)
        executable = relative.parts and relative.parts[0] == "bin"
        return (1 if executable else 0, relative.as_posix())

    for destination in sorted(unique_nodes, key=sign_order):
        run_command([codesign, "--force", "--sign", "-", destination], timeout=60)


def homebrew_keg(source, brew_root):
    try:
        relative = Path(source).resolve(strict=True).relative_to(
            Path(brew_root).resolve(strict=True)
        )
    except (OSError, ValueError):
        return None
    if len(relative.parts) < 4 or relative.parts[0] != "Cellar":
        return None
    name, version = relative.parts[1], relative.parts[2]
    if name in ("", ".", "..") or version in ("", ".", ".."):
        return None
    keg_root = Path(brew_root) / "Cellar" / name / version
    try:
        keg_root = keg_root.resolve(strict=True)
    except OSError:
        return None
    if not keg_root.is_dir() or not is_within(source, keg_root):
        return None
    return name, version, keg_root


def homebrew_installed_info(brew):
    result = run_command(
        [brew, "info", "--json=v2", "--installed"],
        timeout=60,
        check=False,
    )
    if result.returncode != 0:
        return {}
    try:
        value = json.loads(result.stdout)
    except (TypeError, ValueError):
        return {}
    formulae = value.get("formulae") if isinstance(value, dict) else None
    if not isinstance(formulae, list):
        return {}
    info = {}
    for item in formulae:
        if not isinstance(item, dict):
            continue
        for key in (item.get("name"), item.get("full_name")):
            if isinstance(key, str) and key:
                info[key] = item
    return info


def mac_notice_filename(name):
    lower = name.lower()
    for prefix in ("license", "licence", "copying", "notice", "copyright"):
        if lower == prefix or lower.startswith((prefix + ".", prefix + "-", prefix + "_")):
            return True
    return False


def mac_keg_notice_sources(keg_root):
    candidates = []
    try:
        root_entries = sorted(os.scandir(keg_root), key=lambda item: item.name)
    except OSError as exc:
        raise StageError(f"无法读取 Homebrew keg: {keg_root}: {exc}") from exc
    for entry in root_entries:
        if mac_notice_filename(entry.name):
            candidates.append(Path(entry.path))

    docs = Path(keg_root) / "share/doc"
    if docs.is_dir():
        for current, directories, names in os.walk(
                docs, topdown=True, followlinks=False):
            directories[:] = sorted(
                name for name in directories
                if not Path(current, name).is_symlink()
            )
            for name in sorted(names):
                if mac_notice_filename(name):
                    candidates.append(Path(current) / name)

    result = []
    seen = set()
    for candidate in candidates:
        try:
            source = package_source(
                candidate,
                [keg_root],
                allow_alias=True,
                label="Homebrew 依赖许可证",
            )
        except StageError:
            continue
        if source in seen:
            continue
        seen.add(source)
        result.append(source)
    result.sort(key=lambda item: item.relative_to(keg_root).as_posix())
    return result


def copy_mac_dependency_notices(root, dependency_nodes, brew, brew_root):
    groups = {}
    for node in dependency_nodes:
        keg = homebrew_keg(node.source, brew_root)
        if keg is None:
            key = (node.source.name, "NOASSERTION")
            groups.setdefault(key, None)
        else:
            name, version, keg_root = keg
            key = (name, version)
            existing = groups.setdefault(key, keg_root)
            if existing != keg_root:
                raise StageError(f"Homebrew 依赖 keg 冲突: {name} {version}")

    info_by_name = homebrew_installed_info(brew) if groups else {}
    records = []
    license_files = []
    for (name, version), keg_root in sorted(groups.items()):
        info = info_by_name.get(name, {})
        license_name = info.get("license")
        if not isinstance(license_name, str) or not license_name.strip():
            license_name = "NOASSERTION"
        source_url = info.get("homepage")
        formula_url = f"https://formulae.brew.sh/formula/{name}"
        if not isinstance(source_url, str) or not source_url.startswith(("https://", "http://")):
            source_url = formula_url
        notice_files = []
        if keg_root is not None:
            for source in mac_keg_notice_sources(keg_root):
                source_relative = source.relative_to(keg_root)
                if source_relative.parts[:2] == ("share", "doc"):
                    tail = source_relative.parts[2:]
                    destination_relative = PurePosixPath("share-doc").joinpath(*tail)
                else:
                    destination_relative = PurePosixPath(source_relative.name)
                destination = safe_join(
                    root,
                    f"share/doc/qemu/dependencies/{name}/"
                    f"{destination_relative.as_posix()}",
                )
                copy_regular(
                    source,
                    destination,
                    allowed_roots=[keg_root],
                    mode=0o644,
                    allow_alias=True,
                )
                logical = "qemu/" + destination.relative_to(root).as_posix()
                notice_files.append(logical)
                license_files.append(logical)
        records.append({
            "name": name,
            "version": version,
            "license": license_name,
            "sourceURL": source_url,
            "formulaURL": formula_url,
            "noticeFiles": notice_files,
        })

    inventory = "qemu/share/doc/qemu/dependencies/DEPENDENCIES.json"
    write_text(
        root,
        "share/doc/qemu/dependencies/DEPENDENCIES.json",
        json.dumps(records, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
    )
    license_files.append(inventory)
    return records, license_files, inventory


def copy_mac_notices(root, qemu_root, version, package_version,
                     dependency_nodes, brew, brew_root):
    license_relative = []
    for name in ("COPYING", "COPYING.LIB", "LICENSE"):
        source = qemu_root / name
        if not source.is_file() or source.is_symlink():
            raise StageError(f"Homebrew QEMU 缺少许可证文件: {source}")
        destination = safe_join(root, f"share/doc/qemu/{name}")
        copy_regular(
            source,
            destination,
            allowed_roots=[qemu_root],
            mode=0o644,
        )
        license_relative.append(f"qemu/share/doc/qemu/{name}")

    sbom = qemu_root / "sbom.spdx.json"
    sbom_relative = ""
    if sbom.is_file() and not sbom.is_symlink():
        destination = safe_join(root, "share/doc/qemu/homebrew-sbom.spdx.json")
        copy_regular(sbom, destination, allowed_roots=[qemu_root], mode=0o644)
        sbom_relative = "qemu/share/doc/qemu/homebrew-sbom.spdx.json"

    dependency_records, dependency_files, dependency_inventory = (
        copy_mac_dependency_notices(root, dependency_nodes, brew, brew_root)
    )
    license_relative.extend(dependency_files)

    notice_relative = "qemu/share/doc/qemu/SOURCE.txt"
    lines = [
        "QEMU binary staging source notice",
        "",
        "Package manager: Homebrew",
        "Package: qemu",
        f"Installed package version: {package_version}",
        f"QEMU binary version: {version}",
        f"Upstream: {UPSTREAM_URL}",
        f"Source repository: {SOURCE_URL}",
        "Formula information: https://formulae.brew.sh/formula/qemu",
    ]
    if sbom_relative:
        lines.append(f"Package SBOM: {PurePosixPath(sbom_relative).name}")
    lines.append(
        "Bundled Homebrew dependency inventory: "
        + PurePosixPath(dependency_inventory).relative_to("qemu/share/doc/qemu").as_posix()
    )
    lines.extend([
        "",
        "QEMU and its bundled firmware contain works under GPL-2.0-only,",
        "GPL-2.0-or-later, LGPL-2.1-only, BSD, MIT, and other compatible terms.",
        "The accompanying QEMU LICENSE, COPYING, and COPYING.LIB files state the",
        "applicable terms; individual bundled works retain their own notices.",
        "",
    ])
    write_text(root, "share/doc/qemu/SOURCE.txt", "\n".join(lines))
    return license_relative, notice_relative, dependency_records, dependency_inventory


def stage_macos(root, target):
    brew = shutil.which("brew")
    if not brew:
        raise StageError("PATH 中找不到 brew；请先安装 Homebrew QEMU")
    prefix_output = run_command([brew, "--prefix", "qemu"], timeout=30).stdout.strip()
    brew_root_output = run_command([brew, "--prefix"], timeout=30).stdout.strip()
    if (not prefix_output or not brew_root_output or
            "\n" in prefix_output or "\n" in brew_root_output):
        raise StageError("brew --prefix 返回了无效路径")
    supplied_prefix = Path(prefix_output)
    supplied_brew_root = Path(brew_root_output)
    if not supplied_prefix.is_absolute() or not supplied_brew_root.is_absolute():
        raise StageError("brew --prefix 必须返回绝对路径")
    try:
        qemu_root = supplied_prefix.resolve(strict=True)
        brew_root = supplied_brew_root.resolve(strict=True)
    except OSError as exc:
        raise StageError(f"Homebrew QEMU 前缀不存在: {supplied_prefix}") from exc
    if not qemu_root.is_dir() or not is_within(qemu_root, brew_root):
        raise StageError(f"Homebrew QEMU 前缀越出 Homebrew 根目录: {qemu_root}")

    version_output = run_command([brew, "list", "--versions", "qemu"], timeout=30).stdout
    version_parts = version_output.split()
    if len(version_parts) < 2 or version_parts[0] != "qemu":
        raise StageError("无法解析 Homebrew qemu 已安装版本")
    package_version = version_parts[-1]

    system_source = package_source(
        qemu_root / "bin/qemu-system-x86_64",
        [qemu_root],
        label="qemu-system-x86_64",
    )
    image_source = package_source(
        qemu_root / "bin/qemu-img",
        [qemu_root],
        label="qemu-img",
    )
    validate_binary_architecture(system_source, target)
    validate_binary_architecture(image_source, target)
    version = source_qemu_version(system_source, image_source)

    system_destination = safe_join(root, "bin/qemu-system-x86_64")
    image_destination = safe_join(root, "bin/qemu-img")
    copy_regular(system_source, system_destination, allowed_roots=[qemu_root], mode=0o755)
    copy_regular(image_source, image_destination, allowed_roots=[qemu_root], mode=0o755)

    share_source = qemu_root / "share/qemu"
    share_records = copy_tree(
        share_source,
        safe_join(root, "share/qemu"),
        allowed_roots=[qemu_root],
        selector=mac_firmware_selected,
    )
    if not any(record.relative == "bios-256k.bin" for record in share_records):
        raise StageError("Homebrew QEMU 固件缺少 bios-256k.bin")

    initial_nodes = [
        MachNode(system_source, system_destination, system_source),
        MachNode(image_source, image_destination, system_source),
    ]
    plugin_source = qemu_root / "lib/qemu"
    if plugin_source.exists():
        plugin_root = plugin_source.resolve(strict=True)
        if not plugin_root.is_dir() or not is_within(plugin_root, qemu_root):
            raise StageError(f"Homebrew QEMU plugin 目录无效: {plugin_source}")
        plugin_records = copy_tree(
            plugin_root,
            safe_join(root, "lib/qemu"),
            allowed_roots=[qemu_root],
        )
        for record in plugin_records:
            if is_macho(record.source):
                validate_binary_architecture(record.source, target)
                initial_nodes.append(MachNode(
                    record.source,
                    record.destination,
                    system_source,
                ))

    nodes, rewrites = collect_mac_dependencies(root, initial_nodes, brew_root)
    for node in nodes:
        validate_binary_architecture(node.source, target)
    rewrite_mac_nodes(root, nodes, rewrites)

    license_files, notice, dependencies, dependency_inventory = copy_mac_notices(
        root,
        qemu_root,
        version,
        package_version,
        nodes[len(initial_nodes):],
        brew,
        brew_root,
    )
    source = {
        "type": "system-package",
        "manager": "homebrew",
        "package": "qemu",
        "packageVersion": package_version,
        "upstream": UPSTREAM_URL,
        "sourceCode": SOURCE_URL,
        "notice": notice,
        "dependencyNotice": dependency_inventory,
        "dependencies": dependencies,
        "firmware": "x86_64",
    }
    license_data = {
        "expression": "NOASSERTION",
        "files": license_files,
        "sourceNotice": notice,
    }
    return BuildResult(version, source, license_data)


def dpkg_owner(path):
    candidates = []

    def add_candidate(candidate):
        candidate = Path(candidate)
        if candidate not in candidates:
            candidates.append(candidate)

    add_candidate(path)
    with contextlib.suppress(OSError):
        add_candidate(Path(path).resolve(strict=True))
    aliases = (
        (Path("/usr/lib"), Path("/lib")),
        (Path("/usr/lib64"), Path("/lib64")),
        (Path("/usr/bin"), Path("/bin")),
        (Path("/usr/sbin"), Path("/sbin")),
    )
    for candidate in list(candidates):
        for installed, merged in aliases:
            for source, destination in ((installed, merged), (merged, installed)):
                try:
                    relative = candidate.relative_to(source)
                except ValueError:
                    continue
                add_candidate(destination / relative)
    for candidate in candidates:
        result = run_command(
            ["dpkg-query", "-S", candidate], timeout=30, check=False
        )
        if result.returncode != 0:
            continue
        for line in result.stdout.splitlines():
            match = re.match(r"^(.+?):\s+(.+)$", line)
            if match and Path(match.group(2)).name == Path(candidate).name:
                return match.group(1)
    return ""


def dpkg_package_files(package):
    result = run_command(
        ["dpkg-query", "-L", package], timeout=30, check=False
    )
    if result.returncode != 0:
        return []
    return [Path(line.strip()) for line in result.stdout.splitlines() if line.strip()]


def dpkg_package_version(package):
    result = run_command(
        ["dpkg-query", "-W", "-f=${Version}", package],
        timeout=30,
        check=False,
    )
    version = result.stdout.strip()
    if result.returncode != 0 or not version:
        raise StageError(f"无法读取 dpkg 包版本: {package}")
    return version


def locate_linux_binary(name, packages):
    candidates = []
    located = shutil.which(name)
    if located:
        candidates.append(Path(located))
    for package in packages:
        for path in dpkg_package_files(package):
            if path.name == name and path.is_file() and path not in candidates:
                candidates.append(path)
    if not candidates:
        raise StageError(f"PATH/dpkg 中找不到 {name}")

    rejected = []
    for candidate in candidates:
        try:
            resolved = package_source(
                candidate,
                [Path("/usr"), Path("/lib")],
                allow_alias=True,
                label=name,
            )
        except StageError as exc:
            rejected.append(str(exc))
            continue
        owner = dpkg_owner(candidate) or dpkg_owner(resolved)
        if owner:
            return resolved, owner
        rejected.append(f"{candidate} 不属于 dpkg 包")
    raise StageError(
        f"PATH/dpkg 中没有可用的 {name}: " + "; ".join(rejected)
    )


def locate_linux_share():
    supplied = Path("/usr/share/qemu")
    try:
        resolved = supplied.resolve(strict=True)
    except OSError:
        resolved = None
    if resolved is not None and resolved.is_dir():
        return resolved
    for package in ("qemu-system-data", "qemu-system-common", "qemu-system-x86"):
        for path in dpkg_package_files(package):
            marker = "/share/qemu/"
            if marker not in path.as_posix():
                continue
            prefix = path.as_posix().split(marker, 1)[0]
            candidate_root = Path(prefix + "/share/qemu")
            try:
                candidate_root = candidate_root.resolve(strict=True)
            except OSError:
                continue
            if candidate_root.is_dir():
                return candidate_root
    raise StageError("dpkg 中找不到 /usr/share/qemu")


def ensure_linux_bios(root, packages):
    destination = safe_join(root, "share/qemu/bios-256k.bin")
    if destination.is_file() and not destination.is_symlink():
        owner = dpkg_owner(destination)
        if owner:
            packages.add(owner)
        return
    candidates = [Path("/usr/share/seabios/bios-256k.bin")]
    for package in ("seabios", "qemu-system-data", "qemu-system-common"):
        for path in dpkg_package_files(package):
            if path.name == "bios-256k.bin" and path not in candidates:
                candidates.append(path)
    for candidate in candidates:
        try:
            source = package_source(
                candidate,
                [Path("/usr/share")],
                allow_alias=True,
                label="x86 BIOS",
            )
        except StageError:
            continue
        copy_regular(
            source,
            destination,
            allowed_roots=[Path("/usr/share")],
            mode=0o644,
            allow_alias=True,
        )
        owner = dpkg_owner(candidate) or dpkg_owner(source)
        if owner:
            packages.add(owner)
        return
    raise StageError("dpkg 包中找不到必需的 bios-256k.bin")


def is_glibc_core(name):
    base = Path(name).name
    return base in {"linux-vdso.so.1", "linux-gate.so.1"} or base.startswith(
        GLIBC_CORE_PREFIXES
    )


def ldd_dependencies(path, *, env=None):
    result = run_command(["ldd", path], env=env, timeout=60, check=False)
    output = "\n".join(
        part.strip() for part in (result.stdout, result.stderr) if part.strip()
    )
    if result.returncode != 0:
        raise StageError(f"ldd 失败: {path}\n{output}")
    dependencies = []
    for raw_line in output.splitlines():
        line = raw_line.strip()
        if not line or "linux-vdso.so" in line or "linux-gate.so" in line:
            continue
        if "not found" in line:
            raise StageError(f"ldd 依赖缺失: {path}: {line}")
        match = re.match(r"^(\S+)\s+=>\s+(/\S+)\s+\(", line)
        if match:
            dependencies.append((match.group(1), Path(match.group(2))))
            continue
        match = re.match(r"^(/\S+)\s+\(", line)
        if match:
            dependencies.append((Path(match.group(1)).name, Path(match.group(1))))
    return dependencies


def collect_linux_dependencies(root, initial_nodes, allowed_roots):
    nodes = list(initial_nodes)
    queued_sources = {node.source for node in nodes}
    destination_sources = {node.destination: node.source for node in nodes}
    index = 0
    while index < len(nodes):
        node = nodes[index]
        index += 1
        for needed, dependency_path in ldd_dependencies(node.source):
            if is_glibc_core(needed):
                continue
            dependency_source = package_source(
                dependency_path,
                allowed_roots,
                allow_alias=True,
                label=f"Linux 依赖 {needed}",
            )
            name = Path(needed).name
            if name in ("", ".", "..") or "/" in name:
                raise StageError(f"Linux 依赖 SONAME 非法: {needed}")
            destination = safe_join(root, f"lib/{name}")
            if destination.exists():
                other_source = destination_sources.get(destination)
                if (other_source is None or
                        hash_file(other_source) != hash_file(dependency_source)):
                    raise StageError(f"Linux 依赖 basename 冲突: {name}")
            else:
                copy_regular(
                    dependency_source,
                    destination,
                    allowed_roots=allowed_roots,
                    mode=0o644,
                    allow_alias=True,
                )
                destination_sources[destination] = dependency_source
            if dependency_source not in queued_sources:
                queued_sources.add(dependency_source)
                nodes.append(MachNode(
                    dependency_source, destination, node.executable_source
                ))
    return nodes


def linux_wrapper(name):
    return f"""#!/bin/sh
set -eu
case $0 in
  */*) script_path=$0 ;;
  *) script_path=$(command -v "$0") ;;
esac
script_dir=$(CDPATH='' cd -- "$(dirname -- "$script_path")" && pwd -P)
root_dir=$(CDPATH='' cd -- "$script_dir/.." && pwd -P)
if [ -n "${{LD_LIBRARY_PATH-}}" ]; then
  LD_LIBRARY_PATH="$root_dir/lib:$LD_LIBRARY_PATH"
else
  LD_LIBRARY_PATH="$root_dir/lib"
fi
QEMU_MODULE_DIR="$root_dir/lib/qemu"
export LD_LIBRARY_PATH QEMU_MODULE_DIR
exec "$script_dir/{name}.real" "$@"
"""


def copy_linux_notices(root, packages):
    license_files = []
    for package in sorted(packages):
        package_name = package.split(":", 1)[0]
        source = Path("/usr/share/doc") / package_name / "copyright"
        if not source.is_file():
            raise StageError(f"dpkg 包缺少 copyright notice: {package}")
        destination = safe_join(root, f"share/doc/qemu/{package_name}-copyright")
        copy_regular(
            source,
            destination,
            allowed_roots=[Path("/usr/share/doc")],
            mode=0o644,
            allow_alias=True,
        )
        license_files.append(f"qemu/share/doc/qemu/{package_name}-copyright")
    for name in ("GPL-2", "LGPL-2.1"):
        source = Path("/usr/share/common-licenses") / name
        if not source.is_file():
            continue
        destination = safe_join(root, f"share/doc/qemu/{name}")
        copy_regular(
            source,
            destination,
            allowed_roots=[Path("/usr/share/common-licenses")],
            mode=0o644,
        )
        license_files.append(f"qemu/share/doc/qemu/{name}")
    if not license_files:
        raise StageError("dpkg 包中找不到 QEMU copyright/license notice")

    notice = "qemu/share/doc/qemu/SOURCE.txt"
    package_lines = [
        f"- {package}: {dpkg_package_version(package)}"
        for package in sorted(packages)
    ]
    write_text(root, "share/doc/qemu/SOURCE.txt", "\n".join([
        "QEMU binary staging source notice",
        "",
        "Package manager: dpkg",
        "Installed packages:",
        *package_lines,
        f"Upstream: {UPSTREAM_URL}",
        f"Source repository: {SOURCE_URL}",
        "Debian source package: https://tracker.debian.org/pkg/qemu",
        "Ubuntu source package: https://launchpad.net/ubuntu/+source/qemu",
        "",
        "QEMU and its bundled firmware contain works under GPL-2.0-only,",
        "GPL-2.0-or-later, LGPL-2.1-only, BSD, MIT, and other compatible terms.",
        "The accompanying package copyright and common license files state the",
        "applicable terms; individual bundled works retain their own notices.",
        "",
    ]))
    return license_files, notice


def linux_library_roots():
    return [
        path for path in (Path("/usr/lib"), Path("/usr/lib64"))
        if path.is_dir()
    ]


def linux_plugin_directories():
    candidates = [Path("/usr/lib/qemu"), Path("/usr/lib64/qemu")]
    multiarch = sysconfig.get_config_var("MULTIARCH")
    if multiarch:
        candidates.insert(0, Path("/usr/lib") / multiarch / "qemu")
    result = []
    seen = set()
    trusted_roots = linux_library_roots()
    for candidate in candidates:
        if not candidate.is_dir():
            continue
        try:
            resolved = candidate.resolve(strict=True)
        except OSError:
            continue
        if resolved in seen:
            continue
        if not any(is_within(resolved, root.resolve(strict=True))
                   for root in trusted_roots):
            continue
        seen.add(resolved)
        result.append(resolved)
    return result


def stage_linux(root, target):
    if not shutil.which("dpkg-query") or not shutil.which("ldd"):
        raise StageError("Linux 组装需要 dpkg-query 与 ldd")
    system_source, system_package = locate_linux_binary(
        "qemu-system-x86_64", ("qemu-system-x86", "qemu-system-x86-hwe")
    )
    image_source, image_package = locate_linux_binary(
        "qemu-img", ("qemu-utils",)
    )
    validate_binary_architecture(system_source, target)
    validate_binary_architecture(image_source, target)
    version = source_qemu_version(system_source, image_source)

    system_real = safe_join(root, "bin/qemu-system-x86_64.real")
    image_real = safe_join(root, "bin/qemu-img.real")
    copy_regular(system_source, system_real, allowed_roots=[Path("/usr")], mode=0o755)
    copy_regular(image_source, image_real, allowed_roots=[Path("/usr")], mode=0o755)

    share_source = locate_linux_share()
    share_allowed = [Path("/usr/share")]
    copy_tree(
        share_source,
        safe_join(root, "share/qemu"),
        allowed_roots=share_allowed,
        dereference=True,
    )

    plugin_nodes = []
    packages = {system_package, image_package}
    ensure_linux_bios(root, packages)
    module_destination = safe_join(root, "lib/qemu")
    module_destination.mkdir(parents=True, exist_ok=True)
    library_roots = linux_library_roots()
    for plugin_source in linux_plugin_directories():
        records = copy_tree(
            plugin_source,
            module_destination,
            allowed_roots=library_roots,
            dereference=True,
        )
        for record in records:
            owner = dpkg_owner(record.source)
            if owner:
                packages.add(owner)
            if is_elf(record.source):
                validate_binary_architecture(record.source, target)
                plugin_nodes.append(MachNode(
                    record.source, record.destination, system_source
                ))

    initial_nodes = [
        MachNode(system_source, system_real, system_source),
        MachNode(image_source, image_real, system_source),
        *plugin_nodes,
    ]
    allowed_dependency_roots = [Path("/usr"), Path("/lib")]
    dependency_nodes = collect_linux_dependencies(
        root, initial_nodes, allowed_dependency_roots
    )
    for node in dependency_nodes[len(initial_nodes):]:
        owner = dpkg_owner(node.source)
        if not owner:
            raise StageError(f"复制的 Linux 依赖不属于 dpkg 包: {node.source}")
        packages.add(owner)

    write_text(root, "bin/qemu-system-x86_64", linux_wrapper("qemu-system-x86_64"), 0o755)
    write_text(root, "bin/qemu-img", linux_wrapper("qemu-img"), 0o755)

    share_owner = dpkg_owner(share_source / "bios-256k.bin")
    if share_owner:
        packages.add(share_owner)
    license_files, notice = copy_linux_notices(root, packages)
    package_records = [
        {"name": package, "version": dpkg_package_version(package)}
        for package in sorted(packages)
    ]
    source = {
        "type": "system-package",
        "manager": "dpkg",
        "packages": package_records,
        "upstream": UPSTREAM_URL,
        "sourceCode": SOURCE_URL,
        "notice": notice,
    }
    license_data = {
        "expression": "NOASSERTION",
        "files": license_files,
        "sourceNotice": notice,
    }
    return BuildResult(version, source, license_data)


def iter_output_files(root, excluded=None):
    root = Path(root).resolve(strict=True)
    excluded = normalize_relative(excluded) if excluded else ""
    records = []

    def walk(directory, parts):
        try:
            entries = sorted(os.scandir(directory), key=lambda item: item.name)
        except OSError as exc:
            raise StageError(f"无法读取输出目录 {directory}: {exc}") from exc
        for entry in entries:
            child_parts = (*parts, entry.name)
            relative = normalize_relative("/".join(child_parts))
            path = Path(entry.path)
            info = entry.stat(follow_symlinks=False)
            if stat.S_ISLNK(info.st_mode):
                raise StageError(f"输出含有符号链接: qemu/{relative}")
            if stat.S_ISDIR(info.st_mode):
                walk(path, child_parts)
                continue
            if not stat.S_ISREG(info.st_mode):
                raise StageError(f"输出含有特殊文件: qemu/{relative}")
            if relative == excluded:
                continue
            records.append(CopyRecord(path, path, relative))

    if root.is_symlink() or not root.is_dir():
        raise StageError(f"输出根目录无效: {root}")
    walk(root, ())
    records.sort(key=lambda item: item.relative)
    return records


def file_manifest(root, excluded=None):
    result = []
    for record in iter_output_files(root, excluded=excluded):
        result.append({
            "path": "qemu/" + record.relative,
            "size": record.destination.stat().st_size,
            "sha256": hash_file(record.destination),
        })
    return result


def metadata_relative(output, metadata):
    try:
        relative = metadata.relative_to(output).as_posix()
    except ValueError:
        return ""
    relative = normalize_relative(relative)
    if relative.split("/", 1)[0] in {"bin", "lib", "share"}:
        raise StageError("output 内的 metadata 不能占用 bin/lib/share")
    return relative


def read_metadata(path):
    path = Path(path)
    if path.is_symlink() or not path.is_file():
        raise StageError(f"metadata 不是 regular file: {path}")
    try:
        with path.open("r", encoding="utf-8") as stream:
            value = json.load(stream)
    except (OSError, ValueError, TypeError) as exc:
        raise StageError(f"metadata JSON 无法解析: {path}: {exc}") from exc
    if not isinstance(value, dict):
        raise StageError("metadata 顶层必须是对象")
    return value


def validate_metadata(root, metadata, target, excluded=None):
    required_keys = {
        "schema", "platform", "guest", "version", "files", "source", "license"
    }
    missing = required_keys - set(metadata)
    if missing:
        raise StageError("metadata 缺少字段: " + ", ".join(sorted(missing)))
    if metadata.get("schema") != 1:
        raise StageError(f"metadata schema 必须为 1: {metadata.get('schema')!r}")
    if metadata.get("platform") != target.name:
        raise StageError(
            f"metadata platform 不符: {metadata.get('platform')!r} != {target.name}"
        )
    if metadata.get("guest") != GUEST_ARCH:
        raise StageError(f"metadata guest 必须为 {GUEST_ARCH}")
    version = metadata.get("version")
    if not isinstance(version, str) or not re.fullmatch(
            r"[0-9][0-9A-Za-z.+-]*", version):
        raise StageError(f"metadata version 非法: {version!r}")
    if not isinstance(metadata.get("source"), dict):
        raise StageError("metadata source 必须是对象")
    if not isinstance(metadata.get("license"), dict):
        raise StageError("metadata license 必须是对象")
    files = metadata.get("files")
    if not isinstance(files, list) or not files:
        raise StageError("metadata files 必须是非空数组")

    expected = {}
    previous = ""
    for item in files:
        if not isinstance(item, dict):
            raise StageError("metadata files 含有非对象节点")
        path = item.get("path")
        path = normalize_relative(path)
        if not path.startswith("qemu/") or path == "qemu":
            raise StageError(f"metadata 文件路径必须位于 qemu/: {path}")
        if path <= previous:
            raise StageError("metadata files 必须按 path 唯一升序排列")
        previous = path
        size = item.get("size")
        digest = item.get("sha256")
        if not isinstance(size, int) or isinstance(size, bool) or size < 0:
            raise StageError(f"metadata size 非法: {path}")
        if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
            raise StageError(f"metadata sha256 非法: {path}")
        expected[path] = (size, digest)

    actual_records = file_manifest(root, excluded=excluded)
    actual = {
        item["path"]: (item["size"], item["sha256"])
        for item in actual_records
    }
    if actual != expected:
        missing_paths = sorted(set(expected) - set(actual))
        extra_paths = sorted(set(actual) - set(expected))
        changed_paths = sorted(
            path for path in set(actual) & set(expected)
            if actual[path] != expected[path]
        )
        raise StageError(
            "metadata 文件清单不符: "
            f"missing={missing_paths}, extra={extra_paths}, changed={changed_paths}"
        )

    required_files = {
        "qemu/bin/qemu-system-x86_64",
        "qemu/bin/qemu-img",
        "qemu/share/qemu/bios-256k.bin",
    }
    if not required_files.issubset(actual):
        raise StageError(
            "输出缺少必需文件: " + ", ".join(sorted(required_files - set(actual)))
        )
    for executable in (
        Path(root) / "bin/qemu-system-x86_64",
        Path(root) / "bin/qemu-img",
    ):
        if not executable.stat().st_mode & stat.S_IXUSR:
            raise StageError(f"输出不可执行: {executable}")

    source_notice = metadata["source"].get("notice")
    if not isinstance(source_notice, str) or source_notice not in actual:
        raise StageError("metadata source.notice 未列入 files")
    license_data = metadata["license"]
    if license_data.get("expression") != "NOASSERTION":
        raise StageError("混合许可 QEMU component 的 license.expression 必须为 NOASSERTION")
    if license_data.get("sourceNotice") != source_notice:
        raise StageError("metadata license.sourceNotice 与 source.notice 不一致")
    license_files = license_data.get("files")
    if not isinstance(license_files, list) or not license_files:
        raise StageError("metadata license.files 必须是非空数组")
    if any(path not in actual for path in license_files):
        raise StageError("metadata license.files 含未列入 files 的路径")

    source_data = metadata["source"]
    if source_data.get("manager") == "homebrew":
        dependency_notice = source_data.get("dependencyNotice")
        if dependency_notice not in actual or dependency_notice not in license_files:
            raise StageError("metadata source.dependencyNotice 未列入 files/license.files")
        dependencies = source_data.get("dependencies")
        if not isinstance(dependencies, list):
            raise StageError("metadata source.dependencies 必须是数组")
        previous_dependency = None
        for dependency in dependencies:
            if not isinstance(dependency, dict):
                raise StageError("metadata source.dependencies 含有非对象节点")
            identity = (dependency.get("name"), dependency.get("version"))
            if any(not isinstance(value, str) or not value for value in identity):
                raise StageError("Homebrew 依赖 name/version 非法")
            if previous_dependency is not None and identity <= previous_dependency:
                raise StageError("Homebrew 依赖必须按 name/version 唯一升序排列")
            previous_dependency = identity
            if dependency.get("license") is None or not isinstance(
                    dependency.get("license"), str):
                raise StageError("Homebrew 依赖 license 必须是字符串")
            for key in ("sourceURL", "formulaURL"):
                value = dependency.get(key)
                if not isinstance(value, str) or not value.startswith(("https://", "http://")):
                    raise StageError(f"Homebrew 依赖 {key} 非法")
            notice_files = dependency.get("noticeFiles")
            if (not isinstance(notice_files, list) or
                    any(not isinstance(path, str) for path in notice_files)):
                raise StageError("Homebrew 依赖 noticeFiles 必须是路径数组")
            if len(notice_files) != len(set(notice_files)):
                raise StageError("Homebrew 依赖 noticeFiles 必须是唯一数组")
            if any(path not in actual or path not in license_files for path in notice_files):
                raise StageError("Homebrew 依赖 noticeFiles 未列入 files/license.files")
    return version


def verify_macos_tree(root, target):
    root = Path(root).resolve(strict=True)
    mach_files = []
    for record in iter_output_files(root):
        if PurePosixPath(record.relative).parts[0] not in {"bin", "lib"}:
            continue
        path = record.destination
        if is_macho(path):
            validate_binary_architecture(path, target)
            mach_files.append(path)
    required = {
        root / "bin/qemu-system-x86_64",
        root / "bin/qemu-img",
    }
    if not required.issubset(mach_files):
        raise StageError("macOS 输出程序不是 Mach-O")
    for path in mach_files:
        for dependency in mach_dependencies(path):
            if system_mach_dependency(dependency):
                continue
            if not dependency.startswith("@loader_path/"):
                raise StageError(
                    f"Mach-O 依赖未改为 @loader_path: {path}: {dependency}"
                )
            relative = dependency[len("@loader_path/"):]
            candidate = Path(os.path.abspath(path.parent / relative))
            if not is_within(candidate, root):
                raise StageError(f"Mach-O 依赖路径越界: {path}: {dependency}")
            if candidate.is_symlink() or not candidate.is_file():
                raise StageError(f"Mach-O 依赖不存在: {path}: {dependency}")


def linux_verify_environment(root):
    environment = os.environ.copy()
    library = str(Path(root).resolve(strict=True) / "lib")
    current = environment.get("LD_LIBRARY_PATH", "")
    environment["LD_LIBRARY_PATH"] = library + ((":" + current) if current else "")
    environment["QEMU_MODULE_DIR"] = str(Path(root).resolve(strict=True) / "lib/qemu")
    environment["LC_ALL"] = "C"
    return environment


def verify_linux_tree(root, target):
    root = Path(root).resolve(strict=True)
    environment = linux_verify_environment(root)
    elf_files = []
    for record in iter_output_files(root):
        if PurePosixPath(record.relative).parts[0] not in {"bin", "lib"}:
            continue
        path = record.destination
        if is_elf(path):
            validate_binary_architecture(path, target)
            elf_files.append(path)
    for name in ("qemu-system-x86_64.real", "qemu-img.real"):
        if root / "bin" / name not in elf_files:
            raise StageError(f"Linux 输出缺少 ELF {name}")
    for path in elf_files:
        for needed, dependency in ldd_dependencies(path, env=environment):
            if is_glibc_core(needed):
                continue
            resolved = dependency.resolve(strict=True)
            if not is_within(resolved, root):
                raise StageError(
                    f"Linux 依赖未从 qemu/lib 加载: {path}: {needed} -> {resolved}"
                )


def smoke_versions(root, expected_version, platform_name):
    root = Path(root).resolve(strict=True)
    environment = os.environ.copy()
    environment["LC_ALL"] = "C"
    if platform_name.startswith("linux-"):
        environment = linux_verify_environment(root)
    system_output = run_command(
        [root / "bin/qemu-system-x86_64", "--version"],
        env=environment,
        timeout=30,
    ).stdout
    image_output = run_command(
        [root / "bin/qemu-img", "--version"],
        env=environment,
        timeout=30,
    ).stdout
    system_version = parse_qemu_version(system_output)
    image_version = parse_qemu_version(image_output, image=True)
    if system_version != expected_version or image_version != expected_version:
        raise StageError(
            "QEMU --version 冒烟版本不符: "
            f"metadata={expected_version}, system={system_version}, img={image_version}"
        )
    return system_output.splitlines()[0], image_output.splitlines()[0]


def verify_bundle(root, metadata, target, *, excluded=None, smoke=True):
    version = validate_metadata(root, metadata, target, excluded=excluded)
    if target.os_name == "darwin":
        verify_macos_tree(root, target)
    else:
        verify_linux_tree(root, target)
    if smoke:
        smoke_versions(root, version, target.name)
    return version


def json_bytes(value):
    return (json.dumps(
        value,
        ensure_ascii=False,
        indent=2,
        sort_keys=True,
        allow_nan=False,
    ) + "\n").encode("utf-8")


def write_json_file(path, value, *, exclusive=False):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.is_symlink():
        raise StageError(f"JSON 目标不能是符号链接: {path}")
    mode = "xb" if exclusive else "wb"
    with path.open(mode) as stream:
        stream.write(json_bytes(value))
        stream.flush()
        os.fsync(stream.fileno())
    os.chmod(path, 0o644)


def atomic_json_temporary(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    descriptor, temporary = tempfile.mkstemp(
        prefix=f".{path.name}.", suffix=".tmp", dir=path.parent
    )
    temporary = Path(temporary)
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


def remove_path(path):
    path = Path(path)
    if path.is_symlink() or path.is_file():
        path.unlink(missing_ok=True)
    elif path.is_dir():
        shutil.rmtree(path)


def fsync_directory(path):
    with contextlib.suppress(OSError):
        descriptor = os.open(path, os.O_RDONLY)
        try:
            os.fsync(descriptor)
        finally:
            os.close(descriptor)


def backup_name(target):
    return target.parent / f".{target.name}.backup-{secrets.token_hex(8)}"


def commit_outputs(staging, output, metadata_value, metadata, metadata_inside):
    output = Path(output)
    metadata = Path(metadata)
    metadata_temporary = None
    if not metadata_inside:
        metadata_temporary = atomic_json_temporary(metadata, metadata_value)

    targets = [(output, staging)]
    if metadata_temporary is not None:
        targets.append((metadata, metadata_temporary))
    backups = {}
    moved = []
    try:
        for target, _source in targets:
            if target.exists() or target.is_symlink():
                if target.is_symlink():
                    raise StageError(f"提交目标不能是符号链接: {target}")
                backup = backup_name(target)
                os.replace(target, backup)
                backups[target] = backup
        for target, source in targets:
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
        if metadata_temporary is not None:
            with contextlib.suppress(OSError):
                metadata_temporary.unlink()
        raise
    return backups


def rollback_outputs(output, metadata, metadata_inside, backups):
    with contextlib.suppress(OSError):
        remove_path(output)
    if not metadata_inside:
        with contextlib.suppress(OSError):
            remove_path(metadata)
    for target, backup in reversed(list(backups.items())):
        if backup.exists() or backup.is_symlink():
            os.replace(backup, target)
    fsync_directory(Path(output).parent)


def discard_backups(backups):
    for backup in backups.values():
        with contextlib.suppress(OSError):
            remove_path(backup)


def build_metadata(target, result, files):
    return {
        "schema": 1,
        "platform": target.name,
        "guest": GUEST_ARCH,
        "version": result.version,
        "files": files,
        "source": result.source,
        "license": result.license,
    }


def stage(target, output, metadata_path):
    validate_target(target)
    metadata_inside_relative = metadata_relative(output, metadata_path)
    metadata_inside = bool(metadata_inside_relative)
    if output.exists():
        iter_output_files(output)
    staging = Path(tempfile.mkdtemp(
        prefix=f".{output.name}.stage-", dir=output.parent
    ))
    backups = {}
    committed = False
    try:
        if target.os_name == "darwin":
            result = stage_macos(staging, target)
        else:
            result = stage_linux(staging, target)
        excluded = metadata_inside_relative or None
        files = file_manifest(staging, excluded=excluded)
        metadata_value = build_metadata(target, result, files)
        if metadata_inside:
            write_json_file(
                safe_join(staging, metadata_inside_relative),
                metadata_value,
                exclusive=True,
            )
        version = verify_bundle(
            staging,
            metadata_value,
            target,
            excluded=excluded,
            smoke=True,
        )
        backups = commit_outputs(
            staging,
            output,
            metadata_value,
            metadata_path,
            metadata_inside,
        )
        committed = True
        final_metadata = read_metadata(metadata_path)
        final_excluded = metadata_relative(output, metadata_path) or None
        verify_bundle(
            output,
            final_metadata,
            target,
            excluded=final_excluded,
            smoke=True,
        )
        discard_backups(backups)
        backups = {}
        count = len(final_metadata["files"])
        total = sum(item["size"] for item in final_metadata["files"])
        print(
            f"{output}: platform={target.name}, guest={GUEST_ARCH}, "
            f"version={version}, files={count}, bytes={total}"
        )
        print(f"{metadata_path}: sha256={hash_file(metadata_path)}")
    except BaseException:
        if committed:
            rollback_outputs(output, metadata_path, metadata_inside, backups)
        raise
    finally:
        if staging.exists():
            shutil.rmtree(staging)
        if backups:
            for backup in backups.values():
                if backup.exists():
                    remove_path(backup)


def verify_existing(target, output, metadata_path):
    validate_target(target)
    metadata = read_metadata(metadata_path)
    excluded = metadata_relative(output, metadata_path) or None
    version = verify_bundle(
        output,
        metadata,
        target,
        excluded=excluded,
        smoke=True,
    )
    count = len(metadata["files"])
    print(
        f"verified {output}: platform={target.name}, guest={GUEST_ARCH}, "
        f"version={version}, files={count}"
    )


def parse_arguments(argv=None):
    parser = argparse.ArgumentParser(
        description=(
            "从原生 Homebrew/dpkg QEMU 组装可随 app 分发的 x86_64 客户机 QEMU"
        )
    )
    parser.add_argument(
        "action",
        nargs="?",
        choices=("stage", "verify"),
        default="stage",
        help="stage（默认）或只校验现有输出",
    )
    parser.add_argument(
        "--platform",
        required=True,
        choices=sorted(SUPPORTED_PLATFORMS),
        help="原生目标平台",
    )
    parser.add_argument("--output", required=True, help="输出 qemu/ 目录")
    parser.add_argument("--metadata", required=True, help="输出/校验 JSON metadata")
    parser.add_argument(
        "--verify-only",
        "--verify",
        action="store_true",
        dest="verify_only",
        help="只校验现有 output/metadata，并执行 --version 冒烟",
    )
    return parser, parser.parse_args(argv)


def main(argv=None):
    parser, args = parse_arguments(argv)
    os_name, arch = SUPPORTED_PLATFORMS[args.platform]
    target = Target(args.platform, os_name, arch)
    try:
        if args.action == "verify" or args.verify_only:
            output = existing_output_target(args.output)
            metadata = existing_metadata_target(args.metadata)
            verify_existing(target, output, metadata)
        else:
            output = prepare_output_target(args.output)
            metadata = prepare_metadata_target(args.metadata)
            if metadata == output:
                raise StageError("--metadata 不能等于 --output")
            stage(target, output, metadata)
    except (StageError, OSError, ValueError) as exc:
        parser.exit(1, f"stage-qemu: {exc}\n")


if __name__ == "__main__":
    main()

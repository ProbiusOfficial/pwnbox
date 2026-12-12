#!/usr/bin/env python3
"""Create deterministic macOS app ZIP or Linux desktop tar.gz release assets."""

import argparse
import gzip
import io
import os
import re
import stat
import sys
import tarfile
import zipfile
from pathlib import Path, PurePosixPath

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import artifact_utils as au  # noqa: E402
import paths  # noqa: E402

SUPPORTED = {
    "darwin-amd64": ("zip", "pwnbox.app"),
    "darwin-arm64": ("zip", "pwnbox.app"),
    "linux-amd64": ("tar.gz", "pwnbox-linux-amd64"),
}
BOOT_VERSION_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+-]*")
FULL_QEMU_FILES = (
    "bin/qemu-system-x86_64",
    "bin/qemu-img",
    "share/qemu/bios-256k.bin",
)


def source_epoch():
    raw = os.environ.get("SOURCE_DATE_EPOCH", "").strip()
    if not raw:
        return 0
    try:
        value = int(raw)
    except ValueError:
        raise SystemExit("SOURCE_DATE_EPOCH must be an integer")
    if value < 0:
        raise SystemExit("SOURCE_DATE_EPOCH must not be negative")
    return value


def regular_files(root):
    base = Path(root).resolve()
    result = []
    for path in sorted(base.rglob("*"), key=lambda item: item.relative_to(base).as_posix()):
        relative = path.relative_to(base).as_posix()
        au.normalize_rel(relative)
        if path.is_symlink():
            raise SystemExit("release bundle must not contain symlinks: " + relative)
        if path.is_file():
            result.append((path, relative))
    return result


def _safe_relative(value, label):
    if not isinstance(value, str) or not value or "\\" in value:
        raise SystemExit(f"{label} is not a safe relative path: {value!r}")
    try:
        normalized = au.normalize_rel(value)
    except ValueError as exc:
        raise SystemExit(f"{label} is not a safe relative path: {value!r}: {exc}") from exc
    pure = PurePosixPath(value)
    if (normalized != value or pure.is_absolute() or
            any(part in ("", ".", "..") for part in pure.parts)):
        raise SystemExit(f"{label} is not a canonical relative path: {value!r}")
    return value


def _existing_directory(root, label):
    supplied = Path(root)
    absolute = Path(os.path.abspath(os.fspath(supplied)))
    try:
        info = absolute.lstat()
    except OSError as exc:
        raise SystemExit(f"{label} does not exist: {absolute}") from exc
    if stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode):
        raise SystemExit(f"{label} must be a directory without symlinks: {absolute}")
    return absolute


def _regular_input(path, label):
    supplied = Path(path)
    absolute = Path(os.path.abspath(os.fspath(supplied)))
    try:
        info = absolute.lstat()
    except OSError as exc:
        raise SystemExit(f"{label} does not exist: {absolute}") from exc
    if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
        raise SystemExit(f"{label} must be a regular file without symlinks: {absolute}")
    return absolute, info


def _tree_files(root, label):
    base = _existing_directory(root, label)
    result = []

    def walk(directory, parts):
        try:
            with os.scandir(directory) as scanned:
                entries = sorted(scanned, key=lambda item: item.name)
        except OSError as exc:
            raise SystemExit(f"cannot read {label}: {directory}: {exc}") from exc
        for entry in entries:
            child_parts = (*parts, entry.name)
            relative = _safe_relative("/".join(child_parts), f"{label} path")
            try:
                info = entry.stat(follow_symlinks=False)
            except OSError as exc:
                raise SystemExit(f"cannot inspect {label} entry: {entry.path}: {exc}") from exc
            if stat.S_ISLNK(info.st_mode):
                raise SystemExit(f"{label} must not contain symlinks: {relative}")
            path = Path(entry.path)
            if stat.S_ISDIR(info.st_mode):
                walk(path, child_parts)
            elif stat.S_ISREG(info.st_mode):
                result.append((path, relative, stat.S_IMODE(info.st_mode)))
            else:
                raise SystemExit(f"{label} contains a non-regular file: {relative}")

    walk(base, ())
    result.sort(key=lambda item: item[1])
    return result


def _release_documents():
    result = []
    root = Path(paths.ROOT)
    for name in ("LICENSE", "NOTICE"):
        path, info = _regular_input(root / name, "release document")
        result.append((path, name, stat.S_IMODE(info.st_mode)))
    return result


def _full_layout(platform):
    if platform.startswith("darwin-"):
        arch = platform.rsplit("-", 1)[1]
        macos = "pwnbox.app/Contents/MacOS"
        payload = "pwnbox.app/Contents/Resources/payload"
        return {
            "app": f"{macos}/pwnbox",
            "runtime": f"{macos}/runtime_darwin_{arch}",
            "qemu": f"{payload}/qemu",
            "assets": f"{payload}/assets",
            "required": {"pwnbox.app/Contents/_CodeSignature/CodeResources"},
            "documents": {"LICENSE", "NOTICE"},
        }
    if platform == "linux-amd64":
        return {
            "app": "pwnbox/pwnbox",
            "runtime": "pwnbox/runtime_linux_amd64",
            "qemu": "pwnbox/qemu",
            "assets": "pwnbox/assets",
            "documents": {"pwnbox/LICENSE", "pwnbox/NOTICE", "pwnbox/README.txt"},
        }
    raise SystemExit("unsupported full package platform: " + platform)


def _validate_boot_assets(names, assets_root):
    prefix = assets_root + "/"
    candidates = []
    for name in names:
        if not name.startswith(prefix):
            continue
        relative = name[len(prefix):]
        if relative:
            candidates.append((relative, relative.rsplit("/", 1)[-1]))

    initramfs = []
    kernels = []
    for relative, name in candidates:
        if name.startswith("initramfs-") and name.endswith("-amd64.img"):
            version = name[len("initramfs-"):-len("-amd64.img")]
            if version and BOOT_VERSION_RE.fullmatch(version) is None:
                raise SystemExit("full package has an invalid amd64 initramfs name: " + name)
            initramfs.append((version, relative))
        elif name.startswith("vmlinuz-") and name.endswith("-amd64"):
            version = name[len("vmlinuz-"):-len("-amd64")]
            if version and BOOT_VERSION_RE.fullmatch(version) is None:
                raise SystemExit("full package has an invalid amd64 kernel name: " + name)
            kernels.append((version, relative))

    if len(initramfs) != 1 or len(kernels) != 1:
        raise SystemExit(
            "full package must contain exactly one amd64 initramfs/vmlinuz pair: "
            f"initramfs={len(initramfs)}, vmlinuz={len(kernels)}"
        )
    if initramfs[0][0] != kernels[0][0]:
        raise SystemExit(
            "full package amd64 initramfs/vmlinuz versions do not match: "
            f"{initramfs[0][0]} != {kernels[0][0]}"
        )
    boot_paths = (initramfs[0][1], kernels[0][1])
    if any("/" in name for name in boot_paths):
        raise SystemExit("full package amd64 boot pair must be directly under assets/")
    images = [relative for relative, name in candidates if name.endswith(".oci.tar")]
    if len(images) != 1:
        raise SystemExit(
            f"full package must contain exactly one assets/*.oci.tar: {len(images)}"
        )
    if "/" in images[0]:
        raise SystemExit("full package OCI image must be directly under assets/")


def _validate_full_members(modes, platform):
    layout = _full_layout(platform)
    if platform.startswith("darwin-"):
        legacy_roots = (
            "pwnbox.app/Contents/MacOS/qemu",
            "pwnbox.app/Contents/MacOS/assets",
        )
        legacy = sorted(
            name for name in modes
            if any(name == root or name.startswith(root + "/") for root in legacy_roots)
        )
        if legacy:
            raise SystemExit(
                "macOS full package contains legacy MacOS payload paths: "
                + ", ".join(legacy)
            )

    qemu_required = {
        layout["qemu"] + "/" + relative for relative in FULL_QEMU_FILES
    }
    required = {
        layout["app"], layout["runtime"], *layout["documents"], *qemu_required,
        *layout.get("required", set()),
    }
    missing = required - set(modes)
    if missing:
        raise SystemExit("full package lacks required files: " + ", ".join(sorted(missing)))

    executables = {
        layout["app"],
        layout["runtime"],
        layout["qemu"] + "/bin/qemu-system-x86_64",
        layout["qemu"] + "/bin/qemu-img",
    }
    not_executable = sorted(
        name for name in executables if not modes[name] & stat.S_IXUSR
    )
    if not_executable:
        raise SystemExit(
            "full package files lack Unix owner execute mode: " + ", ".join(not_executable)
        )
    _validate_boot_assets(modes, layout["assets"])


def _mac_full_records(source, platform):
    files = _tree_files(source, "macOS full .app")
    records = [
        (path, "pwnbox.app/" + relative, mode)
        for path, relative, mode in files
    ]
    records.extend(_release_documents())
    modes = {name: mode for _path, name, mode in records}
    if len(modes) != len(records):
        raise SystemExit("macOS full package contains duplicate paths")
    _validate_full_members(modes, platform)
    return records


def _linux_full_records(version, app, runtime, qemu, assets):
    records = []
    for path, name in ((app, "pwnbox/pwnbox"), (runtime, "pwnbox/runtime_linux_amd64")):
        source, info = _regular_input(path, "Linux full package input")
        records.append((source, name, stat.S_IMODE(info.st_mode)))

    qemu_root = _existing_directory(qemu, "Linux full --qemu")
    for path, relative, mode in _tree_files(qemu_root, "Linux full QEMU"):
        records.append((path, "pwnbox/qemu/" + relative, mode))

    assets_output = _existing_directory(assets, "Linux full --assets")
    assets_root = _existing_directory(assets_output / "assets", "Linux full --assets/assets")
    for path, relative, mode in _tree_files(assets_root, "Linux full assets"):
        records.append((path, "pwnbox/assets/" + relative, mode))

    for path, relative, mode in _release_documents():
        records.append((path, "pwnbox/" + relative, mode))

    notes = (
        f"pwnbox {version} linux-amd64 full setup\n\n"
        "Run ./pwnbox after installing WebKitGTK 4.1. QEMU and setup assets are bundled.\n"
    ).encode("utf-8")
    records.append((notes, "pwnbox/README.txt", 0o644))
    records.sort(key=lambda item: item[1])

    names = [name for _source, name, _mode in records]
    if len(names) != len(set(names)):
        raise SystemExit("Linux full package contains duplicate paths")
    modes = {name: mode for _source, name, mode in records}
    _validate_full_members(modes, "linux-amd64")
    return records


def build_app_zip(source, output, variant="slim", platform=""):
    if variant == "full":
        if platform not in ("darwin-amd64", "darwin-arm64"):
            raise SystemExit("macOS full package requires a darwin platform")
        _mac_full_records(source, platform)
    elif variant != "slim":
        raise SystemExit("unsupported package variant: " + str(variant))

    files = regular_files(source)
    if not files:
        raise SystemExit("macOS .app is empty: " + str(source))
    with au.atomic_zipfile(output, zipfile.ZIP_DEFLATED, 6) as archive:
        for path, relative in files:
            mode = stat.S_IMODE(path.stat().st_mode)
            au.write_zip_file(
                archive,
                path,
                "pwnbox.app/" + relative,
                level=6,
                stored=path.suffix.lower() in (
                    ".png", ".icns", ".zst", ".img", ".tar", ".gz", ".xz", ".7z", ".zip"
                ),
                mode=mode,
            )
        for name in ("LICENSE", "NOTICE"):
            path = Path(paths.ROOT) / name
            if not path.is_file():
                raise SystemExit("missing release document: " + name)
            au.write_zip_file(archive, path, name, level=6, mode=0o644)
    return len(files) + 2


def tar_info(name, size, mode, epoch):
    info = tarfile.TarInfo(name)
    info.size = size
    info.mode = mode
    info.mtime = epoch
    info.uid = 0
    info.gid = 0
    info.uname = "root"
    info.gname = "root"
    return info


def _stat_identity(info):
    return (
        info.st_dev,
        info.st_ino,
        info.st_size,
        getattr(info, "st_mtime_ns", int(info.st_mtime * 1e9)),
        getattr(info, "st_ctime_ns", int(info.st_ctime * 1e9)),
    )


def _add_tar_path(archive, path, name, mode, epoch):
    before = path.lstat()
    if stat.S_ISLNK(before.st_mode) or not stat.S_ISREG(before.st_mode):
        raise SystemExit("tar input is not a regular file without symlinks: " + str(path))
    if stat.S_IMODE(before.st_mode) != mode:
        raise SystemExit("tar input mode changed while packaging: " + str(path))
    with path.open("rb") as stream:
        opened = os.fstat(stream.fileno())
        if _stat_identity(before) != _stat_identity(opened):
            raise SystemExit("tar input changed while packaging: " + str(path))
        archive.addfile(tar_info(name, opened.st_size, mode, epoch), stream)
        if _stat_identity(opened) != _stat_identity(os.fstat(stream.fileno())):
            raise SystemExit("tar input changed while packaging: " + str(path))
    if _stat_identity(before) != _stat_identity(path.lstat()):
        raise SystemExit("tar input changed while packaging: " + str(path))


def _write_linux_tar(output, entries, epoch):
    temporary = str(output) + ".tmp"
    Path(temporary).unlink(missing_ok=True)
    try:
        with open(temporary, "wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=epoch) as compressed:
                with tarfile.open(fileobj=compressed, mode="w", format=tarfile.PAX_FORMAT) as archive:
                    for source, name, mode in entries:
                        if isinstance(source, bytes):
                            archive.addfile(
                                tar_info(name, len(source), mode, epoch),
                                io.BytesIO(source),
                            )
                        else:
                            _add_tar_path(archive, Path(source), name, mode, epoch)
        os.replace(temporary, output)
    finally:
        Path(temporary).unlink(missing_ok=True)


def build_linux_tar(output, version, app, runtime, variant="slim", qemu=None, assets=None):
    if variant == "full":
        if qemu is None or not os.fspath(qemu):
            raise SystemExit("Linux full packages require --qemu")
        if assets is None or not os.fspath(assets):
            raise SystemExit("Linux full packages require --assets")
        entries = _linux_full_records(version, app, runtime, qemu, assets)
        _write_linux_tar(output, entries, source_epoch())
        return len(entries)

    if variant != "slim":
        raise SystemExit("unsupported package variant: " + str(variant))
    root = Path(paths.ROOT)
    inputs = [
        (Path(app), "pwnbox", 0o755),
        (Path(runtime), "runtime_linux_amd64", 0o755),
        (root / "LICENSE", "LICENSE", 0o644),
        (root / "NOTICE", "NOTICE", 0o644),
    ]
    for path, _name, _mode in inputs:
        if not path.is_file():
            raise SystemExit("missing Linux package input: " + str(path))
    epoch = source_epoch()
    temporary = str(output) + ".tmp"
    Path(temporary).unlink(missing_ok=True)
    try:
        with open(temporary, "wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=epoch) as compressed:
                with tarfile.open(fileobj=compressed, mode="w", format=tarfile.PAX_FORMAT) as archive:
                    for path, name, mode in inputs:
                        with path.open("rb") as stream:
                            archive.addfile(tar_info("pwnbox/" + name, path.stat().st_size, mode, epoch), stream)
                    notes = (
                        f"pwnbox {version} linux-amd64\n\n"
                        "Run ./pwnbox after installing WebKitGTK 4.1 and QEMU.\n"
                    ).encode("utf-8")
                    archive.addfile(tar_info("pwnbox/README.txt", len(notes), 0o644, epoch),
                                    io.BytesIO(notes))
        os.replace(temporary, output)
    finally:
        Path(temporary).unlink(missing_ok=True)
    return len(inputs) + 1


def _safe_archive_name(name, label):
    if not isinstance(name, str) or not name or name.endswith("/") or "\\" in name:
        raise SystemExit(f"{label} contains an unsafe path: {name!r}")
    try:
        normalized = au.normalize_rel(name)
    except ValueError as exc:
        raise SystemExit(f"{label} contains an unsafe path: {name!r}: {exc}") from exc
    pure = PurePosixPath(name)
    if (normalized != name or pure.is_absolute() or
            any(part in ("", ".", "..") for part in pure.parts)):
        raise SystemExit(f"{label} contains an unsafe path: {name!r}")
    return name


def _verify_full_zip(output, platform):
    with zipfile.ZipFile(output) as archive:
        modes = {}
        for info in archive.infolist():
            name = _safe_archive_name(info.filename, "macOS full package")
            if name in modes:
                raise SystemExit("macOS full package contains duplicate paths: " + name)
            raw_mode = (info.external_attr >> 16) & 0xFFFF
            file_type = stat.S_IFMT(raw_mode)
            if info.is_dir() or file_type not in (0, stat.S_IFREG):
                raise SystemExit("macOS full package contains a non-regular file: " + name)
            if info.flag_bits & 0x1:
                raise SystemExit("macOS full package contains an encrypted file: " + name)
            modes[name] = stat.S_IMODE(raw_mode)
    _validate_full_members(modes, platform)


def _verify_full_tar(output):
    with tarfile.open(output, "r:gz") as archive:
        modes = {}
        for member in archive.getmembers():
            name = _safe_archive_name(member.name, "Linux full package")
            if name in modes:
                raise SystemExit("Linux full package contains duplicate paths: " + name)
            if not member.isfile():
                raise SystemExit("Linux full package contains a non-regular file: " + name)
            modes[name] = stat.S_IMODE(member.mode)
    _validate_full_members(modes, "linux-amd64")


def verify_package(output, platform, variant="slim"):
    if variant not in ("slim", "full"):
        raise SystemExit("unsupported package variant: " + str(variant))
    kind = SUPPORTED[platform][0]
    if variant == "full":
        if kind == "zip":
            _verify_full_zip(output, platform)
        else:
            _verify_full_tar(output)
        return

    if kind == "zip":
        with zipfile.ZipFile(output) as archive:
            infos = {info.filename: info for info in archive.infolist() if not info.is_dir()}
            names = set(infos)
            app_name = "pwnbox.app/Contents/MacOS/pwnbox"
            if app_name not in names:
                raise SystemExit("macOS package lacks the app executable")
            runtimes = [name for name in names
                        if name.startswith("pwnbox.app/Contents/MacOS/runtime_darwin_")]
            if len(runtimes) != 1:
                raise SystemExit("macOS package lacks one exact bundled runtime")
            for name in (app_name, runtimes[0]):
                mode = stat.S_IMODE((infos[name].external_attr >> 16) & 0xFFFF)
                if not mode & stat.S_IXUSR:
                    raise SystemExit("macOS package executable mode is missing: " + name)
            if not {"LICENSE", "NOTICE"}.issubset(names):
                raise SystemExit("macOS package lacks LICENSE/NOTICE")
            if any(PurePosixPath(name).is_absolute() or ".." in PurePosixPath(name).parts
                   for name in names):
                raise SystemExit("macOS package contains an unsafe path")
        return
    with tarfile.open(output, "r:gz") as archive:
        members = {member.name: member for member in archive.getmembers() if member.isfile()}
        names = set(members)
        required = {
            "pwnbox/pwnbox", "pwnbox/runtime_linux_amd64",
            "pwnbox/LICENSE", "pwnbox/NOTICE", "pwnbox/README.txt",
        }
        if names != required:
            raise SystemExit("Linux package file set mismatch: " + repr(sorted(names)))
        for name in ("pwnbox/pwnbox", "pwnbox/runtime_linux_amd64"):
            if not stat.S_IMODE(members[name].mode) & stat.S_IXUSR:
                raise SystemExit("Linux package executable mode is missing: " + name)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--version", required=True)
    parser.add_argument("--platform", required=True, choices=sorted(SUPPORTED))
    parser.add_argument("--variant", choices=("slim", "full"), default="slim")
    parser.add_argument("--input", required=True, help=".app directory or Linux app binary")
    parser.add_argument("--runtime", default="", help="Linux runtime binary")
    parser.add_argument("--qemu", default="", help="Linux full QEMU root containing bin/lib/share")
    parser.add_argument("--assets", default="", help="Linux full materialized output root containing assets/")
    parser.add_argument("--output", default="")
    args = parser.parse_args()
    try:
        au.validate_version(args.version)
    except ValueError as exc:
        parser.error(str(exc))

    kind, _suffix = SUPPORTED[args.platform]
    output = Path(args.output) if args.output else Path(paths.RELEASE) / (
        f"{'pwnbox-full-setup' if args.variant == 'full' else 'pwnbox'}-"
        f"{args.version}-{args.platform}.{kind}"
    )
    output.parent.mkdir(parents=True, exist_ok=True)
    if kind == "zip":
        count = build_app_zip(
            Path(args.input), output, variant=args.variant, platform=args.platform
        )
    else:
        if not args.runtime:
            parser.error("Linux packages require --runtime")
        if args.variant == "full" and not args.qemu:
            parser.error("Linux full packages require --qemu")
        if args.variant == "full" and not args.assets:
            parser.error("Linux full packages require --assets")
        count = build_linux_tar(
            output,
            args.version,
            Path(args.input),
            Path(args.runtime),
            variant=args.variant,
            qemu=Path(args.qemu) if args.qemu else None,
            assets=Path(args.assets) if args.assets else None,
        )
    verify_package(output, args.platform, variant=args.variant)
    print(f"{output}: {count} entries, {output.stat().st_size} bytes, sha256={au.sha256_file(output)}")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Create deterministic macOS app ZIP or Linux desktop tar.gz release assets."""

import argparse
import gzip
import os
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


def build_app_zip(source, output):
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
                stored=path.suffix.lower() in (".png", ".icns", ".zst"),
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


def build_linux_tar(output, version, app, runtime):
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
                        data = path.read_bytes()
                        info = tar_info("pwnbox/" + name, len(data), mode, epoch)
                        archive.addfile(info, __import__("io").BytesIO(data))
                    notes = (
                        f"pwnbox {version} linux-amd64\n\n"
                        "Run ./pwnbox after installing WebKitGTK 4.1 and QEMU.\n"
                    ).encode("utf-8")
                    archive.addfile(tar_info("pwnbox/README.txt", len(notes), 0o644, epoch),
                                    __import__("io").BytesIO(notes))
        os.replace(temporary, output)
    finally:
        Path(temporary).unlink(missing_ok=True)
    return len(inputs) + 1


def verify_package(output, platform):
    kind = SUPPORTED[platform][0]
    if kind == "zip":
        with zipfile.ZipFile(output) as archive:
            names = archive.namelist()
            if "pwnbox.app/Contents/MacOS/pwnbox" not in names:
                raise SystemExit("macOS package lacks the app executable")
            if not any(name.startswith("pwnbox.app/Contents/MacOS/runtime_darwin_")
                       for name in names):
                raise SystemExit("macOS package lacks the bundled runtime")
            if not {"LICENSE", "NOTICE"}.issubset(names):
                raise SystemExit("macOS package lacks LICENSE/NOTICE")
            if any(PurePosixPath(name).is_absolute() or ".." in PurePosixPath(name).parts
                   for name in names):
                raise SystemExit("macOS package contains an unsafe path")
        return
    with tarfile.open(output, "r:gz") as archive:
        names = archive.getnames()
        required = {
            "pwnbox/pwnbox", "pwnbox/runtime_linux_amd64",
            "pwnbox/LICENSE", "pwnbox/NOTICE", "pwnbox/README.txt",
        }
        if set(names) != required:
            raise SystemExit("Linux package file set mismatch: " + repr(names))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--version", required=True)
    parser.add_argument("--platform", required=True, choices=sorted(SUPPORTED))
    parser.add_argument("--input", required=True, help=".app directory or Linux app binary")
    parser.add_argument("--runtime", default="", help="Linux runtime binary")
    parser.add_argument("--output", default="")
    args = parser.parse_args()
    try:
        au.validate_version(args.version)
    except ValueError as exc:
        parser.error(str(exc))

    kind, suffix = SUPPORTED[args.platform]
    output = Path(args.output) if args.output else Path(paths.RELEASE) / (
        f"pwnbox-{args.version}-{args.platform}.{kind}"
    )
    output.parent.mkdir(parents=True, exist_ok=True)
    if kind == "zip":
        count = build_app_zip(Path(args.input), output)
    else:
        if not args.runtime:
            parser.error("Linux packages require --runtime")
        count = build_linux_tar(output, args.version, Path(args.input), Path(args.runtime))
    verify_package(output, args.platform)
    print(f"{output}: {count} entries, {output.stat().st_size} bytes, sha256={au.sha256_file(output)}")


if __name__ == "__main__":
    main()

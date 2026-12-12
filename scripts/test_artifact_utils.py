#!/usr/bin/env python3
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import re
import stat
import sys
import tarfile
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import artifact_utils as au  # noqa: E402
import toolchain  # noqa: E402


def load_script(module_name, filename):
    spec = importlib.util.spec_from_file_location(module_name, os.path.join(SCRIPT_DIR, filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def file_record(path, asset=None):
    return {
        "asset": asset or os.path.basename(path),
        "size": os.path.getsize(path),
        "sha256": au.sha256_file(path),
    }


def full_bundle_record(path, version="1.2.3", archive_format="zip", asset=None):
    return {
        "version": version,
        **file_record(path, asset=asset),
        "format": archive_format,
        "updateMode": "manual",
        "includes": ["app", "runtime", "qemu", "kernel", "image"],
    }


def write_fixture(path, data=b"x", mode=0o644):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    path.chmod(mode)
    return path


def make_qemu_fixture(root):
    root = Path(root)
    write_fixture(root / "bin/qemu-system-x86_64", b"qemu-system", 0o755)
    write_fixture(root / "bin/qemu-img", b"qemu-img", 0o755)
    write_fixture(root / "share/qemu/bios-256k.bin", b"bios", 0o644)
    write_fixture(root / "lib/libfixture.so", b"library", 0o640)
    return root


def make_assets_fixture(root):
    assets = Path(root) / "assets"
    write_fixture(assets / "initramfs-6.12-lts-amd64.img", b"initramfs", 0o644)
    write_fixture(assets / "vmlinuz-6.12-lts-amd64", b"kernel", 0o644)
    write_fixture(assets / "pwnbox-test.oci.tar", b"oci", 0o644)
    return Path(root)


def make_mac_full_fixture(root, arch):
    app = Path(root) / "pwnbox.app"
    macos = app / "Contents/MacOS"
    payload = app / "Contents/Resources/payload"
    write_fixture(macos / "pwnbox", b"app", 0o755)
    write_fixture(macos / ("runtime_darwin_" + arch), b"runtime", 0o755)
    write_fixture(app / "Contents/Info.plist", b"plist", 0o644)
    write_fixture(app / "Contents/_CodeSignature/CodeResources", b"signature", 0o644)
    make_qemu_fixture(payload / "qemu")
    make_assets_fixture(payload)
    return app


def make_linux_full_fixture(root):
    root = Path(root)
    app = write_fixture(root / "pwnbox_linux_amd64", b"app", 0o755)
    runtime = write_fixture(root / "runtime_linux_amd64", b"runtime", 0o755)
    qemu = make_qemu_fixture(root / "qemu-stage")
    assets = make_assets_fixture(root / "materialized")
    return app, runtime, qemu, assets


def make_installer_zip_component(root, component_id, members, platforms):
    path = Path(root) / (component_id + ".zip")
    path.parent.mkdir(parents=True, exist_ok=True)
    with au.atomic_zipfile(path) as archive:
        for name, data in sorted(members.items()):
            au.write_zip_bytes(archive, data, name)
    records = [
        {"path": name, "size": len(data), "sha256": hashlib.sha256(data).hexdigest()}
        for name, data in sorted(members.items())
    ]
    return {
        "id": component_id,
        "version": "1",
        "kind": "zip",
        "asset": path.name,
        "size": path.stat().st_size,
        "sha256": au.sha256_file(path),
        "platforms": platforms,
        "files": records,
    }


def make_installer_manifest_fixture(root):
    root = Path(root)
    stage = root / "stage"
    components_dir = root / "components"
    app_path = write_fixture(stage / "pwnbox.exe", b"windows app", 0o755)
    write_fixture(stage / "LICENSE", b"license")
    write_fixture(stage / "NOTICE", b"notice")
    app = {
        "version": "1.2.3",
        "asset": app_path.name,
        "size": app_path.stat().st_size,
        "sha256": au.sha256_file(app_path),
    }

    runtime = make_installer_zip_component(
        components_dir, "runtime",
        {"runtime_windows_amd64.exe": b"runtime"}, ["windows-amd64"],
    )
    qemu = make_installer_zip_component(
        components_dir, "qemu",
        {"qemu/bin/qemu-system-x86_64": b"qemu"}, ["windows-amd64"],
    )
    kernel = make_installer_zip_component(
        components_dir, "kernel",
        {"initramfs/boot.img": b"kernel"}, ["windows-amd64"],
    )

    image_data = b"windows oci image"
    image_path = write_fixture(
        root / "materialized/windows-image.oci.tar", image_data
    )

    def image_component(source, data, platforms):
        digest = hashlib.sha256(data).hexdigest()
        return {
            "id": "image",
            "version": "1",
            "kind": "file",
            "asset": "pwnbox-test.oci.tar",
            "source": os.fspath(source),
            "size": len(data),
            "sha256": digest,
            "platforms": platforms,
            "files": [{
                "path": "materialized/nested/pwnbox-test.oci.tar",
                "size": len(data),
                "sha256": digest,
            }],
        }

    linux_image_path = write_fixture(
        root / "materialized/linux-image.oci.tar", b"linux oci image"
    )
    linux_image = image_component(
        linux_image_path, b"linux oci image", ["linux-amd64"]
    )
    image = image_component(image_path, image_data, ["windows-amd64"])
    components = [linux_image, runtime, qemu, kernel, image]
    manifest = {
        "schema": 4,
        "generated": "now",
        "app": app,
        "components": components,
        "channels": {
            "windows-amd64": {"app": app, "components": components},
        },
    }
    return manifest, stage, components_dir, image, image_path


def make_installer_fallback_fixture(root, installer):
    root = Path(root)
    for name in installer.PAYLOAD_FILES:
        write_fixture(root / name, (name + " data").encode())
    write_fixture(root / "qemu/bin/qemu-system-x86_64", b"qemu", 0o755)
    for name in installer.ASSET_FILES:
        write_fixture(root / "assets" / name, (name + " data").encode())
    return root


class ArtifactUtilsTests(unittest.TestCase):
    def test_paths_reject_escape_and_symlink(self):
        self.assertEqual(au.normalize_rel(r"qemu\share\./bios.bin"),
                         "qemu/share/bios.bin")
        for value in ("../secret", "/absolute", r"C:\outside", "a/../../b"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                au.normalize_rel(value)

        with tempfile.TemporaryDirectory() as temporary:
            root = os.path.join(temporary, "root")
            outside = os.path.join(temporary, "outside")
            os.makedirs(root)
            os.makedirs(outside)
            try:
                os.symlink(outside, os.path.join(root, "link"))
            except OSError:
                self.skipTest("当前平台不允许创建 symlink")
            with self.assertRaises(ValueError):
                au.safe_join(root, "link/file")

    def test_deterministic_zip_ignores_source_mtime(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = os.path.join(temporary, "source")
            os.makedirs(source)
            for name, data in (("b.txt", b"B"), ("a.txt", b"A")):
                with open(os.path.join(source, name), "wb") as stream:
                    stream.write(data)

            outputs = []
            for timestamp in (1_600_000_000, 1_700_000_000):
                for path in au.iter_files(source):
                    os.utime(path[0], (timestamp, timestamp))
                output = os.path.join(temporary, "out-{}.zip".format(timestamp))
                with au.atomic_zipfile(output, zipfile.ZIP_DEFLATED, 6) as archive:
                    for path, relative in au.iter_files(source):
                        au.write_zip_file(archive, path, relative, level=6)
                outputs.append(output)

            with open(outputs[0], "rb") as left, open(outputs[1], "rb") as right:
                self.assertEqual(left.read(), right.read())
            with zipfile.ZipFile(outputs[0]) as archive:
                self.assertEqual(archive.namelist(), ["a.txt", "b.txt"])
                for info in archive.infolist():
                    self.assertEqual(info.date_time, au.FIXED_ZIP_TIME)
                    raw_mode = info.external_attr >> 16
                    self.assertTrue(stat.S_ISREG(raw_mode))
                    self.assertEqual(stat.S_IMODE(raw_mode), 0o644)

    def test_hash_and_artifact_caches_are_platform_scoped(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = os.path.join(temporary, "input.bin")
            output = os.path.join(temporary, "output.zip")
            cache_path = os.path.join(temporary, "cache.json")
            with open(source, "wb") as stream:
                stream.write(b"same source")
            with open(output, "wb") as stream:
                stream.write(b"generated")

            original = au.sha256_file
            with mock.patch.object(au, "sha256_file", wraps=original) as mocked:
                windows = au.HashCache.load(cache_path, root=temporary,
                                            platform="windows", arch="amd64")
                windows.digest(source)
                windows.save(cache_path)
                linux = au.HashCache.load(cache_path, root=temporary,
                                          platform="linux", arch="amd64")
                linux.digest(source)
                linux.save(cache_path)
                windows_again = au.HashCache.load(cache_path, root=temporary,
                                                  platform="windows", arch="amd64")
                windows_again.digest(source)
                self.assertEqual(mocked.call_count, 2)

            windows_key = au.artifact_key("zip", {"x": 1}, platform="windows", arch="amd64")
            artifact_cache = au.ArtifactCache(cache_path + ".artifacts", root=temporary,
                                              platform="windows", arch="amd64")
            artifact_cache.put("zip", windows_key, output, au.sha256_file(output))
            artifact_cache.save()
            linux_cache = au.ArtifactCache(cache_path + ".artifacts", root=temporary,
                                           platform="linux", arch="amd64")
            self.assertIsNone(linux_cache.get("zip", windows_key, output))

    def test_qemu_share_deduplicates_only_exact_nested_copies(self):
        entries = []
        for index in range(85):
            digest = hashlib.sha256(("dup-{}".format(index)).encode()).hexdigest()
            entries.append({"arc": "qemu/share/file-{}".format(index), "size": index + 1,
                            "sha256": digest})
            entries.append({"arc": "qemu/share/qemu/file-{}".format(index), "size": index + 1,
                            "sha256": digest})
        for index in range(12):
            entries.append({"arc": "qemu/share/root-only-{}".format(index), "size": 1,
                            "sha256": hashlib.sha256(b"root").hexdigest()})
        entries.extend([
            {"arc": "qemu/share/qemu/nested-only", "size": 2,
             "sha256": hashlib.sha256(b"nested").hexdigest()},
            {"arc": "qemu/share/conflict", "size": 3,
             "sha256": hashlib.sha256(b"root").hexdigest()},
            {"arc": "qemu/share/qemu/conflict", "size": 3,
             "sha256": hashlib.sha256(b"nested").hexdigest()},
        ])

        kept, removed = au.deduplicate_qemu_share(entries)
        self.assertEqual(len(removed), 85)
        paths = {item["arc"] for item in kept}
        self.assertEqual(len([path for path in paths if path.startswith("qemu/share/root-only-")]), 12)
        self.assertIn("qemu/share/qemu/nested-only", paths)
        self.assertIn("qemu/share/qemu/conflict", paths)
        self.assertFalse(any(path.startswith("qemu/share/qemu/file-") for path in paths))

    def test_offline_copy_uses_exact_manifest_files(self):
        offline = load_script("make_offline_test", "make-offline.py")
        with tempfile.TemporaryDirectory() as temporary:
            source = os.path.join(temporary, "component.zip")
            output = os.path.join(temporary, "offline.zip")
            listed_data = b"listed"
            with au.atomic_zipfile(source) as archive:
                au.write_zip_bytes(archive, listed_data, "qemu/share/listed")
                au.write_zip_bytes(archive, b"extra", "qemu/share/extra")
            record = {"path": "qemu/share/listed", "size": len(listed_data),
                      "sha256": hashlib.sha256(listed_data).hexdigest()}
            with au.atomic_zipfile(output) as target:
                count, total = offline.add_zip_entries(target, source, records=[record])
            self.assertEqual((count, total), (1, len(listed_data)))
            with zipfile.ZipFile(output) as archive:
                self.assertEqual(archive.namelist(), ["qemu/share/listed"])

    def test_windows_installer_records_full_bundle_in_manifest(self):
        installer = load_script("make_installer_bundle_test", "make-installer.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            components = root / "components"
            release = root / "release"
            app = {"version": "1.2.3", "asset": "pwnbox.exe"}
            manifest = {
                "schema": 4,
                "generated": "now",
                "app": app,
                "components": [],
                "channels": {
                    "windows-amd64": {"app": app, "components": []},
                },
            }
            components.mkdir(parents=True)
            au.atomic_write_json(components / "manifest.json", manifest)
            setup = write_fixture(
                release / "pwnbox-full-setup-1.2.3-win64.exe",
                b"installer",
                0o755,
            )
            with mock.patch.multiple(
                    installer.paths,
                    COMPONENTS=os.fspath(components),
                    RELEASE=os.fspath(release)):
                bundle = installer._record_full_bundle(setup, "1.2.3")

            self.assertEqual(bundle, {
                "version": "1.2.3",
                "asset": setup.name,
                "size": setup.stat().st_size,
                "sha256": au.sha256_file(setup),
                "format": "exe",
                "updateMode": "manual",
                "includes": ["app", "runtime", "qemu", "kernel", "image"],
            })
            loaded = au.load_manifest(components / "manifest.json")
            self.assertEqual(
                loaded["channels"]["windows-amd64"]["bundles"]["full"],
                bundle,
            )
            self.assertEqual(
                (components / "manifest.json").read_bytes(),
                (release / "manifest.json").read_bytes(),
            )

    def test_windows_installer_manifest_includes_exact_image(self):
        installer = load_script("make_installer_image_test", "make-installer.py")
        with tempfile.TemporaryDirectory() as temporary:
            manifest, stage, components, image, image_path = (
                make_installer_manifest_fixture(temporary)
            )
            hasher = au.HashCache.load(
                Path(temporary) / "hashes.json", root=temporary,
                platform="windows", arch="amd64",
            )
            output = Path(temporary) / "payload.zip"
            with mock.patch.multiple(
                    installer, DIST=os.fspath(stage),
                    ASSETS=os.path.join(stage, "assets")), \
                    mock.patch.object(
                        installer.paths, "COMPONENTS", os.fspath(components)), \
                    mock.patch.object(
                        Path, "read_bytes",
                        side_effect=AssertionError("Path.read_bytes must not be used")):
                entries = installer._manifest_entries(manifest, hasher)
                installer.build_payload_zip(entries, output, 6)

            image_arcs = [
                installer._entry_arc(entry) for entry in entries
                if installer._entry_arc(entry) == "assets/pwnbox-test.oci.tar"
            ]
            self.assertEqual(image_arcs, ["assets/pwnbox-test.oci.tar"])
            image_entry = next(
                entry for entry in entries
                if installer._entry_arc(entry) == "assets/pwnbox-test.oci.tar"
            )
            self.assertEqual(len(image_entry), 2)
            self.assertEqual(os.path.abspath(image_entry[0]), os.path.abspath(image_path))
            with zipfile.ZipFile(output) as archive:
                self.assertIn("assets/pwnbox-test.oci.tar", archive.namelist())
                self.assertEqual(
                    archive.read("assets/pwnbox-test.oci.tar"), image_path.read_bytes()
                )
                self.assertNotEqual(
                    archive.read("assets/pwnbox-test.oci.tar"), b"linux oci image"
                )

            image.pop("source")
            fallback_image = write_fixture(
                stage / "assets/pwnbox-test.oci.tar", b"windows oci image"
            )
            with mock.patch.multiple(
                    installer, DIST=os.fspath(stage),
                    ASSETS=os.path.join(stage, "assets")), \
                    mock.patch.object(
                        installer.paths, "COMPONENTS", os.fspath(components)):
                fallback_entries = installer._manifest_entries(manifest, hasher)
            fallback_entry = next(
                entry for entry in fallback_entries
                if installer._entry_arc(entry) == "assets/pwnbox-test.oci.tar"
            )
            self.assertEqual(os.path.abspath(fallback_entry[0]), os.path.abspath(fallback_image))

    def test_windows_installer_image_validation_and_path_safety(self):
        installer = load_script("make_installer_image_errors_test", "make-installer.py")
        with tempfile.TemporaryDirectory() as temporary:
            manifest, stage, components, _image, _image_path = (
                make_installer_manifest_fixture(temporary)
            )

            def image_component(document):
                return au.component_for_target(
                    document, "image", "windows", "amd64"
                )

            with mock.patch.multiple(
                    installer, DIST=os.fspath(stage),
                    ASSETS=os.path.join(stage, "assets")), \
                    mock.patch.object(
                        installer.paths, "COMPONENTS", os.fspath(components)):
                wrong_hash = json.loads(json.dumps(manifest))
                selected = image_component(wrong_hash)
                selected["sha256"] = "0" * 64
                selected["files"][0]["sha256"] = "0" * 64
                with self.assertRaisesRegex(SystemExit, "SHA256"):
                    installer._image_file_entry(wrong_hash)

                missing_hash = json.loads(json.dumps(manifest))
                del image_component(missing_hash)["sha256"]
                with self.assertRaisesRegex(SystemExit, "SHA256"):
                    installer._image_file_entry(missing_hash)

                missing_record_hash = json.loads(json.dumps(manifest))
                del image_component(missing_record_hash)["files"][0]["sha256"]
                with self.assertRaisesRegex(SystemExit, "SHA256"):
                    installer._image_file_entry(missing_record_hash)

                unsafe_path = json.loads(json.dumps(manifest))
                image_component(unsafe_path)["files"][0]["path"] = "../escape.oci.tar"
                with self.assertRaisesRegex(SystemExit, "路径"):
                    installer._image_file_entry(unsafe_path)

                unsafe_asset = json.loads(json.dumps(manifest))
                selected = image_component(unsafe_asset)
                selected.pop("source")
                selected["asset"] = "../escape.oci.tar"
                with self.assertRaisesRegex(SystemExit, "路径"):
                    installer._image_file_entry(unsafe_asset)

                wrong_kind = json.loads(json.dumps(manifest))
                image_component(wrong_kind)["kind"] = "zip"
                with self.assertRaisesRegex(SystemExit, "kind"):
                    installer._image_file_entry(wrong_kind)

                wrong_files = json.loads(json.dumps(manifest))
                image_component(wrong_files)["files"].append(
                    image_component(wrong_files)["files"][0].copy()
                )
                with self.assertRaisesRegex(SystemExit, "恰有一项"):
                    installer._image_file_entry(wrong_files)

                duplicate = json.loads(json.dumps(manifest))
                image_component(duplicate)["files"][0]["path"] = "nested/boot.img"
                with self.assertRaisesRegex(SystemExit, "payload 条目重复"):
                    installer._manifest_entries(duplicate)

    def test_windows_installer_fallback_image_is_optional_but_exact(self):
        installer = load_script("make_installer_fallback_image_test", "make-installer.py")
        with tempfile.TemporaryDirectory() as temporary:
            stage = make_installer_fallback_fixture(temporary, installer)
            with mock.patch.multiple(
                    installer, DIST=os.fspath(stage),
                    ASSETS=os.path.join(stage, "assets")):
                legacy_entries = installer._fallback_entries(None)
                self.assertFalse(any(
                    installer._entry_arc(entry).endswith(".oci.tar")
                    for entry in legacy_entries
                ))

                image = write_fixture(
                    stage / "assets/pwnbox-test.oci.tar", b"oci image"
                )
                image_entries = installer._fallback_entries(None)
                selected = [
                    entry for entry in image_entries
                    if installer._entry_arc(entry) == "assets/pwnbox-test.oci.tar"
                ]
                self.assertEqual(len(selected), 1)
                self.assertEqual(os.path.abspath(selected[0][0]), os.path.abspath(image))

                write_fixture(stage / "assets/second.oci.tar", b"second image")
                with self.assertRaisesRegex(SystemExit, "恰有一项"):
                    installer._fallback_entries(None)

    def test_schema4_collects_every_channel_reference(self):
        gen_sums = load_script("gen_sums_test", "gen-sums.py")
        with tempfile.TemporaryDirectory() as temporary:
            components_dir = os.path.join(temporary, "components")
            release_dir = os.path.join(temporary, "release")
            stage_dir = os.path.join(temporary, "stage")
            state_dir = os.path.join(temporary, "state")
            for directory in (components_dir, release_dir, stage_dir, state_dir):
                os.makedirs(directory)

            assets = {}
            for directory, name, data in (
                    (release_dir, "pwnbox.exe", b"windows app"),
                    (release_dir, "pwnbox_darwin_arm64", b"darwin arm64 app"),
                    (release_dir, "pwnbox_darwin_amd64", b"darwin amd64 app"),
                    (release_dir, "pwnbox_linux_amd64", b"linux app"),
                    (release_dir, "pwnbox-full-setup-1.2.3-darwin-arm64.zip", b"mac arm full"),
                    (release_dir, "pwnbox-full-setup-1.2.3-darwin-amd64.zip", b"mac amd full"),
                    (release_dir, "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz", b"linux full"),
                    (components_dir, "runtime-win.zip", b"windows runtime"),
                    (components_dir, "runtime-darwin.zip", b"darwin runtime"),
                    (components_dir, "update.bsdiff", b"patch")):
                path = os.path.join(directory, name)
                with open(path, "wb") as stream:
                    stream.write(data)
                assets[name] = path

            windows_app = {
                "version": "1.2.3", "asset": "pwnbox.exe",
                **{key: value for key, value in file_record(assets["pwnbox.exe"]).items()
                   if key != "asset"},
                "patches": [{"from": "1.2.2", "asset": "update.bsdiff",
                             "size": os.path.getsize(assets["update.bsdiff"]),
                             "sha256": au.sha256_file(assets["update.bsdiff"])}],
            }
            windows_components = [{
                "id": "runtime", "version": "1", "kind": "zip", "files": [],
                **file_record(assets["runtime-win.zip"]),
            }]

            def app_node(name):
                return {
                    "version": "1.2.3", "patches": [],
                    **file_record(assets[name]),
                }

            darwin_arm_components = [{
                "id": "runtime", "version": "1", "kind": "zip", "files": [],
                "platforms": ["darwin-arm64"],
                **file_record(assets["runtime-darwin.zip"]),
            }]
            manifest = {
                "schema": 4,
                "generated": "2026-12-12T00:00:00Z",
                "app": windows_app,
                "components": windows_components,
                "channels": {
                    "linux-amd64": {
                        "app": app_node("pwnbox_linux_amd64"),
                        "components": [],
                        "bundles": {"full": full_bundle_record(
                            assets["pwnbox-full-setup-1.2.3-linux-amd64.tar.gz"],
                            archive_format="tar.gz",
                        )},
                    },
                    "darwin-arm64": {
                        "app": app_node("pwnbox_darwin_arm64"),
                        "components": darwin_arm_components,
                        "bundles": {"full": full_bundle_record(
                            assets["pwnbox-full-setup-1.2.3-darwin-arm64.zip"]
                        )},
                    },
                    "windows-amd64": {
                        "app": windows_app,
                        "components": windows_components,
                    },
                    "darwin-amd64": {
                        "app": app_node("pwnbox_darwin_amd64"),
                        "components": [],
                        "bundles": {"full": full_bundle_record(
                            assets["pwnbox-full-setup-1.2.3-darwin-amd64.zip"]
                        )},
                    },
                },
            }
            manifest_path = os.path.join(components_dir, "manifest.json")
            with open(manifest_path, "w", encoding="utf-8") as stream:
                json.dump(manifest, stream)
            with open(os.path.join(release_dir, "manifest.json"), "w", encoding="utf-8") as stream:
                json.dump(manifest, stream)
            with open(os.path.join(release_dir, "pwnbox-full-setup-0.0.0-win64.exe"), "wb") as stream:
                stream.write(b"stale")

            loaded = au.load_manifest(manifest_path)
            bundle_references = [
                (reference["channel"], reference["node"]["asset"])
                for reference in au.manifest_references(loaded)
                if reference["type"] == "bundle"
            ]
            self.assertEqual(bundle_references, [
                ("darwin-amd64", "pwnbox-full-setup-1.2.3-darwin-amd64.zip"),
                ("darwin-arm64", "pwnbox-full-setup-1.2.3-darwin-arm64.zip"),
                ("linux-amd64", "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz"),
            ])

            with mock.patch.multiple(
                    gen_sums.paths,
                    COMPONENTS=components_dir,
                    RELEASE=release_dir,
                    STAGE=stage_dir,
                    STATE=state_dir):
                items, loaded, _hasher, version = gen_sums.collect("1.2.3", with_context=True)

            self.assertEqual(version, "1.2.3")
            self.assertEqual(loaded["schema"], 4)
            names = {item["name"] for item in items}
            self.assertEqual(names, {
                "manifest.json", "pwnbox.exe", "pwnbox_darwin_arm64",
                "pwnbox_darwin_amd64", "pwnbox_linux_amd64",
                "runtime-win.zip", "runtime-darwin.zip", "update.bsdiff",
                "pwnbox-full-setup-1.2.3-darwin-arm64.zip",
                "pwnbox-full-setup-1.2.3-darwin-amd64.zip",
                "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz",
            })
            installer_names = {
                item["name"] for item in items if item["kind"] == "installer"
            }
            self.assertEqual(installer_names, {
                "pwnbox-full-setup-1.2.3-darwin-arm64.zip",
                "pwnbox-full-setup-1.2.3-darwin-amd64.zip",
                "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz",
            })
            for name in installer_names:
                self.assertEqual(gen_sums.kind_of(name, loaded), "installer")
            self.assertNotIn("pwnbox-full-setup-0.0.0-win64.exe", names)

    def test_schema4_bundle_validation_is_strict(self):
        with tempfile.TemporaryDirectory() as temporary:
            manifest_path = os.path.join(temporary, "manifest.json")
            app = {"version": "1.2.3", "asset": "pwnbox.exe", "patches": []}
            valid_bundle = {
                "version": "1.2.3",
                "asset": "pwnbox-full-setup-1.2.3-darwin-arm64.zip",
                "size": 1,
                "sha256": "a" * 64,
                "format": "zip",
                "updateMode": "manual",
                "includes": ["app", "runtime", "qemu", "kernel", "image"],
            }

            omitted = object()

            def document(bundles=omitted):
                channel = {"app": app, "components": [], "future": "preserved"}
                if bundles is not omitted:
                    channel["bundles"] = bundles
                return {
                    "schema": 4,
                    "generated": "now",
                    "app": app,
                    "components": [],
                    "channels": {"windows-amd64": channel},
                }

            def changed(key, value):
                bundle = dict(valid_bundle)
                bundle[key] = value
                return {"full": bundle}

            with open(manifest_path, "w", encoding="utf-8") as stream:
                json.dump(document({"full": valid_bundle}), stream)
            loaded = au.load_manifest(manifest_path)
            self.assertEqual(loaded["channels"]["windows-amd64"]["future"], "preserved")

            with open(manifest_path, "w", encoding="utf-8") as stream:
                json.dump(document({}), stream)
            au.load_manifest(manifest_path)

            missing_field = dict(valid_bundle)
            del missing_field["sha256"]
            extra_field = dict(valid_bundle)
            extra_field["extra"] = True
            bad_cases = {
                "null bundles": None,
                "array bundles": [],
                "unknown bundle": {"slim": valid_bundle},
                "non-object full": {"full": []},
                "missing field": {"full": missing_field},
                "extra field": {"full": extra_field},
                "unsafe version": changed("version", "../1.2.3"),
                "unsafe asset": changed("asset", "../full.zip"),
                "nested asset": changed("asset", "nested/full.zip"),
                "zero size": changed("size", 0),
                "boolean size": changed("size", True),
                "uppercase sha": changed("sha256", "A" * 64),
                "bad format": changed("format", "dmg"),
                "bad update mode": changed("updateMode", "in-place"),
                "bad includes order": changed(
                    "includes", ["runtime", "app", "qemu", "kernel", "image"]
                ),
            }
            for label, bundles in bad_cases.items():
                with self.subTest(case=label):
                    with open(manifest_path, "w", encoding="utf-8") as stream:
                        json.dump(document(bundles), stream)
                    with self.assertRaises(ValueError):
                        au.load_manifest(manifest_path)

    def test_schema4_windows_bundle_deduplicates_legacy_installer(self):
        gen_sums = load_script("gen_sums_dedup_test", "gen-sums.py")
        with tempfile.TemporaryDirectory() as temporary:
            components_dir = os.path.join(temporary, "components")
            release_dir = os.path.join(temporary, "release")
            stage_dir = os.path.join(temporary, "stage")
            state_dir = os.path.join(temporary, "state")
            for directory in (components_dir, release_dir, stage_dir, state_dir):
                os.makedirs(directory)

            app_path = os.path.join(release_dir, "pwnbox.exe")
            installer_name = "pwnbox-full-setup-1.2.3-win64.exe"
            installer_path = os.path.join(release_dir, installer_name)
            with open(app_path, "wb") as stream:
                stream.write(b"app")
            with open(installer_path, "wb") as stream:
                stream.write(b"windows full")

            app = {"version": "1.2.3", "patches": [], **file_record(app_path)}
            manifest = {
                "schema": 4,
                "generated": "now",
                "app": app,
                "components": [],
                "channels": {
                    "windows-amd64": {
                        "app": app,
                        "components": [],
                        "bundles": {"full": full_bundle_record(installer_path)},
                    },
                },
            }
            for path in (os.path.join(components_dir, "manifest.json"),
                         os.path.join(release_dir, "manifest.json")):
                with open(path, "w", encoding="utf-8") as stream:
                    json.dump(manifest, stream)

            with mock.patch.multiple(
                    gen_sums.paths,
                    COMPONENTS=components_dir,
                    RELEASE=release_dir,
                    STAGE=stage_dir,
                    STATE=state_dir):
                items, loaded, _hasher, _version = gen_sums.collect(
                    "1.2.3", with_context=True
                )

            matches = [item for item in items if item["name"] == installer_name]
            self.assertEqual(len(matches), 1)
            self.assertEqual(matches[0]["kind"], "installer")
            self.assertEqual(matches[0]["channels"], ["windows-amd64"])
            self.assertEqual(gen_sums.kind_of(installer_name, loaded), "installer")

    def test_schema4_bundle_missing_file_and_hash_mismatch(self):
        gen_sums = load_script("gen_sums_bundle_errors_test", "gen-sums.py")
        with tempfile.TemporaryDirectory() as temporary:
            components_dir = os.path.join(temporary, "components")
            release_dir = os.path.join(temporary, "release")
            stage_dir = os.path.join(temporary, "stage")
            state_dir = os.path.join(temporary, "state")
            for directory in (components_dir, release_dir, stage_dir, state_dir):
                os.makedirs(directory)

            app_path = os.path.join(release_dir, "pwnbox.exe")
            with open(app_path, "wb") as stream:
                stream.write(b"app")
            app = {"version": "1.2.3", "patches": [], **file_record(app_path)}
            bundle_name = "pwnbox-full-setup-1.2.3-windows-amd64.zip"
            bundle = {
                "version": "1.2.3",
                "asset": bundle_name,
                "size": 4,
                "sha256": "a" * 64,
                "format": "zip",
                "updateMode": "manual",
                "includes": ["app", "runtime", "qemu", "kernel", "image"],
            }
            manifest = {
                "schema": 4,
                "generated": "now",
                "app": app,
                "components": [],
                "channels": {
                    "windows-amd64": {
                        "app": app,
                        "components": [],
                        "bundles": {"full": bundle},
                    },
                },
            }

            def write_manifests():
                for path in (os.path.join(components_dir, "manifest.json"),
                             os.path.join(release_dir, "manifest.json")):
                    with open(path, "w", encoding="utf-8") as stream:
                        json.dump(manifest, stream)

            write_manifests()
            with mock.patch.multiple(
                    gen_sums.paths,
                    COMPONENTS=components_dir,
                    RELEASE=release_dir,
                    STAGE=stage_dir,
                    STATE=state_dir):
                with self.assertRaisesRegex(SystemExit, bundle_name):
                    gen_sums.collect("1.2.3")

                bundle_path = os.path.join(release_dir, bundle_name)
                with open(bundle_path, "wb") as stream:
                    stream.write(b"full")
                bundle["sha256"] = "0" * 64
                write_manifests()
                with self.assertRaisesRegex(SystemExit, "SHA256"):
                    gen_sums.collect("1.2.3")

    def test_schema3_cli_remains_compatible(self):
        gen_sums = load_script("gen_sums_schema3_test", "gen-sums.py")
        with tempfile.TemporaryDirectory() as temporary:
            components_dir = os.path.join(temporary, "components")
            release_dir = os.path.join(temporary, "release")
            stage_dir = os.path.join(temporary, "stage")
            state_dir = os.path.join(temporary, "state")
            for directory in (components_dir, release_dir, stage_dir, state_dir):
                os.makedirs(directory)

            app_path = os.path.join(release_dir, "pwnbox.exe")
            with open(app_path, "wb") as stream:
                stream.write(b"app")
            app = {"version": "1.2.3", "asset": "pwnbox.exe",
                   "size": os.path.getsize(app_path), "sha256": au.sha256_file(app_path),
                   "patches": []}
            components = []
            for component_id in ("runtime", "qemu", "kernel"):
                name = component_id + ".zip"
                path = os.path.join(components_dir, name)
                with open(path, "wb") as stream:
                    stream.write(component_id.encode())
                components.append({
                    "id": component_id, "version": "1", "kind": "zip",
                    "asset": name, "size": os.path.getsize(path),
                    "sha256": au.sha256_file(path),
                    "files": [{"path": component_id + "/file", "size": 1,
                               "sha256": hashlib.sha256(b"x").hexdigest()}],
                })
            image_path = os.path.join(stage_dir, "image.tar")
            with open(image_path, "wb") as stream:
                stream.write(b"image")
            components.append({
                "id": "image", "version": "1", "kind": "file",
                "asset": "image.tar", "source": image_path,
                "size": os.path.getsize(image_path), "sha256": au.sha256_file(image_path),
                "files": [{"path": "image.tar", "size": 5,
                           "sha256": au.sha256_file(image_path)}],
            })
            manifest = {"schema": 3, "generated": "now", "app": app,
                        "components": components}
            for path in (os.path.join(components_dir, "manifest.json"),
                         os.path.join(release_dir, "manifest.json")):
                with open(path, "w", encoding="utf-8") as stream:
                    json.dump(manifest, stream)

            with mock.patch.multiple(
                    gen_sums.paths,
                    COMPONENTS=components_dir,
                    RELEASE=release_dir,
                    STAGE=stage_dir,
                    STATE=state_dir), mock.patch.object(
                        sys, "argv", ["gen-sums.py", "--version", "1.2.3"]), \
                    contextlib.redirect_stdout(io.StringIO()):
                gen_sums.main()
            with open(os.path.join(state_dir, "artifacts.json"), encoding="utf-8") as stream:
                index = json.load(stream)
            self.assertEqual((index["platform"], index["arch"]), ("windows", "amd64"))
            self.assertEqual(index["version"], "1.2.3")
            self.assertEqual({item["name"] for item in index["files"]}, {
                "SHA256SUMS.txt", "manifest.json", "pwnbox.exe", "runtime.zip",
                "qemu.zip", "kernel.zip", "image.tar",
            })

    def test_changed_component_content_requires_version_bump(self):
        release = load_script("make_release_test", "make-release.py")
        entries = [{"arc": "qemu/share/bios.bin", "src": None, "text": b"x",
                    "size": 1, "sha256": hashlib.sha256(b"x").hexdigest()}]
        state = {"qemu": {
            "platform": "windows", "arch": "amd64", "version": "8.2.0-r1",
            "content": "old-content",
        }}
        with self.assertRaisesRegex(SystemExit, "内容已变但版本仍是"):
            release.process_component(
                "qemu", "8.2.0-r1", 2, True, "zip", "data",
                "qemu.zip", entries, None, state, False, "now",
            )

    def test_toolchain_versions_come_from_go_mod(self):
        app = toolchain.go_mod_versions(os.path.join(toolchain.ROOT, "app", "go.mod"))
        runtime = toolchain.go_mod_versions(os.path.join(toolchain.ROOT, "runtime", "go.mod"))
        guest = toolchain.go_mod_versions(
            os.path.join(toolchain.ROOT, "runtime", "guest-agent", "go.mod")
        )
        self.assertEqual(toolchain.expected_go_version(), app["toolchain"] or app["go"])
        self.assertEqual(toolchain.expected_go_version(), runtime["toolchain"] or runtime["go"])
        self.assertEqual(toolchain.expected_go_version(), guest["toolchain"] or guest["go"])
        self.assertEqual(toolchain.expected_wails_version(), app["wails"])

    def test_vendored_xterm_is_pinned(self):
        assets = os.path.join(toolchain.ROOT, "app", "frontend", "src", "assets", "xterm")
        expected = {
            "xterm.min.js": "4196e242ef1cf4c2adead8d97f4a772a69576076f70b095e004b4abbb049e7bf",
            "xterm.min.css": "f7f724aea2bb620a6482bfb8e4bdecfae1152b0c7facef55fbda61f3b6cfedb2",
        }
        for name, digest in expected.items():
            self.assertEqual(au.sha256_file(os.path.join(assets, name)), digest)
        self.assertTrue(os.path.isfile(os.path.join(assets, "LICENSE")))

    def test_platform_slim_cli_and_layout_remain_compatible(self):
        packager = load_script("make_platform_slim_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            release = root / "release"
            app_root = root / "slim-mac" / "pwnbox.app"
            macos = app_root / "Contents/MacOS"
            write_fixture(macos / "pwnbox", b"app", 0o755)
            write_fixture(macos / "runtime_darwin_arm64", b"runtime", 0o755)

            argv = [
                "make-platform-package.py", "--version", "1.2.3",
                "--platform", "darwin-arm64", "--input", os.fspath(app_root),
            ]
            with mock.patch.object(packager.paths, "RELEASE", os.fspath(release)), \
                    mock.patch.object(sys, "argv", argv), \
                    mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "1"}), \
                    contextlib.redirect_stdout(io.StringIO()):
                packager.main()

            mac_output = release / "pwnbox-1.2.3-darwin-arm64.zip"
            self.assertTrue(mac_output.is_file())
            packager.verify_package(mac_output, "darwin-arm64")
            with zipfile.ZipFile(mac_output) as archive:
                self.assertEqual(archive.namelist(), [
                    "pwnbox.app/Contents/MacOS/pwnbox",
                    "pwnbox.app/Contents/MacOS/runtime_darwin_arm64",
                    "LICENSE", "NOTICE",
                ])
            second_zip = root / "slim-second.zip"
            packager.build_app_zip(app_root, second_zip)
            self.assertEqual(mac_output.read_bytes(), second_zip.read_bytes())

            linux_app = write_fixture(root / "pwnbox_linux_amd64", b"linux app")
            linux_runtime = write_fixture(root / "runtime_linux_amd64", b"linux runtime")
            argv = [
                "make-platform-package.py", "--version", "1.2.3",
                "--platform", "linux-amd64", "--input", os.fspath(linux_app),
                "--runtime", os.fspath(linux_runtime),
            ]
            with mock.patch.object(packager.paths, "RELEASE", os.fspath(release)), \
                    mock.patch.object(sys, "argv", argv), \
                    mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "1"}), \
                    contextlib.redirect_stdout(io.StringIO()):
                packager.main()

            linux_output = release / "pwnbox-1.2.3-linux-amd64.tar.gz"
            self.assertTrue(linux_output.is_file())
            packager.verify_package(linux_output, "linux-amd64")
            with tarfile.open(linux_output, "r:gz") as archive:
                self.assertEqual(archive.getnames(), [
                    "pwnbox/pwnbox", "pwnbox/runtime_linux_amd64",
                    "pwnbox/LICENSE", "pwnbox/NOTICE", "pwnbox/README.txt",
                ])
            second_tar = root / "slim-second.tar.gz"
            with mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "1"}):
                packager.build_linux_tar(second_tar, "1.2.3", linux_app, linux_runtime)
            self.assertEqual(linux_output.read_bytes(), second_tar.read_bytes())

    def test_full_packages_cover_three_platforms_and_are_deterministic(self):
        packager = load_script("make_platform_full_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            release = root / "release"
            for arch in ("amd64", "arm64"):
                with self.subTest(platform="darwin-" + arch):
                    app = make_mac_full_fixture(root / ("mac-" + arch), arch)
                    argv = [
                        "make-platform-package.py", "--version", "1.2.3",
                        "--platform", "darwin-" + arch, "--variant", "full",
                        "--input", os.fspath(app),
                    ]
                    with mock.patch.object(packager.paths, "RELEASE", os.fspath(release)), \
                            mock.patch.object(sys, "argv", argv), \
                            contextlib.redirect_stdout(io.StringIO()):
                        packager.main()

                    output = release / (
                        f"pwnbox-full-setup-1.2.3-darwin-{arch}.zip"
                    )
                    self.assertTrue(output.is_file())
                    packager.verify_package(output, "darwin-" + arch, "full")
                    second = root / ("full-darwin-" + arch + ".zip")
                    packager.build_app_zip(
                        app, second, variant="full", platform="darwin-" + arch
                    )
                    self.assertEqual(output.read_bytes(), second.read_bytes())
                    with zipfile.ZipFile(output) as archive:
                        names = archive.namelist()
                        macos = "pwnbox.app/Contents/MacOS"
                        payload = "pwnbox.app/Contents/Resources/payload"
                        self.assertIn(macos + "/pwnbox", names)
                        self.assertIn(macos + "/runtime_darwin_" + arch, names)
                        self.assertIn(payload + "/qemu/bin/qemu-system-x86_64", names)
                        self.assertIn(payload + "/qemu/bin/qemu-img", names)
                        self.assertIn(payload + "/qemu/share/qemu/bios-256k.bin", names)
                        self.assertIn(payload + "/assets/pwnbox-test.oci.tar", names)
                        self.assertIn("pwnbox.app/Contents/_CodeSignature/CodeResources", names)
                        self.assertFalse(any(
                            name.startswith(macos + "/qemu/") or
                            name.startswith(macos + "/assets/")
                            for name in names
                        ))
                        qemu_info = archive.getinfo(payload + "/qemu/bin/qemu-system-x86_64")
                        self.assertTrue((qemu_info.external_attr >> 16) & stat.S_IXUSR)

            linux_root = root / "linux"
            app, runtime, qemu, assets = make_linux_full_fixture(linux_root)
            argv = [
                "make-platform-package.py", "--version", "1.2.3",
                "--platform", "linux-amd64", "--variant", "full",
                "--input", os.fspath(app), "--runtime", os.fspath(runtime),
                "--qemu", os.fspath(qemu), "--assets", os.fspath(assets),
            ]
            with mock.patch.object(packager.paths, "RELEASE", os.fspath(release)), \
                    mock.patch.object(sys, "argv", argv), \
                    mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "123"}), \
                    contextlib.redirect_stdout(io.StringIO()):
                packager.main()

            output = release / "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz"
            second = root / "full-linux.tar.gz"
            with mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "123"}):
                packager.build_linux_tar(
                    second, "1.2.3", app, runtime, variant="full",
                    qemu=qemu, assets=assets,
                )
            self.assertEqual(output.read_bytes(), second.read_bytes())
            packager.verify_package(output, "linux-amd64", "full")

            with tarfile.open(output, "r:gz") as archive:
                members = archive.getmembers()
                names = [member.name for member in members]
                self.assertEqual(names, sorted(names))
                self.assertIn("pwnbox/pwnbox", names)
                self.assertIn("pwnbox/runtime_linux_amd64", names)
                self.assertIn("pwnbox/qemu/bin/qemu-system-x86_64", names)
                self.assertIn("pwnbox/qemu/bin/qemu-img", names)
                self.assertIn("pwnbox/qemu/share/qemu/bios-256k.bin", names)
                self.assertIn("pwnbox/assets/vmlinuz-6.12-lts-amd64", names)
                self.assertIn("pwnbox/assets/initramfs-6.12-lts-amd64.img", names)
                self.assertIn("pwnbox/assets/pwnbox-test.oci.tar", names)
                for member in members:
                    self.assertTrue(member.isfile())
                    self.assertEqual(member.mtime, 123)
                    self.assertEqual((member.uid, member.gid), (0, 0))
                    self.assertEqual((member.uname, member.gname), ("root", "root"))
                library = archive.getmember("pwnbox/qemu/lib/libfixture.so")
                self.assertEqual(stat.S_IMODE(library.mode), 0o640)

            with output.open("rb") as stream:
                gzip_header = stream.read(10)
            self.assertEqual(gzip_header[3] & 0x08, 0)
            self.assertEqual(int.from_bytes(gzip_header[4:8], "little"), 123)

    def test_mac_full_payload_is_resource_sealed_without_data_signatures(self):
        packager = load_script("make_platform_mac_resources_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            app = make_mac_full_fixture(root / "mac", "arm64")
            payload = app / "Contents/Resources/payload"
            data_files = (
                payload / "qemu/share/qemu/bios-256k.bin",
                payload / "assets/initramfs-6.12-lts-amd64.img",
                payload / "assets/vmlinuz-6.12-lts-amd64",
                payload / "assets/pwnbox-test.oci.tar",
            )
            if hasattr(os, "listxattr"):
                for path in data_files:
                    self.assertNotIn("com.apple.cs.CodeDirectory", os.listxattr(path))

            output = root / "full.zip"
            packager.build_app_zip(
                app, output, variant="full", platform="darwin-arm64"
            )
            packager.verify_package(output, "darwin-arm64", "full")
            with zipfile.ZipFile(output) as archive:
                names = archive.namelist()
                self.assertIn(
                    "pwnbox.app/Contents/_CodeSignature/CodeResources", names
                )
                self.assertFalse(any(
                    name.startswith("pwnbox.app/Contents/Resources/payload/") and
                    "_CodeSignature" in name
                    for name in names
                ))

            write_fixture(
                app / "Contents/MacOS/qemu/share/qemu/legacy.bin", b"legacy"
            )
            with self.assertRaisesRegex(SystemExit, "legacy MacOS payload paths"):
                packager.build_app_zip(
                    app, root / "legacy.zip", variant="full",
                    platform="darwin-arm64",
                )

    def test_full_packages_reject_missing_critical_files_and_inputs(self):
        packager = load_script("make_platform_full_missing_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            mac = make_mac_full_fixture(root / "mac", "arm64")
            (mac / "Contents/Resources/payload/qemu/bin/qemu-img").unlink()
            with self.assertRaisesRegex(SystemExit, "required files"):
                packager.build_app_zip(
                    mac, root / "missing-mac.zip", variant="full",
                    platform="darwin-arm64",
                )
            write_fixture(
                mac / "Contents/Resources/payload/qemu/bin/qemu-img",
                b"qemu-img", 0o755,
            )
            (mac / "Contents/_CodeSignature/CodeResources").unlink()
            with self.assertRaisesRegex(SystemExit, "CodeResources"):
                packager.build_app_zip(
                    mac, root / "missing-signature.zip", variant="full",
                    platform="darwin-arm64",
                )

            app, runtime, qemu, assets = make_linux_full_fixture(root / "linux")
            (qemu / "share/qemu/bios-256k.bin").unlink()
            with self.assertRaisesRegex(SystemExit, "required files"):
                packager.build_linux_tar(
                    root / "missing-linux.tar.gz", "1.2.3", app, runtime,
                    variant="full", qemu=qemu, assets=assets,
                )

            write_fixture(qemu / "share/qemu/bios-256k.bin", b"bios", 0o644)
            (assets / "assets/vmlinuz-6.12-lts-amd64").unlink()
            with self.assertRaisesRegex(SystemExit, "initramfs/vmlinuz pair"):
                packager.build_linux_tar(
                    root / "missing-kernel.tar.gz", "1.2.3", app, runtime,
                    variant="full", qemu=qemu, assets=assets,
                )

            write_fixture(assets / "assets/vmlinuz-6.12-lts-amd64", b"kernel", 0o644)
            write_fixture(assets / "assets/nested/extra.oci.tar", b"extra", 0o644)
            with self.assertRaisesRegex(SystemExit, "exactly one assets"):
                packager.build_linux_tar(
                    root / "extra-image.tar.gz", "1.2.3", app, runtime,
                    variant="full", qemu=qemu, assets=assets,
                )

            argv = [
                "make-platform-package.py", "--version", "1.2.3",
                "--platform", "linux-amd64", "--variant", "full",
                "--input", os.fspath(app), "--runtime", os.fspath(runtime),
            ]
            with mock.patch.object(packager.paths, "RELEASE", os.fspath(root / "release")), \
                    mock.patch.object(sys, "argv", argv), \
                    contextlib.redirect_stderr(io.StringIO()), \
                    self.assertRaises(SystemExit) as raised:
                packager.main()
            self.assertEqual(raised.exception.code, 2)

            with self.assertRaisesRegex(SystemExit, "--qemu"):
                packager.build_linux_tar(
                    root / "qemu-is-file.tar.gz", "1.2.3", app, runtime,
                    variant="full", qemu=app, assets=assets,
                )
            with self.assertRaisesRegex(SystemExit, "--assets/assets"):
                packager.build_linux_tar(
                    root / "assets-lacks-child.tar.gz", "1.2.3", app, runtime,
                    variant="full", qemu=qemu, assets=qemu,
                )

    def test_full_tar_streams_without_path_read_bytes(self):
        packager = load_script("make_platform_stream_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            app, runtime, qemu, assets = make_linux_full_fixture(root / "full")
            output = root / "full.tar.gz"
            with mock.patch.object(
                    Path, "read_bytes",
                    side_effect=AssertionError("Path.read_bytes must not be used")):
                count = packager.build_linux_tar(
                    output, "1.2.3", app, runtime, variant="full",
                    qemu=qemu, assets=assets,
                )
            self.assertGreater(count, 5)
            packager.verify_package(output, "linux-amd64", "full")

            slim_app = write_fixture(root / "slim-app", b"app")
            slim_runtime = write_fixture(root / "slim-runtime", b"runtime")
            with mock.patch.object(
                    Path, "read_bytes",
                    side_effect=AssertionError("Path.read_bytes must not be used")):
                packager.build_linux_tar(
                    root / "slim.tar.gz", "1.2.3", slim_app, slim_runtime
                )

    def test_full_verifiers_reject_unsafe_paths(self):
        packager = load_script("make_platform_safety_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            mac = make_mac_full_fixture(root / "mac", "amd64")
            mac_output = root / "full.zip"
            packager.build_app_zip(
                mac, mac_output, variant="full", platform="darwin-amd64"
            )
            with zipfile.ZipFile(mac_output, "a") as archive:
                archive.writestr("../escape", b"unsafe")
            with self.assertRaisesRegex(SystemExit, "unsafe path"):
                packager.verify_package(mac_output, "darwin-amd64", "full")

            app, runtime, qemu, assets = make_linux_full_fixture(root / "linux")
            linux_output = root / "full.tar.gz"
            packager.build_linux_tar(
                linux_output, "1.2.3", app, runtime, variant="full",
                qemu=qemu, assets=assets,
            )
            unsafe_output = root / "unsafe.tar.gz"
            with tarfile.open(linux_output, "r:gz") as source, \
                    tarfile.open(unsafe_output, "w:gz") as target:
                for member in source.getmembers():
                    extracted = source.extractfile(member)
                    self.assertIsNotNone(extracted)
                    data = extracted.read()
                    target.addfile(member, io.BytesIO(data))
                member = tarfile.TarInfo("../escape")
                member.size = 1
                member.mode = 0o644
                target.addfile(member, io.BytesIO(b"x"))
            with self.assertRaisesRegex(SystemExit, "unsafe path"):
                packager.verify_package(unsafe_output, "linux-amd64", "full")

    def test_upload_validation_always_rehashes(self):
        uploader = load_script("upload_release_test", "upload-release.py")
        with tempfile.TemporaryDirectory() as temporary:
            path = os.path.join(temporary, "asset.bin")
            with open(path, "wb") as stream:
                stream.write(b"new bytes")
            item = {"name": "asset.bin", "path": path, "size": len(b"new bytes"),
                    "sha256": hashlib.sha256(b"old bytes").hexdigest(), "kind": "file"}
            with mock.patch.object(uploader.au, "sha256_file", wraps=au.sha256_file) as mocked:
                with self.assertRaisesRegex(SystemExit, "SHA256"):
                    uploader._validate_items([item], "1.2.3")
                mocked.assert_called_once_with(path)

    def test_upload_validation_accepts_every_current_full_installer(self):
        uploader = load_script("upload_release_installers_test", "upload-release.py")
        names = {
            "pwnbox-full-setup-1.2.3-win64.exe",
            "pwnbox-full-setup-1.2.3-darwin-amd64.zip",
            "pwnbox-full-setup-1.2.3-darwin-arm64.zip",
            "pwnbox-full-setup-1.2.3-linux-amd64.tar.gz",
        }
        with tempfile.TemporaryDirectory() as temporary:
            items = []
            for name in sorted(names):
                path = os.path.join(temporary, name)
                with open(path, "wb") as stream:
                    stream.write(name.encode())
                items.append({
                    "name": name, "path": path, "kind": "installer",
                    "size": os.path.getsize(path), "sha256": au.sha256_file(path),
                })
            validated = uploader._validate_items(items, "1.2.3")
            self.assertEqual({item["name"] for item in validated}, names)

            stale = dict(items[0])
            stale["name"] = "pwnbox-full-setup-1.2.2-win64.exe"
            with self.assertRaisesRegex(SystemExit, "非当前版本安装器"):
                uploader._validate_items([stale], "1.2.3")


class PlatformAssetScriptsTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.platform_components = load_script(
            "platform_components_test", "platform-components.py"
        )
        cls.materialize_assets = load_script(
            "materialize_full_assets_test", "materialize-full-assets.py"
        )

    @staticmethod
    def _record(path, data):
        return {
            "path": path,
            "size": len(data),
            "sha256": hashlib.sha256(data).hexdigest(),
        }

    @staticmethod
    def _write_json(path, value):
        path = Path(path)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(
            json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        return path

    @staticmethod
    def _clone(value):
        return json.loads(json.dumps(value))

    def _write_kernel_zip(self, path, members, symlink=None, extra=None):
        path = Path(path)
        path.parent.mkdir(parents=True, exist_ok=True)
        with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
            for name in sorted(members):
                if name == symlink:
                    info = zipfile.ZipInfo(name)
                    info.create_system = 3
                    info.external_attr = (stat.S_IFLNK | 0o777) << 16
                    archive.writestr(info, members[name])
                else:
                    archive.writestr(name, members[name])
            for name, data in sorted((extra or {}).items()):
                archive.writestr(name, data)
        return path

    def _fixture(self, root, platform="darwin-arm64"):
        root = Path(root)
        kernel_members = {
            "initramfs/initramfs-6.12-test-amd64.img": b"initramfs",
            "initramfs/initramfs-6.12-test-amd64.img.build-version": b"6.12-test\n",
            "kernels/current": b"6.12-test\n",
            "kernels/vmlinuz-6.12-test-amd64": b"vmlinuz!",
            "kernels/vmlinuz-6.12-test.info": b"fixture kernel\n",
        }
        kernel_archive = self._write_kernel_zip(
            root / "inputs/kernel.zip", kernel_members
        )
        kernel_files = [
            self._record(name, kernel_members[name])
            for name in sorted(kernel_members)
        ]
        image_data = b"oci-image"
        image = write_fixture(root / "inputs/source-image.bin", image_data)
        image_file = self._record("nested/pwnbox-test.oci.tar", image_data)

        runtime_data = b"windows runtime"
        qemu_data = b"windows qemu"
        components = [
            {
                "id": "runtime",
                "version": "1.0.0",
                "tier": 1,
                "required": True,
                "asset": "runtime-windows.zip",
                "size": len(runtime_data),
                "sha256": hashlib.sha256(runtime_data).hexdigest(),
                "kind": "zip",
                "target": "install",
                "files": [self._record("runtime_windows_amd64.exe", runtime_data)],
                "platforms": ["windows-amd64"],
            },
            {
                "id": "qemu",
                "version": "8.2.0",
                "tier": 2,
                "required": True,
                "asset": "qemu-windows.zip",
                "size": len(qemu_data),
                "sha256": hashlib.sha256(qemu_data).hexdigest(),
                "kind": "zip",
                "target": "data",
                "files": [self._record("qemu/bin/qemu-system-x86_64", qemu_data)],
                "platforms": ["windows-amd64"],
            },
            {
                "id": "kernel",
                "version": "6.12-test",
                "tier": 2,
                "required": True,
                "asset": kernel_archive.name,
                "size": kernel_archive.stat().st_size,
                "sha256": au.sha256_file(kernel_archive),
                "kind": "zip",
                "target": "data",
                "files": kernel_files,
                "platforms": [
                    "windows-amd64", "darwin-amd64", "darwin-arm64", "linux-amd64",
                ],
            },
            {
                "id": "image",
                "version": "image-test",
                "tier": 3,
                "required": False,
                "asset": image_file["path"].rsplit("/", 1)[-1],
                "size": image_file["size"],
                "sha256": image_file["sha256"],
                "kind": "file",
                "target": "data/incoming",
                "files": [image_file],
                "platforms": [
                    "windows-amd64", "darwin-amd64", "darwin-arm64", "linux-amd64",
                ],
            },
        ]
        app = {"version": "1.2.3", "asset": "pwnbox.exe", "patches": []}
        snapshot = {
            "schema": 4,
            "generated": "remove-me",
            "app": app,
            "components": self._clone(components),
            "channels": {
                "windows-amd64": {
                    "app": app,
                    "components": self._clone(components),
                },
            },
        }
        snapshot_path = self._write_json(root / "inputs/windows-snapshot.json", snapshot)
        versions = {
            "runtime": "1.2.3",
            "qemu": "8.2.0-r2",
            "kernel": "6.12-test",
            "image": "image-test",
        }
        versions_path = self._write_json(root / "inputs/components.json", versions)

        notice = "qemu/share/doc/qemu/SOURCE.txt"
        license_path = "qemu/share/doc/qemu/LICENSE"
        qemu_payloads = {
            "qemu/bin/qemu-img": b"qemu-img",
            "qemu/bin/qemu-system-x86_64": b"qemu-system",
            license_path: b"license",
            notice: b"source notice",
            "qemu/share/qemu/bios-256k.bin": b"bios",
        }
        metadata = {
            "schema": 1,
            "platform": platform,
            "guest": "x86_64",
            "version": "9.0.1",
            "files": [
                self._record(name, qemu_payloads[name])
                for name in sorted(qemu_payloads)
            ],
            "source": {"type": "fixture", "notice": notice},
            "license": {
                "expression": "GPL-2.0-only",
                "sourceNotice": notice,
                "files": [license_path],
            },
        }
        metadata_path = self._write_json(root / "inputs/qemu-metadata.json", metadata)
        return {
            "platform": platform,
            "snapshot": snapshot,
            "snapshot_path": snapshot_path,
            "versions": versions,
            "versions_path": versions_path,
            "metadata": metadata,
            "metadata_path": metadata_path,
            "kernel_archive": kernel_archive,
            "kernel_members": kernel_members,
            "image": image,
        }

    def _build_fragment(self, root, fixture):
        fragment_path = Path(root) / "outputs/platform-fragment.json"
        snapshot_path = Path(root) / "outputs/full-manifest-snapshot.json"
        slim_snapshot_path = Path(root) / "outputs/slim-manifest-snapshot.json"
        argv = [
            "platform-components.py",
            "--platform", fixture["platform"],
            "--qemu-metadata", os.fspath(fixture["metadata_path"]),
            "--windows-snapshot", os.fspath(fixture["snapshot_path"]),
            "--components-version", os.fspath(fixture["versions_path"]),
            "--output", os.fspath(fragment_path),
            "--snapshot-output", os.fspath(snapshot_path),
            "--slim-snapshot-output", os.fspath(slim_snapshot_path),
        ]
        with mock.patch.object(sys, "argv", argv), \
                contextlib.redirect_stdout(io.StringIO()):
            self.platform_components.main()
        with fragment_path.open(encoding="utf-8") as stream:
            fragment = json.load(stream)
        with snapshot_path.open(encoding="utf-8") as stream:
            snapshot = json.load(stream)
        with slim_snapshot_path.open(encoding="utf-8") as stream:
            slim_snapshot = json.load(stream)
        return fragment, snapshot, slim_snapshot, fragment_path

    def _set_kernel_archive(self, fragment, archive, members):
        component = fragment["components"][2]
        component["size"] = Path(archive).stat().st_size
        component["sha256"] = au.sha256_file(archive)
        component["files"] = [
            self._record(name, members[name]) for name in sorted(members)
        ]

    def test_platform_components_builds_full_and_slim_snapshots(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root)
            fragment, full_snapshot, slim_snapshot, _fragment_path = (
                self._build_fragment(root, fixture)
            )

            self.assertEqual(fragment["schema"], 1)
            self.assertEqual(fragment["platform"], "darwin-arm64")
            self.assertEqual(
                [item["id"] for item in fragment["components"]],
                ["runtime", "qemu", "kernel", "image"],
            )
            full_components = fragment["components"]
            runtime, qemu, kernel, image = full_components
            self.assertEqual(runtime["version"], fixture["versions"]["runtime"])
            self.assertTrue(runtime["bundled"])
            self.assertEqual(runtime["kind"], "bundled")
            self.assertEqual(runtime["asset"], "")
            self.assertEqual(qemu["version"], fixture["metadata"]["version"])
            self.assertEqual(qemu["files"], fixture["metadata"]["files"])
            self.assertEqual(
                qemu["size"],
                sum(item["size"] for item in fixture["metadata"]["files"]),
            )
            self.assertEqual(qemu["source"], fixture["metadata"]["source"])
            self.assertEqual(qemu["license"], fixture["metadata"]["license"])
            self.assertTrue(qemu["bundled"])
            self.assertEqual(qemu["kind"], "bundled")
            self.assertEqual(qemu["asset"], "")
            self.assertEqual(kernel, fixture["snapshot"]["components"][2])
            self.assertEqual(image, fixture["snapshot"]["components"][3])

            unchanged = self._clone(full_components)
            slim_components = self.platform_components.build_slim_components(
                full_components, "darwin-arm64", fixture["versions"]
            )
            self.assertEqual(full_components, unchanged)
            self.platform_components.validate_slim_components(
                slim_components,
                "darwin-arm64",
                fixture["versions"]["qemu"],
                full_components=full_components,
            )
            slim_runtime, slim_qemu, slim_kernel, slim_image = slim_components
            self.assertEqual(slim_runtime, runtime)
            self.assertEqual(slim_qemu, {
                "id": "qemu",
                "version": fixture["versions"]["qemu"],
                "tier": 2,
                "required": True,
                "asset": "",
                "size": 0,
                "sha256": "",
                "kind": "system",
                "target": "data",
                "files": [],
                "provider": "system",
                "installHint": "brew install qemu",
                "platforms": ["darwin-arm64"],
            })
            self.assertNotIn("bundled", slim_qemu)
            self.assertNotIn("source", slim_qemu)
            self.assertNotIn("license", slim_qemu)
            self.assertEqual(slim_kernel, kernel)
            self.assertEqual(slim_image, image)
            self.assertNotEqual(slim_qemu, qemu)

            for document in (full_snapshot, slim_snapshot):
                self.assertEqual(document["schema"], 4)
                self.assertNotIn("app", document)
                self.assertNotIn("generated", document)
                self.assertEqual(
                    document["components"], fixture["snapshot"]["components"]
                )
                self.assertEqual(
                    document["channels"]["windows-amd64"]["components"],
                    fixture["snapshot"]["components"],
                )
                self.assertEqual(
                    set(document["channels"]["windows-amd64"]), {"components"}
                )
            self.assertEqual(
                full_snapshot["channels"]["darwin-arm64"]["components"],
                full_components,
            )
            self.assertEqual(
                slim_snapshot["channels"]["darwin-arm64"]["components"],
                slim_components,
            )

    def test_platform_snapshot_can_restore_full_after_slim(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root, platform="darwin-amd64")
            snapshot_path = root / "workflow/manifest_snapshot.json"

            def run_snapshot(source_snapshot, fragment_name, variant_option):
                fragment_path = root / "workflow" / fragment_name
                argv = [
                    "platform-components.py",
                    "--platform", "darwin-amd64",
                    "--qemu-metadata", os.fspath(fixture["metadata_path"]),
                    "--windows-snapshot", os.fspath(source_snapshot),
                    "--components-version", os.fspath(fixture["versions_path"]),
                    "--output", os.fspath(fragment_path),
                    variant_option, os.fspath(snapshot_path),
                ]
                with mock.patch.object(sys, "argv", argv), \
                        contextlib.redirect_stdout(io.StringIO()):
                    self.platform_components.main()
                with fragment_path.open(encoding="utf-8") as stream:
                    fragment = json.load(stream)
                with snapshot_path.open(encoding="utf-8") as stream:
                    snapshot = json.load(stream)
                return fragment, snapshot

            slim_fragment, slim_snapshot = run_snapshot(
                fixture["snapshot_path"],
                "slim-fragment.json",
                "--slim-snapshot-output",
            )
            self.assertEqual(slim_fragment["components"][1]["kind"], "bundled")
            slim_channel = slim_snapshot["channels"]["darwin-amd64"]["components"]
            self.assertEqual(slim_channel[1]["kind"], "system")
            self.assertEqual(slim_channel[1]["provider"], "system")
            self.assertNotIn("bundled", slim_channel[1])

            full_fragment, restored = run_snapshot(
                snapshot_path,
                "full-fragment.json",
                "--snapshot-output",
            )
            self.assertEqual(full_fragment["components"][1]["kind"], "bundled")
            restored_channel = restored["channels"]["darwin-amd64"]["components"]
            self.assertEqual(restored_channel, full_fragment["components"])
            self.assertEqual(restored_channel[1]["kind"], "bundled")
            self.assertTrue(restored_channel[1]["bundled"])
            self.assertEqual(restored["components"], fixture["snapshot"]["components"])
            self.assertEqual(
                restored["channels"]["windows-amd64"]["components"],
                fixture["snapshot"]["components"],
            )

    def test_materialize_full_assets_flattens_and_hashes_outputs(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root, platform="linux-amd64")
            _fragment, _snapshot, slim_snapshot, fragment_path = (
                self._build_fragment(root, fixture)
            )
            slim_components = slim_snapshot["channels"]["linux-amd64"]["components"]
            self.assertEqual(
                slim_components[1]["version"], fixture["versions"]["qemu"]
            )
            self.assertEqual(
                slim_components[1]["installHint"],
                "sudo apt install qemu-system-x86",
            )
            self.assertEqual(slim_components[1]["provider"], "system")
            self.assertNotIn("bundled", slim_components[1])
            output = root / "materialized/full"
            metadata_path = root / "materialized/content-metadata.json"
            argv = [
                "materialize-full-assets.py",
                "--platform", "linux-amd64",
                "--fragment", os.fspath(fragment_path),
                "--kernel-archive", os.fspath(fixture["kernel_archive"]),
                "--image", os.fspath(fixture["image"]),
                "--output", os.fspath(output),
                "--metadata", os.fspath(metadata_path),
            ]
            with mock.patch.object(sys, "argv", argv), \
                    contextlib.redirect_stdout(io.StringIO()):
                self.materialize_assets.main()

            expected = {
                "initramfs-6.12-test-amd64.img",
                "initramfs-6.12-test-amd64.img.build-version",
                "vmlinuz-6.12-test-amd64",
                "vmlinuz-6.12-test.info",
                "pwnbox-test.oci.tar",
            }
            self.assertEqual(
                {path.name for path in (output / "assets").iterdir()}, expected
            )
            self.assertFalse((output / "assets/current").exists())
            self.assertEqual(
                len(list((output / "assets").glob("*.oci.tar"))), 1
            )
            with metadata_path.open(encoding="utf-8") as stream:
                metadata = json.load(stream)
            self.assertEqual(metadata["schema"], 1)
            self.assertEqual(metadata["platform"], "linux-amd64")
            self.assertEqual(
                [item["path"] for item in metadata["files"]],
                sorted(item["path"] for item in metadata["files"]),
            )
            self.assertEqual(
                {item["path"] for item in metadata["files"]},
                {"assets/" + name for name in expected},
            )
            for item in metadata["files"]:
                path = output / item["path"]
                self.assertEqual(path.stat().st_size, item["size"])
                self.assertEqual(au.sha256_file(path), item["sha256"])

    def test_platform_components_rejects_qemu_platform_and_required_file(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            self.platform_components.validate_qemu_metadata(
                fixture["metadata"], "darwin-arm64"
            )

            wrong_platform = self._clone(fixture["metadata"])
            wrong_platform["platform"] = "linux-amd64"
            with self.assertRaisesRegex(
                    self.platform_components.PlatformComponentsError,
                    "platform 不符"):
                self.platform_components.validate_qemu_metadata(
                    wrong_platform, "darwin-arm64"
                )

            missing_required = self._clone(fixture["metadata"])
            missing_required["files"] = [
                item for item in missing_required["files"]
                if item["path"] != "qemu/share/qemu/bios-256k.bin"
            ]
            with self.assertRaisesRegex(
                    self.platform_components.PlatformComponentsError,
                    "缺少必需记录"):
                self.platform_components.validate_qemu_metadata(
                    missing_required, "darwin-arm64"
                )

    def test_platform_components_rejects_invalid_slim_calls(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root)
            fragment, _snapshot, _slim_snapshot, _fragment_path = (
                self._build_fragment(root, fixture)
            )
            full_components = fragment["components"]
            slim_components = self.platform_components.build_slim_components(
                full_components, "darwin-arm64", fixture["versions"]
            )

            invalid = self._clone(slim_components)
            invalid[1]["bundled"] = True
            with self.assertRaisesRegex(
                    self.platform_components.PlatformComponentsError,
                    "slim qemu 字段非法"):
                self.platform_components.validate_slim_components(
                    invalid,
                    "darwin-arm64",
                    fixture["versions"]["qemu"],
                    full_components=full_components,
                )

            wrong_hint = self._clone(slim_components)
            wrong_hint[1]["installHint"] = "sudo apt install qemu-system-x86"
            with self.assertRaisesRegex(
                    self.platform_components.PlatformComponentsError,
                    "slim qemu system 节点非法"):
                self.platform_components.validate_slim_components(
                    wrong_hint,
                    "darwin-arm64",
                    fixture["versions"]["qemu"],
                    full_components=full_components,
                )

            with self.assertRaisesRegex(
                    self.platform_components.PlatformComponentsError,
                    "不支持的 slim platform"):
                self.platform_components.build_slim_components(
                    full_components, "windows-amd64", fixture["versions"]
                )

            duplicate_snapshot = root / "illegal/same-snapshot.json"
            fragment_path = root / "illegal/fragment.json"
            argv = [
                "platform-components.py",
                "--platform", "darwin-arm64",
                "--qemu-metadata", os.fspath(fixture["metadata_path"]),
                "--windows-snapshot", os.fspath(fixture["snapshot_path"]),
                "--components-version", os.fspath(fixture["versions_path"]),
                "--output", os.fspath(fragment_path),
                "--snapshot-output", os.fspath(duplicate_snapshot),
                "--slim-snapshot-output", os.fspath(duplicate_snapshot),
            ]
            stderr = io.StringIO()
            with mock.patch.object(sys, "argv", argv), \
                    contextlib.redirect_stderr(stderr), \
                    self.assertRaises(SystemExit) as raised:
                self.platform_components.main()
            self.assertEqual(raised.exception.code, 1)
            self.assertIn("JSON 输出不能是同一文件", stderr.getvalue())
            self.assertFalse(fragment_path.exists())
            self.assertFalse(duplicate_snapshot.exists())

    def test_materialize_rejects_member_hash_unsafe_zip_and_boot_pair(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root, platform="linux-amd64")
            fragment, _snapshot, _slim_snapshot, _fragment_path = (
                self._build_fragment(root, fixture)
            )
            original = fixture["kernel_members"]

            changed = dict(original)
            changed["kernels/vmlinuz-6.12-test-amd64"] = b"VMLINUX!"
            changed_archive = self._write_kernel_zip(
                root / "bad/member-hash.zip", changed
            )
            changed_fragment = self._clone(fragment)
            self._set_kernel_archive(changed_fragment, changed_archive, original)
            with self.assertRaisesRegex(
                    self.materialize_assets.MaterializeError,
                    "成员内容不符"):
                self.materialize_assets.materialize(
                    "linux-amd64", changed_fragment, changed_archive,
                    fixture["image"], root / "bad/out-member-hash", None,
                )

            traversal_archive = self._write_kernel_zip(
                root / "bad/traversal.zip", original,
                extra={"../escape": b"unsafe"},
            )
            traversal_fragment = self._clone(fragment)
            self._set_kernel_archive(traversal_fragment, traversal_archive, original)
            with self.assertRaisesRegex(
                    self.materialize_assets.MaterializeError,
                    "规范相对路径"):
                self.materialize_assets.materialize(
                    "linux-amd64", traversal_fragment, traversal_archive,
                    fixture["image"], root / "bad/out-traversal", None,
                )

            symlink_archive = self._write_kernel_zip(
                root / "bad/symlink.zip", original,
                symlink="kernels/vmlinuz-6.12-test-amd64",
            )
            symlink_fragment = self._clone(fragment)
            self._set_kernel_archive(symlink_fragment, symlink_archive, original)
            with self.assertRaisesRegex(
                    self.materialize_assets.MaterializeError,
                    "符号链接"):
                self.materialize_assets.materialize(
                    "linux-amd64", symlink_fragment, symlink_archive,
                    fixture["image"], root / "bad/out-symlink", None,
                )

            mismatched = {
                "initramfs/initramfs-6.12-test-amd64.img": b"initramfs",
                "kernels/vmlinuz-6.13-test-amd64": b"vmlinuz!",
            }
            mismatched_archive = self._write_kernel_zip(
                root / "bad/boot-pair.zip", mismatched
            )
            mismatched_fragment = self._clone(fragment)
            self._set_kernel_archive(
                mismatched_fragment, mismatched_archive, mismatched
            )
            with self.assertRaisesRegex(
                    self.materialize_assets.MaterializeError,
                    "版本不成对"):
                self.materialize_assets.materialize(
                    "linux-amd64", mismatched_fragment, mismatched_archive,
                    fixture["image"], root / "bad/out-boot-pair", None,
                )

    def test_materialize_rejects_image_hash_mismatch(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = self._fixture(root, platform="darwin-amd64")
            fragment, _snapshot, _slim_snapshot, _fragment_path = (
                self._build_fragment(root, fixture)
            )
            fixture["image"].write_bytes(b"OCI-IMAGE")
            with self.assertRaisesRegex(
                    self.materialize_assets.MaterializeError,
                    "image SHA256 不符"):
                self.materialize_assets.materialize(
                    "darwin-amd64", fragment, fixture["kernel_archive"],
                    fixture["image"], root / "bad/out-image", None,
                )
            self.assertFalse((root / "bad/out-image").exists())


class ReleaseWorkflowInlinePythonTests(unittest.TestCase):
    def test_artifact_utils_alias_is_imported_in_each_inline_block(self):
        workflow = Path(SCRIPT_DIR).parent / ".github" / "workflows" / "release.yml"
        text = workflow.read_text(encoding="utf-8")
        blocks = re.findall(
            r"^[ \t]*python(?: [^\n]*)? <<'PY'\n(.*?)^[ \t]*PY[ \t]*$",
            text,
            flags=re.MULTILINE | re.DOTALL,
        )
        self.assertTrue(blocks)
        checked = 0
        for block in blocks:
            if re.search(r"\bau\.", block) is None:
                continue
            checked += 1
            self.assertIn("import artifact_utils as au", block)
        self.assertGreater(checked, 0)


if __name__ == "__main__":
    unittest.main()

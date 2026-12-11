#!/usr/bin/env python3
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import sys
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
                    self.assertEqual((info.external_attr >> 16) & 0o777, 0o644)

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
                    (release_dir, "pwnbox_darwin_arm64", b"darwin app"),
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
            darwin_app = {
                "version": "1.2.3", "asset": "pwnbox_darwin_arm64",
                **{key: value for key, value in file_record(assets["pwnbox_darwin_arm64"]).items()
                   if key != "asset"}, "patches": [],
            }
            darwin_components = [{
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
                    "windows-amd64": {"app": windows_app, "components": windows_components},
                    "darwin-arm64": {"app": darwin_app, "components": darwin_components},
                },
            }
            manifest_path = os.path.join(components_dir, "manifest.json")
            with open(manifest_path, "w", encoding="utf-8") as stream:
                json.dump(manifest, stream)
            with open(os.path.join(release_dir, "manifest.json"), "w", encoding="utf-8") as stream:
                json.dump(manifest, stream)
            with open(os.path.join(release_dir, "pwnbox-full-setup-0.0.0-win64.exe"), "wb") as stream:
                stream.write(b"stale")

            with mock.patch.multiple(
                    gen_sums.paths,
                    COMPONENTS=components_dir,
                    RELEASE=release_dir,
                    STAGE=stage_dir,
                    STATE=state_dir):
                items, loaded, _hasher, version = gen_sums.collect("1.2.3", with_context=True)

            self.assertEqual(version, "1.2.3")
            self.assertEqual(loaded["schema"], 4)
            self.assertEqual({item["name"] for item in items}, {
                "manifest.json", "pwnbox.exe", "pwnbox_darwin_arm64",
                "runtime-win.zip", "runtime-darwin.zip", "update.bsdiff",
            })
            self.assertNotIn("pwnbox-full-setup-0.0.0-win64.exe",
                             {item["name"] for item in items})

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

    def test_platform_packages_are_deterministic(self):
        packager = load_script("make_platform_package_test", "make-platform-package.py")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            app = root / "pwnbox.app" / "Contents" / "MacOS"
            app.mkdir(parents=True)
            (app / "pwnbox").write_bytes(b"app")
            (app / "runtime_darwin_arm64").write_bytes(b"runtime")
            first = root / "first.zip"
            second = root / "second.zip"
            packager.build_app_zip(root / "pwnbox.app", first)
            packager.build_app_zip(root / "pwnbox.app", second)
            self.assertEqual(first.read_bytes(), second.read_bytes())
            packager.verify_package(first, "darwin-arm64")

            linux_app = root / "pwnbox_linux_amd64"
            linux_runtime = root / "runtime_linux_amd64"
            linux_app.write_bytes(b"linux app")
            linux_runtime.write_bytes(b"linux runtime")
            first_tar = root / "first.tar.gz"
            second_tar = root / "second.tar.gz"
            with mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "1"}):
                packager.build_linux_tar(first_tar, "1.2.3", linux_app, linux_runtime)
                packager.build_linux_tar(second_tar, "1.2.3", linux_app, linux_runtime)
            self.assertEqual(first_tar.read_bytes(), second_tar.read_bytes())
            packager.verify_package(first_tar, "linux-amd64")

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


if __name__ == "__main__":
    unittest.main()

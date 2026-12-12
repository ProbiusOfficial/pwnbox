#!/usr/bin/env python3
# -*- coding: utf-8 -*-

import contextlib
import hashlib
import importlib.util
import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import artifact_utils as au  # noqa: E402


def load_script(module_name, filename):
    spec = importlib.util.spec_from_file_location(
        module_name, os.path.join(SCRIPT_DIR, filename)
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


qemu_component = load_script("qemu_component_test", "qemu-component.py")


class QEMUComponentTests(unittest.TestCase):
    platform = "darwin-arm64"
    qemu_version = "9.1.0"
    component_version = "9.1.0-r1"
    source_commit = "a" * 40
    runner = "macos-latest"

    def test_windows_stat_identity_uses_stable_fields(self):
        info = SimpleNamespace(
            st_dev=1,
            st_ino=2,
            st_size=3,
            st_mtime_ns=4,
            st_ctime_ns=5,
        )
        with mock.patch.object(qemu_component.os, "name", "nt"):
            self.assertEqual(qemu_component._stat_identity(info), (3, 4))

    def test_importlib_load_from_repository_root(self):
        root = Path(SCRIPT_DIR).parent
        result = subprocess.run(
            [
                sys.executable,
                "-c",
                "import importlib.util; "
                "s=importlib.util.spec_from_file_location('qc', "
                "'scripts/qemu-component.py'); "
                "m=importlib.util.module_from_spec(s); "
                "s.loader.exec_module(m); "
                "print(','.join(m.SUPPORTED_PLATFORMS))",
            ],
            cwd=root,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            result.stdout.strip(),
            "darwin-amd64,darwin-arm64,linux-amd64",
        )

    @staticmethod
    def _clone(value):
        return json.loads(json.dumps(value))

    @staticmethod
    def _write_json(path, value):
        path = Path(path)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(
            json.dumps(
                value,
                ensure_ascii=False,
                indent=2,
                sort_keys=True,
                allow_nan=False,
            ) + "\n",
            encoding="utf-8",
        )
        path.chmod(0o644)
        return path

    @staticmethod
    def _write_file(path, data, mode):
        path = Path(path)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
        path.chmod(mode)
        return path

    def _fixture(self, root):
        root = Path(root)
        payload = root / "payload"
        members = {
            "qemu/bin/qemu-img": (b"qemu-img", 0o755),
            "qemu/bin/qemu-system-x86_64": (b"qemu-system", 0o755),
            "qemu/lib/libfixture.so.1": (b"fixture-library", 0o640),
            "qemu/share/doc/qemu/LICENSE": (b"license", 0o644),
            "qemu/share/doc/qemu/SOURCE.txt": (b"source-notice", 0o644),
            "qemu/share/qemu/bios-256k.bin": (b"bios-data", 0o644),
        }
        for logical, (data, mode) in members.items():
            self._write_file(payload / logical[len("qemu/"):], data, mode)

        files = [
            {
                "path": path,
                "size": len(members[path][0]),
                "sha256": hashlib.sha256(members[path][0]).hexdigest(),
            }
            for path in sorted(members)
        ]
        notice = "qemu/share/doc/qemu/SOURCE.txt"
        license_path = "qemu/share/doc/qemu/LICENSE"
        metadata = {
            "schema": 1,
            "platform": self.platform,
            "guest": "x86_64",
            "version": self.qemu_version,
            "files": files,
            "source": {
                "type": "fixture",
                "notice": notice,
            },
            "license": {
                "expression": "NOASSERTION",
                "sourceNotice": notice,
                "files": [license_path],
            },
        }
        metadata_path = self._write_json(root / "metadata.json", metadata)
        return {
            "root": root,
            "payload": payload,
            "members": members,
            "metadata": metadata,
            "metadata_path": metadata_path,
        }

    def _arguments(self, fixture, output, lock, component_version=None):
        component_version = component_version or self.component_version
        return [
            "pack",
            "--platform", self.platform,
            "--payload", os.fspath(fixture["payload"]),
            "--metadata", os.fspath(fixture["metadata_path"]),
            "--component-version", component_version,
            "--release-tag", qemu_component.expected_release_tag(
                component_version, self.platform
            ),
            "--source-commit", self.source_commit,
            "--runner", self.runner,
            "--output", os.fspath(output),
            "--lock-entry", os.fspath(lock),
        ]

    def _pack(self, root, fixture=None):
        fixture = fixture or self._fixture(root)
        output = (
            Path(root) / "release" /
            qemu_component.expected_asset(self.component_version, self.platform)
        )
        lock = Path(root) / "state" / "qemu-lock.json"
        stdout = io.StringIO()
        with contextlib.redirect_stdout(stdout):
            qemu_component.main(self._arguments(fixture, output, lock))
        self.assertIn(self.component_version, stdout.getvalue())
        return fixture, output, lock

    def _load_lock(self, path):
        with Path(path).open(encoding="utf-8") as stream:
            return json.load(stream)

    def _lock_entry(self, platform):
        index = qemu_component.SUPPORTED_PLATFORMS.index(platform) + 1
        qemu_version = self.qemu_version
        component_version = f"{qemu_version}-r{index}"
        return {
            "platform": platform,
            "componentVersion": component_version,
            "qemuVersion": qemu_version,
            "releaseTag": qemu_component.expected_release_tag(
                component_version, platform
            ),
            "sourceCommit": self.source_commit,
            "runner": f"runner-{index}",
            "archive": {
                "asset": qemu_component.expected_asset(
                    component_version, platform
                ),
                "size": 1000 + index,
                "sha256": str(index) * 64,
            },
            "metadata": {
                "size": 100 + index,
                "sha256": str(index + 3) * 64,
            },
            "contentSha256": str(index + 6) * 64,
        }

    def _write_lock_entries(self, root):
        result = {}
        for platform in qemu_component.SUPPORTED_PLATFORMS:
            entry = self._lock_entry(platform)
            result[platform] = self._write_json(
                Path(root) / f"{platform}.json", entry
            )
        return result

    def _refresh_archive_lock(self, lock_path, archive):
        lock = self._load_lock(lock_path)
        lock["archive"]["size"] = Path(archive).stat().st_size
        lock["archive"]["sha256"] = au.sha256_file(archive)
        return self._write_json(lock_path, lock)

    def _rewrite_archive(self, source, destination, *, replacements=None,
                         modes=None, symlink=None):
        replacements = replacements or {}
        modes = modes or {}
        source = Path(source)
        destination = Path(destination)
        destination.parent.mkdir(parents=True, exist_ok=True)
        copied = []
        with zipfile.ZipFile(source, "r") as archive:
            for info in archive.infolist():
                data = replacements.get(info.filename, archive.read(info))
                raw_mode = (info.external_attr >> 16) & 0xFFFF
                mode = modes.get(info.filename, stat.S_IMODE(raw_mode))
                copied.append((info.filename, data, mode))

        with au.atomic_zipfile(destination, zipfile.ZIP_DEFLATED, 6) as target:
            for name, data, mode in copied:
                if name == symlink:
                    info = au.zip_info(name, zipfile.ZIP_DEFLATED, mode)
                    info.external_attr = (stat.S_IFLNK | mode) << 16
                    info._compresslevel = 6
                    target.writestr(
                        info,
                        data,
                        compress_type=zipfile.ZIP_DEFLATED,
                        compresslevel=6,
                    )
                else:
                    au.write_zip_bytes(
                        target, data, name, level=6, mode=mode
                    )
        return destination

    def _fragment(self, root, metadata=None, platform=None):
        metadata = metadata or self._fixture(Path(root))["metadata"]
        platform = platform or self.platform
        files = self._clone(metadata["files"])
        fragment = {
            "schema": 1,
            "platform": platform,
            "components": [
                {"id": "runtime"},
                {
                    "id": "qemu",
                    "version": metadata["version"],
                    "size": sum(item["size"] for item in files),
                    "files": files,
                },
                {"id": "kernel"},
                {"id": "image"},
            ],
        }
        return self._write_json(Path(root) / "fragment.json", fragment), fragment

    def test_pack_verify_extract_and_fragment_round_trip(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture, archive, lock_path = self._pack(root / "first", self._fixture(root / "first"))
            lock = self._load_lock(lock_path)

            self.assertEqual(set(lock), qemu_component.LOCK_KEYS)
            self.assertEqual(set(lock["archive"]), qemu_component.ARCHIVE_LOCK_KEYS)
            self.assertEqual(set(lock["metadata"]), qemu_component.METADATA_LOCK_KEYS)
            self.assertEqual(lock["platform"], self.platform)
            self.assertEqual(lock["qemuVersion"], self.qemu_version)
            self.assertEqual(lock["componentVersion"], self.component_version)
            self.assertEqual(
                lock["contentSha256"],
                qemu_component.content_fingerprint(
                    qemu_component.validate_metadata(
                        fixture["metadata"], self.platform
                    )["records"]
                ),
            )

            with contextlib.redirect_stdout(io.StringIO()):
                qemu_component.main([
                    "verify-archive",
                    "--archive", os.fspath(archive),
                    "--lock-entry", os.fspath(lock_path),
                ])

            extracted = root / "extracted" / "component"
            extracted.parent.mkdir(parents=True)
            self._write_file(extracted / "stale", b"stale", 0o644)
            with contextlib.redirect_stdout(io.StringIO()):
                qemu_component.main([
                    "extract",
                    "--archive", os.fspath(archive),
                    "--lock-entry", os.fspath(lock_path),
                    "--output", os.fspath(extracted),
                ])
            self.assertFalse((extracted / "stale").exists())
            self.assertEqual(
                (extracted / "component-metadata.json").read_bytes(),
                fixture["metadata_path"].read_bytes(),
            )
            self.assertEqual(
                stat.S_IMODE((extracted / "component-metadata.json").stat().st_mode),
                0o644,
            )
            for logical, (data, mode) in fixture["members"].items():
                output = extracted / logical
                self.assertEqual(output.read_bytes(), data)
                self.assertEqual(stat.S_IMODE(output.stat().st_mode), mode)

            fragment_path, _fragment = self._fragment(root, fixture["metadata"])
            with contextlib.redirect_stdout(io.StringIO()):
                qemu_component.main([
                    "verify-fragment",
                    "--lock-entry", os.fspath(lock_path),
                    "--metadata", os.fspath(fixture["metadata_path"]),
                    "--fragment", os.fspath(fragment_path),
                ])

            second_fixture = self._fixture(root / "second")
            _second_fixture, second_archive, second_lock = self._pack(
                root / "second", second_fixture
            )
            self.assertEqual(archive.read_bytes(), second_archive.read_bytes())
            self.assertEqual(self._load_lock(lock_path), self._load_lock(second_lock))

    def test_archive_content_tamper_is_rehashed_then_detected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            _fixture, archive, lock_path = self._pack(root)
            lock = self._load_lock(lock_path)
            tampered = root / "tampered" / lock["archive"]["asset"]
            self._rewrite_archive(
                archive,
                tampered,
                replacements={"qemu/share/qemu/bios-256k.bin": b"BIOS-data"},
            )
            self._refresh_archive_lock(lock_path, tampered)
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "成员内容不符"):
                qemu_component.verify_archive(tampered, lock_path)

            preserved = root / "preserved"
            self._write_file(preserved / "sentinel", b"keep", 0o644)
            with self.assertRaises(qemu_component.QEMUComponentError):
                qemu_component.extract_archive(tampered, lock_path, preserved)
            self.assertEqual((preserved / "sentinel").read_bytes(), b"keep")

            changed = bytearray(tampered.read_bytes())
            changed[len(changed) // 2] ^= 1
            tampered.write_bytes(changed)
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "archive SHA256"):
                qemu_component.verify_archive(tampered, lock_path)

    def test_archive_rejects_extra_and_traversal_members(self):
        for case in ("extra", "traversal"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                _fixture, archive, lock_path = self._pack(root)
                lock = self._load_lock(lock_path)
                bad = root / "bad" / lock["archive"]["asset"]
                bad.parent.mkdir(parents=True)
                shutil_copy = bad.write_bytes(archive.read_bytes())
                self.assertGreater(shutil_copy, 0)
                with zipfile.ZipFile(bad, "a") as output:
                    name = (
                        "qemu/share/qemu/extra.bin"
                        if case == "extra" else "../escape"
                    )
                    info = zipfile.ZipInfo(name, date_time=au.FIXED_ZIP_TIME)
                    info.create_system = 3
                    info.compress_type = zipfile.ZIP_DEFLATED
                    info.external_attr = (stat.S_IFREG | 0o644) << 16
                    output.writestr(info, b"extra", compress_type=zipfile.ZIP_DEFLATED)
                self._refresh_archive_lock(lock_path, bad)
                pattern = "成员集不符" if case == "extra" else "规范相对路径"
                with self.assertRaisesRegex(qemu_component.QEMUComponentError, pattern):
                    qemu_component.verify_archive(bad, lock_path)

    def test_archive_rejects_mode_and_symlink_members(self):
        for case in ("mode", "symlink"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                _fixture, archive, lock_path = self._pack(root)
                lock = self._load_lock(lock_path)
                bad = root / "bad" / lock["archive"]["asset"]
                if case == "mode":
                    self._rewrite_archive(
                        archive,
                        bad,
                        modes={"qemu/bin/qemu-system-x86_64": 0o644},
                    )
                else:
                    self._rewrite_archive(
                        archive,
                        bad,
                        symlink="qemu/share/qemu/bios-256k.bin",
                    )
                self._refresh_archive_lock(lock_path, bad)
                pattern = "执行位" if case == "mode" else "regular file"
                with self.assertRaisesRegex(qemu_component.QEMUComponentError, pattern):
                    qemu_component.verify_archive(bad, lock_path)

    def test_pack_rejects_payload_extra_missing_symlink_and_case_conflict(self):
        cases = ("extra", "missing", "symlink", "case")
        for case in cases:
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                fixture = self._fixture(root)
                bios = fixture["payload"] / "share/qemu/bios-256k.bin"
                if case == "extra":
                    self._write_file(
                        fixture["payload"] / "share/qemu/extra.bin", b"extra", 0o644
                    )
                elif case == "missing":
                    bios.unlink()
                elif case == "symlink":
                    bios.unlink()
                    try:
                        os.symlink(
                            fixture["payload"] / "share/doc/qemu/LICENSE", bios
                        )
                    except OSError:
                        self.skipTest("当前平台不允许创建 symlink")
                else:
                    self._write_file(
                        fixture["payload"] / "share/qemu/BIOS-256k.bin",
                        b"case",
                        0o644,
                    )
                output = root / "release" / qemu_component.expected_asset(
                    self.component_version, self.platform
                )
                lock = root / "lock.json"
                with self.assertRaises(qemu_component.QEMUComponentError):
                    qemu_component.pack_component(
                        self.platform,
                        fixture["payload"],
                        fixture["metadata_path"],
                        self.component_version,
                        qemu_component.expected_release_tag(
                            self.component_version, self.platform
                        ),
                        self.source_commit,
                        self.runner,
                        output,
                        lock,
                    )
                self.assertFalse(output.exists())

    def test_lock_exact_schema_and_version_matching(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture, archive, lock_path = self._pack(root)
            original = self._load_lock(lock_path)

            bad_documents = {}
            extra = self._clone(original)
            extra["extra"] = True
            bad_documents["extra key"] = extra
            nested_extra = self._clone(original)
            nested_extra["archive"]["extra"] = True
            bad_documents["nested extra"] = nested_extra
            uppercase = self._clone(original)
            uppercase["archive"]["sha256"] = uppercase["archive"]["sha256"].upper()
            bad_documents["uppercase sha"] = uppercase
            boolean_size = self._clone(original)
            boolean_size["metadata"]["size"] = True
            bad_documents["boolean size"] = boolean_size
            bad_tag = self._clone(original)
            bad_tag["releaseTag"] = "wrong"
            bad_documents["tag"] = bad_tag
            uppercase_commit = self._clone(original)
            uppercase_commit["sourceCommit"] = "A" * 40
            bad_documents["uppercase commit"] = uppercase_commit

            for label, document in bad_documents.items():
                with self.subTest(case=label):
                    self._write_json(lock_path, document)
                    with self.assertRaises(qemu_component.QEMUComponentError):
                        qemu_component.verify_archive(archive, lock_path)

            wrong_output = root / "wrong" / qemu_component.expected_asset(
                "9.1.1-r1", self.platform
            )
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "metadata.version"):
                qemu_component.pack_component(
                    self.platform,
                    fixture["payload"],
                    fixture["metadata_path"],
                    "9.1.1-r1",
                    qemu_component.expected_release_tag("9.1.1-r1", self.platform),
                    self.source_commit,
                    self.runner,
                    wrong_output,
                    root / "wrong-lock.json",
                )

    def test_assemble_and_select_lock_round_trip(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            entries = self._write_lock_entries(root / "entries")
            total_path = root / "scripts" / "qemu-components.lock.json"
            arguments = ["assemble-lock"]
            for platform in reversed(qemu_component.SUPPORTED_PLATFORMS):
                arguments.extend(["--entry", os.fspath(entries[platform])])
            arguments.extend(["--output", os.fspath(total_path)])
            with contextlib.redirect_stdout(io.StringIO()):
                qemu_component.main(arguments)

            total = self._load_lock(total_path)
            self.assertEqual(set(total), qemu_component.TOTAL_LOCK_KEYS)
            self.assertEqual(total["schema"], 1)
            self.assertEqual(total["component"], "qemu")
            self.assertEqual(
                list(total["platforms"]),
                list(qemu_component.SUPPORTED_PLATFORMS),
            )
            self.assertEqual(qemu_component.validate_total_lock(total), total)
            self.assertEqual(stat.S_IMODE(total_path.stat().st_mode), 0o644)

            for platform in qemu_component.SUPPORTED_PLATFORMS:
                with self.subTest(platform=platform):
                    selected = root / "selected" / f"{platform}.json"
                    with contextlib.redirect_stdout(io.StringIO()):
                        qemu_component.main([
                            "select-lock",
                            "--lock", os.fspath(total_path),
                            "--platform", platform,
                            "--output", os.fspath(selected),
                        ])
                    self.assertEqual(
                        self._load_lock(selected),
                        self._load_lock(entries[platform]),
                    )
                    self.assertEqual(
                        qemu_component.validate_lock(self._load_lock(selected)),
                        self._load_lock(entries[platform]),
                    )
                    self.assertEqual(stat.S_IMODE(selected.stat().st_mode), 0o644)

    def test_total_lock_rejects_platform_shape_and_key_value_mismatch(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            entry_paths = self._write_lock_entries(root / "entries")
            valid = {
                "schema": 1,
                "component": "qemu",
                "platforms": {
                    platform: self._load_lock(entry_paths[platform])
                    for platform in qemu_component.SUPPORTED_PLATFORMS
                },
            }

            missing = self._clone(valid)
            missing["platforms"].pop("linux-amd64")
            extra = self._clone(valid)
            extra["platforms"]["windows-amd64"] = self._clone(
                extra["platforms"]["darwin-amd64"]
            )
            mismatch = self._clone(valid)
            mismatch["platforms"]["darwin-amd64"] = self._clone(
                mismatch["platforms"]["darwin-arm64"]
            )
            top_extra = self._clone(valid)
            top_extra["extra"] = True

            cases = {
                "missing platform": (missing, "platforms"),
                "extra platform": (extra, "platforms"),
                "key/value mismatch": (mismatch, "key/value"),
                "top extra": (top_extra, "字段不符"),
            }
            for label, (document, pattern) in cases.items():
                with self.subTest(case=label):
                    with self.assertRaisesRegex(
                            qemu_component.QEMUComponentError, pattern):
                        qemu_component.validate_total_lock(document)

            invalid_path = self._write_json(root / "invalid.json", top_extra)
            selected = self._write_file(
                root / "selected.json", b"original", 0o644
            )
            with self.assertRaises(qemu_component.QEMUComponentError):
                qemu_component.select_lock(
                    invalid_path, "darwin-amd64", selected
                )
            self.assertEqual(selected.read_bytes(), b"original")

    def test_assemble_lock_rejects_duplicate_entries_and_path_alias(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            entries = self._write_lock_entries(root / "entries")
            output = self._write_file(root / "total.json", b"original", 0o644)
            ordered = [entries[platform] for platform in qemu_component.SUPPORTED_PLATFORMS]

            duplicate_path = [ordered[0], ordered[0], ordered[1]]
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "重复"):
                qemu_component.assemble_lock(duplicate_path, output)
            self.assertEqual(output.read_bytes(), b"original")

            duplicate_platform_path = self._write_json(
                root / "duplicate-platform.json",
                self._load_lock(ordered[0]),
            )
            duplicate_platform = [
                ordered[0], duplicate_platform_path, ordered[1]
            ]
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "platform 重复"):
                qemu_component.assemble_lock(duplicate_platform, output)
            self.assertEqual(output.read_bytes(), b"original")

            for paths in (ordered[:2], ordered + [ordered[0]]):
                with self.subTest(count=len(paths)):
                    with self.assertRaisesRegex(
                            qemu_component.QEMUComponentError, "恰含三个"):
                        qemu_component.assemble_lock(paths, output)

            original_entry = ordered[0].read_bytes()
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "同一文件"):
                qemu_component.assemble_lock(ordered, ordered[0])
            self.assertEqual(ordered[0].read_bytes(), original_entry)

            valid_total = root / "valid-total.json"
            qemu_component.assemble_lock(ordered, valid_total)
            with self.assertRaisesRegex(
                    qemu_component.QEMUComponentError, "同一文件"):
                qemu_component.select_lock(valid_total, "darwin-amd64", valid_total)

    def test_total_lock_rejects_duplicate_json_keys(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            entries = self._write_lock_entries(root / "entries")
            platforms = {
                platform: self._load_lock(entries[platform])
                for platform in qemu_component.SUPPORTED_PLATFORMS
            }
            platforms_json = json.dumps(
                platforms, ensure_ascii=False, separators=(",", ":")
            )
            duplicate_top = (
                '{"schema":1,"schema":1,"component":"qemu",'
                f'"platforms":{platforms_json}}}'
            )
            first = qemu_component.SUPPORTED_PLATFORMS[0]
            first_json = json.dumps(
                platforms[first], ensure_ascii=False, separators=(",", ":")
            )
            remaining_json = ",".join(
                json.dumps(platform) + ":" + json.dumps(
                    platforms[platform], ensure_ascii=False, separators=(",", ":")
                )
                for platform in qemu_component.SUPPORTED_PLATFORMS[1:]
            )
            duplicate_platform = (
                '{"schema":1,"component":"qemu","platforms":{'
                + json.dumps(first) + ":" + first_json + ","
                + json.dumps(first) + ":" + first_json + ","
                + remaining_json + "}}"
            )

            for label, text in (
                    ("top", duplicate_top),
                    ("platform", duplicate_platform)):
                with self.subTest(case=label):
                    path = self._write_file(
                        root / f"duplicate-{label}.json",
                        text.encode("utf-8"),
                        0o644,
                    )
                    with self.assertRaisesRegex(
                            qemu_component.QEMUComponentError, "重复字段"):
                        qemu_component.load_total_lock(path)

    def test_fragment_rejects_file_size_and_version_mismatch(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture, _archive, lock_path = self._pack(root)
            fragment_path, fragment = self._fragment(root, fixture["metadata"])

            cases = {}
            wrong_version = self._clone(fragment)
            wrong_version["components"][1]["version"] = "9.1.1"
            cases["version"] = wrong_version
            wrong_size = self._clone(fragment)
            wrong_size["components"][1]["size"] += 1
            cases["size"] = wrong_size
            wrong_file = self._clone(fragment)
            wrong_file["components"][1]["files"][0]["sha256"] = "0" * 64
            cases["files"] = wrong_file
            wrong_platform = self._clone(fragment)
            wrong_platform["platform"] = "linux-amd64"
            cases["platform"] = wrong_platform

            for label, document in cases.items():
                with self.subTest(case=label):
                    self._write_json(fragment_path, document)
                    with self.assertRaises(qemu_component.QEMUComponentError):
                        qemu_component.verify_fragment(
                            lock_path,
                            fixture["metadata_path"],
                            fragment_path,
                        )


if __name__ == "__main__":
    unittest.main()

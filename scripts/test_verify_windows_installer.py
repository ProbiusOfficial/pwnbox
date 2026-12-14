#!/usr/bin/env python3
# -*- coding: utf-8 -*-

import contextlib
import copy
import hashlib
import importlib.util
import io
import json
import os
import stat
import struct
import sys
import tempfile
import unittest
import zipfile
from collections import OrderedDict
from pathlib import Path

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import artifact_utils as au  # noqa: E402


def load_script(module_name, filename):
    spec = importlib.util.spec_from_file_location(module_name, os.path.join(SCRIPT_DIR, filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


verifier = load_script("verify_windows_installer_test", "verify-windows-installer.py")


def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def write_bytes(path, data, mode=0o644):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    path.chmod(mode)
    return path


def file_record(path, data):
    return {"path": path, "size": len(data), "sha256": sha256_bytes(data)}


class WindowsInstallerVerifierTests(unittest.TestCase):
    def _write_component(self, root, component_id, members, kind="zip", platforms=None):
        root = Path(root)
        if kind == "zip":
            archive_path = root / (component_id + ".zip")
            with au.atomic_zipfile(archive_path, zipfile.ZIP_DEFLATED, 6) as archive:
                for name in sorted(members):
                    au.write_zip_bytes(archive, members[name], name)
            records = [file_record(name, members[name]) for name in sorted(members)]
            return {
                "id": component_id,
                "version": "fixture-1",
                "kind": "zip",
                "asset": archive_path.name,
                "size": archive_path.stat().st_size,
                "sha256": au.sha256_file(archive_path),
                "platforms": platforms or ["windows-amd64"],
                "files": records,
            }

        name, data = next(iter(members.items()))
        source = write_bytes(root / name, data)
        digest = sha256_bytes(data)
        return {
            "id": component_id,
            "version": "fixture-1",
            "kind": "file",
            "asset": source.name,
            "source": os.fspath(source),
            "size": len(data),
            "sha256": digest,
            "platforms": platforms or ["windows-amd64"],
            "files": [{
                "path": "materialized/nested/" + name,
                "size": len(data),
                "sha256": digest,
            }],
        }

    def _manifest(self, root, app, components):
        app_node = {
            "version": "fixture-1",
            "asset": "pwnbox.exe",
            "size": len(app),
            "sha256": sha256_bytes(app),
            "patches": [],
        }
        windows = {"app": app_node, "components": copy.deepcopy(components)}
        return {
            "schema": 4,
            "generated": "fixture",
            "app": copy.deepcopy(app_node),
            "components": copy.deepcopy(components),
            "channels": {"windows-amd64": windows},
        }

    @staticmethod
    def _write_raw_member(archive, name, data, mode=0o644, file_type=stat.S_IFREG):
        info = zipfile.ZipInfo(name, date_time=au.FIXED_ZIP_TIME)
        info.create_system = 3
        info.compress_type = zipfile.ZIP_DEFLATED
        info.external_attr = (file_type | mode) << 16
        info._compresslevel = 6
        archive.writestr(
            info, data, compress_type=zipfile.ZIP_DEFLATED, compresslevel=6
        )

    def _build_payload(self, root, members, special=None, duplicate=None):
        payload = Path(root) / "payload.zip"
        with au.atomic_zipfile(payload, zipfile.ZIP_DEFLATED, 6) as archive:
            for name in sorted(members):
                data = members[name]
                file_type = stat.S_IFLNK if special == name else stat.S_IFREG
                self._write_raw_member(archive, name, data, 0o777 if special == name else 0o644, file_type)
                if duplicate == name:
                    self._write_raw_member(archive, name, data)
        return payload

    def _write_manifest(self, path, manifest):
        path = Path(path)
        path.write_text(
            json.dumps(manifest, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        return path

    def _assemble(self, root, app, payload, manifest, bundle=True):
        root = Path(root)
        installer = root / "pwnbox-full-setup-fixture-win64.exe"
        marker = verifier.MARKER + str(len(app)).encode("ascii") + b"\n"
        installer.write_bytes(app + payload.read_bytes() + marker)

        if bundle:
            manifest["channels"]["windows-amd64"]["bundles"] = {
                "full": {
                    "version": "fixture-1",
                    "asset": installer.name,
                    "size": installer.stat().st_size,
                    "sha256": au.sha256_file(installer),
                    "format": "exe",
                    "updateMode": "manual",
                    "includes": ["app", "runtime", "qemu", "kernel", "image"],
                }
            }
        self._write_manifest(root / "manifest.json", manifest)
        return installer

    def _fixture(self, root):
        root = Path(root)
        license_dir = root / "repo"
        write_bytes(license_dir / "LICENSE", b"fixture license\n")
        write_bytes(license_dir / "NOTICE", b"fixture notice\n")

        # Keep the fixture prefix below ten bytes so marker scanning also
        # covers the one-digit offset form.
        app = b"MZ"
        runtime_data = b"runtime fixture"
        qemu_data = b"qemu fixture"
        initramfs_data = b"initramfs fixture"
        kernel_data = b"kernel fixture"
        image_data = b"image fixture"

        runtime = self._write_component(
            root / "components", "runtime",
            {"runtime_windows_amd64.exe": runtime_data},
        )
        qemu = self._write_component(
            root / "components", "qemu",
            {"qemu/bin/qemu-system-x86_64.exe": qemu_data},
        )
        kernel = self._write_component(
            root / "components", "kernel",
            {
                "initramfs/initramfs-fixture.img": initramfs_data,
                "kernels/current": b"current\n",
                "kernels/vmlinuz-fixture": kernel_data,
            },
        )
        image = self._write_component(
            root / "components", "image",
            {"fixture.oci.tar": image_data},
            kind="file",
        )
        components = [runtime, qemu, kernel, image]
        manifest = self._manifest(root, app, components)
        payload_members = OrderedDict([
            ("LICENSE", (license_dir / "LICENSE").read_bytes()),
            ("NOTICE", (license_dir / "NOTICE").read_bytes()),
            ("assets/fixture.oci.tar", image_data),
            ("assets/initramfs-fixture.img", initramfs_data),
            ("assets/vmlinuz-fixture", kernel_data),
            ("pwnbox.exe", app),
            ("qemu/bin/qemu-system-x86_64.exe", qemu_data),
            ("runtime_windows_amd64.exe", runtime_data),
        ])
        payload = self._build_payload(root, payload_members)
        installer = self._assemble(root, app, payload, manifest)
        return {
            "root": root,
            "app": app,
            "license_dir": license_dir,
            "manifest": manifest,
            "manifest_path": root / "manifest.json",
            "installer": installer,
            "payload_members": payload_members,
        }

    def _rewrite_fixture(self, fixture, members=None, special=None, duplicate=None):
        payload = self._build_payload(
            fixture["root"], members or fixture["payload_members"],
            special=special, duplicate=duplicate,
        )
        fixture["installer"] = self._assemble(
            fixture["root"], fixture["app"], payload, fixture["manifest"]
        )
        fixture["manifest_path"] = fixture["root"] / "manifest.json"
        return fixture

    def _verify(self, fixture, **kwargs):
        return verifier.verify_installer(
            fixture["installer"], fixture["manifest_path"],
            license_dir=fixture["license_dir"], **kwargs
        )

    def test_success_reports_offset_counts_crc_and_sha_evidence(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            report = self._verify(fixture)
            self.assertEqual(report["status"], "ok")
            self.assertEqual(report["payload_offset"], len(fixture["app"]))
            self.assertEqual(report["prefix_sha256"], sha256_bytes(fixture["app"]))
            self.assertEqual(report["prefix_manifest_sha256"], sha256_bytes(fixture["app"]))
            self.assertEqual(report["zip_entry_count"], 8)
            self.assertEqual(report["zip_central_directory_entries"], 8)
            self.assertEqual(report["category_counts"], {
                "app": 1, "runtime": 1, "qemu": 1, "kernel": 2,
                "image": 1, "license": 2,
            })
            self.assertEqual(report["crc"], "ok")
            self.assertEqual(report["bundle_manifest_match"], True)
            self.assertEqual(len(report["members"]), 8)
            for key in (
                "installer_sha256", "manifest_sha256", "payload_zip_sha256",
                "member_evidence_sha256",
            ):
                self.assertRegex(report[key], r"^[0-9a-f]{64}$")

            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                result = verifier.main([
                    "--installer", os.fspath(fixture["installer"]),
                    "--manifest", os.fspath(fixture["manifest_path"]),
                    "--license-dir", os.fspath(fixture["license_dir"]),
                    "--json",
                ])
            self.assertEqual(result, 0)
            printed = json.loads(output.getvalue())
            self.assertEqual(printed["payload_offset"], len(fixture["app"]))
            self.assertIn("member_evidence_sha256", printed)

    def test_marker_offset_must_equal_slim_prefix_size(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            data = fixture["installer"].read_bytes()
            old = verifier.MARKER + str(len(fixture["app"])).encode("ascii") + b"\n"
            new = verifier.MARKER + str(len(fixture["app"]) + 1).encode("ascii") + b"\n"
            self.assertTrue(data.endswith(old))
            fixture["installer"].write_bytes(data[:-len(old)] + new)
            with self.assertRaisesRegex(verifier.VerificationError, "offset"):
                self._verify(fixture)

    def test_prefix_hash_and_optional_slim_are_checked(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            changed = bytearray(fixture["installer"].read_bytes())
            changed[0] ^= 0x01
            fixture["installer"].write_bytes(changed)
            with self.assertRaisesRegex(verifier.VerificationError, "前缀 SHA256"):
                self._verify(fixture)

            # Restore a valid installer and provide the exact slim artifact.
            fixture = self._fixture(Path(temporary) / "valid")
            slim = Path(temporary) / "slim.exe"
            slim.write_bytes(fixture["app"])
            report = self._verify(fixture, slim=slim)
            self.assertEqual(report["prefix_comparison"], "byte-for-byte+sha256")
            self.assertEqual(report["slim_sha256"], sha256_bytes(fixture["app"]))

    def test_missing_member_is_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            members = OrderedDict(fixture["payload_members"])
            del members["NOTICE"]
            self._rewrite_fixture(fixture, members=members)
            with self.assertRaisesRegex(verifier.VerificationError, "缺少"):
                self._verify(fixture)

    def test_extra_member_is_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            members = OrderedDict(fixture["payload_members"])
            members["assets/not-in-manifest.bin"] = b"extra"
            self._rewrite_fixture(fixture, members=members)
            with self.assertRaisesRegex(verifier.VerificationError, "清单外"):
                self._verify(fixture)

    def test_bad_member_sha_is_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            members = OrderedDict(fixture["payload_members"])
            members["qemu/bin/qemu-system-x86_64.exe"] = b"tampered!!!!"
            self._rewrite_fixture(fixture, members=members)
            with self.assertRaisesRegex(verifier.VerificationError, "SHA256 不符"):
                self._verify(fixture)

    @staticmethod
    def _flip_first_compressed_byte(payload, member_name):
        with zipfile.ZipFile(payload, "r") as archive:
            info = archive.getinfo(member_name)
        with Path(payload).open("r+b") as stream:
            stream.seek(info.header_offset)
            header = stream.read(30)
            fields = struct.unpack("<4s5H3L2H", header)
            if fields[0] != b"PK\x03\x04":
                raise AssertionError("fixture local header missing")
            data_start = info.header_offset + 30 + fields[9] + fields[10]
            stream.seek(data_start)
            first = stream.read(1)
            if len(first) != 1:
                raise AssertionError("fixture compressed data missing")
            stream.seek(data_start)
            stream.write(bytes([first[0] ^ 0x80]))

    def test_bad_compressed_member_fails_crc(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            payload = Path(fixture["root"]) / "payload.zip"
            self._flip_first_compressed_byte(payload, "qemu/bin/qemu-system-x86_64.exe")
            fixture["installer"] = self._assemble(
                fixture["root"], fixture["app"], payload, fixture["manifest"]
            )
            with self.assertRaisesRegex(verifier.VerificationError, "testzip/CRC"):
                self._verify(fixture)

    def test_duplicate_and_case_conflict_are_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            self._rewrite_fixture(
                fixture, duplicate="runtime_windows_amd64.exe"
            )
            with self.assertRaisesRegex(verifier.VerificationError, "重复"):
                self._verify(fixture)

            fixture = self._fixture(Path(temporary) / "case")
            members = OrderedDict(fixture["payload_members"])
            members["RUNTIME_WINDOWS_AMD64.EXE"] = b"case alias"
            self._rewrite_fixture(fixture, members=members)
            with self.assertRaisesRegex(verifier.VerificationError, "大小写/NFC 冲突"):
                self._verify(fixture)

    def test_nfc_backslash_traversal_and_absolute_names_are_rejected(self):
        cases = {
            "nfc": "qemu/bin/e\u0301",
            "backslash": r"qemu\bin\qemu.exe",
            "traversal": "../escape",
            "absolute": "/escape",
        }
        for label, unsafe_name in cases.items():
            with self.subTest(case=label), tempfile.TemporaryDirectory() as temporary:
                fixture = self._fixture(Path(temporary))
                members = OrderedDict(fixture["payload_members"])
                if label == "nfc":
                    members["qemu/bin/é"] = b"one"
                members[unsafe_name] = b"unsafe"
                self._rewrite_fixture(fixture, members=members)
                with self.assertRaises(verifier.VerificationError):
                    self._verify(fixture)

    def test_symlink_and_special_members_are_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            fixture = self._fixture(Path(temporary))
            self._rewrite_fixture(
                fixture, special="qemu/bin/qemu-system-x86_64.exe"
            )
            with self.assertRaisesRegex(verifier.VerificationError, "regular file"):
                self._verify(fixture)

            fixture = self._fixture(Path(temporary) / "special")
            payload = Path(fixture["root"]) / "payload.zip"
            with zipfile.ZipFile(payload, "a") as archive:
                info = zipfile.ZipInfo("qemu/bin/fifo")
                info.create_system = 3
                info.external_attr = (stat.S_IFIFO | 0o644) << 16
                archive.writestr(info, b"fifo")
            # The append above leaves the existing marker stale; rebuild the
            # installer while retaining the special member.
            special_members = OrderedDict(fixture["payload_members"])
            special_members["qemu/bin/fifo"] = b"fifo"
            self._rewrite_fixture(
                fixture, members=special_members, special="qemu/bin/fifo"
            )
            # _build_payload creates symlinks for special=; replace its mode
            # with FIFO in a dedicated rewrite below.
            payload = Path(fixture["root"]) / "payload.zip"
            with au.atomic_zipfile(payload, zipfile.ZIP_DEFLATED, 6) as archive:
                for name in sorted(special_members):
                    info = au.zip_info(name, zipfile.ZIP_DEFLATED, 0o644)
                    if name == "qemu/bin/fifo":
                        info.external_attr = (stat.S_IFIFO | 0o644) << 16
                    archive.writestr(
                        info, special_members[name],
                        compress_type=zipfile.ZIP_DEFLATED, compresslevel=6,
                    )
            fixture["installer"] = self._assemble(
                fixture["root"], fixture["app"], payload, fixture["manifest"]
            )
            with self.assertRaisesRegex(verifier.VerificationError, "regular file"):
                self._verify(fixture)


if __name__ == "__main__":
    unittest.main()

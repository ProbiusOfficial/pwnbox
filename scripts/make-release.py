#!/usr/bin/env python3
"""把"一个 685 MB 全量 zip"拆成 app + 4 个独立组件（manifest schema 4）。

全量包 717 MB，其中镜像 546 MB + qemu 170 MB 几乎不变，却每次都要整包重下。
这个脚本把发布物拆成可单独缓存/更新的资产：

    pwnbox.exe                                    app 本体（差分补丁单独发）
    pwnbox-runtime-<ver>-win64.zip                runtime_windows_amd64.exe
    pwnbox-qemu-<ver>-win64.zip                   qemu/（安全去除重复固件后的文件集）
    pwnbox-kernel-<ver>.zip                       initramfs + vmlinuz + kernels/current
    pwnbox-pwn-ubuntu24.oci.tar                   镜像（546 MB，不复制，只登记）
    manifest.json                                 schema 4，顶层保留 Windows 兼容镜像

用法：
    python scripts/make-release.py --version 0.1.1
    python scripts/make-release.py --version 0.1.1 --from 0.1.0 --from-exe dist/old-0.1.0-pwnbox.exe
    python scripts/make-release.py --version 0.1.1 --only app        # 只动 app 节点与补丁
    python scripts/make-release.py --version 0.1.1 --force           # 无视缓存重打

组件状态缓存位于 out/state/.release-state.json；源文件哈希缓存位于
out/state/.hash-cache.json。组件复用键包含内容指纹、目标平台/架构和压缩选项，
不会把不同构建通道的产物误当成同一个缓存项。
"""

import argparse
import copy
import hashlib
import os
import re
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import artifact_utils as au  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
OUTDIR = paths.COMPONENTS
VERSIONS_FILE = os.path.join(ROOT, "scripts", "components.json")
MANIFEST_PATH = os.path.join(OUTDIR, "manifest.json")
STATE_PATH = os.path.join(paths.STATE, ".release-state.json")

SCHEMA = 4
APP_ASSET = "pwnbox.exe"
IMAGE_NAME = "pwnbox-pwn-ubuntu24.oci.tar"
ZIP_LEVEL = 6
STORE_EXT = (".img", ".tar", ".zst", ".gz", ".xz", ".7z", ".zip")
KERNEL_POINTER = "kernels/current"
STATE_SCHEMA = 2
TARGET_PLATFORM = "windows"
TARGET_ARCH = "amd64"
SHARED_GUEST_PLATFORMS = [
    "windows-amd64", "windows-arm64",
    "darwin-amd64", "darwin-arm64",
    "linux-amd64", "linux-arm64",
]


# ---------- 基础工具 ----------


def sha256(path):
    """与客户端校验一致的分块 SHA256。"""
    return au.sha256_file(path)


def file_sha256(path, cache):
    """使用目标上下文明确的持久哈希缓存。"""
    return au.cached_sha256(
        path,
        cache,
        root=ROOT,
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )


def load_json(path, default):
    value = au.read_json(path, default)
    if value is default and os.path.isfile(path):
        print(f"      ! {path} 读取失败，按空处理")
    return value


def write_json(path, obj):
    au.atomic_write_json(path, obj)


def human(n):
    return paths.human(n)


def release_timestamp():
    raw = os.environ.get("SOURCE_DATE_EPOCH", "").strip()
    if not raw:
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    try:
        epoch = int(raw)
    except ValueError:
        raise SystemExit("SOURCE_DATE_EPOCH 必须是整数 Unix 时间戳")
    if epoch < 0:
        raise SystemExit("SOURCE_DATE_EPOCH 不能为负数")
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(epoch))


def walk_sorted(base):
    """按相对路径稳定遍历，供旧调用方和组件条目生成复用。"""
    return au.iter_files(base)


# ---------- 组件定义 ----------


def kernel_pointer_text(kver):
    """6.12-lts-r1 → 6.12-lts（内核目录里这个值是纯版本，不带 -rN 修订号）。"""
    return re.sub(r"-r\d+$", "", kver)


def runtime_entries(cache):
    full = os.path.join(SRC, "runtime_windows_amd64.exe")
    if not os.path.isfile(full):
        sys.exit("缺少 " + full)
    repo_bin = os.path.join(ROOT, "runtime", "runtime_windows_amd64.exe")
    if os.path.isfile(repo_bin):
        a, b = os.path.getsize(repo_bin), os.path.getsize(full)
        if a != b:
            print(f"      ! runtime 与 sandbox 不同步：runtime/={human(a)}，"
                  f"sandbox={human(b)}（清单按 sandbox 这份登记）")
    return [{
        "arc": "runtime_windows_amd64.exe",
        "src": full,
        "text": None,
        "size": os.path.getsize(full),
        "sha256": file_sha256(full, cache),
    }]


def qemu_entries(cache, verbose=True):
    base = os.path.join(SRC, "qemu")
    if not os.path.isdir(base):
        sys.exit("缺少 " + base)
    entries = []
    for full, rel in walk_sorted(base):
        entries.append({
            "arc": "qemu/" + rel,
            "src": full,
            "text": None,
            "size": os.path.getsize(full),
            "sha256": file_sha256(full, cache),
        })
    entries, removed = au.deduplicate_qemu_share(entries)
    if verbose:
        if removed:
            print(f"      QEMU 固件去重：移除 {len(removed)} 个嵌套重复项；"
                  "qemu/share 根目录及独有文件全部保留")
        print(f"      qemu/{len(entries)} 个文件 "
              f"{human(sum(e['size'] for e in entries))}")
    return entries


def kernel_entries(kver, cache):
    assets = os.path.join(SRC, "assets")
    specs = [
        ("initramfs-6.12-lts-amd64.img", "initramfs/initramfs-6.12-lts-amd64.img"),
        ("initramfs-6.12-lts-amd64.img.build-version",
         "initramfs/initramfs-6.12-lts-amd64.img.build-version"),
        ("vmlinuz-6.12-lts-amd64", "kernels/vmlinuz-6.12-lts-amd64"),
        ("vmlinuz-6.12-lts.info", "kernels/vmlinuz-6.12-lts.info"),
    ]
    entries = []
    for name, arc in specs:
        full = os.path.join(assets, name)
        if not os.path.isfile(full):
            sys.exit("缺少 " + full)
        entries.append({
            "arc": arc,
            "src": full,
            "text": None,
            "size": os.path.getsize(full),
            "sha256": file_sha256(full, cache),
        })
    text = kernel_pointer_text(kver).encode("utf-8")
    entries.append({
        "arc": KERNEL_POINTER,
        "src": None,
        "text": text,
        "size": len(text),
        "sha256": hashlib.sha256(text).hexdigest(),
    })
    entries.sort(key=lambda e: e["arc"])
    return entries


def fingerprint(entries):
    return au.fingerprint_entries(entries)


def manifest_files(entries):
    return [{"path": e["arc"], "size": e["size"], "sha256": e["sha256"]}
            for e in sorted(entries, key=lambda x: x["arc"])]


def build_zip(asset, entries):
    """以固定元数据和临时文件写 ZIP，返回 (size, sha256)。"""
    path = au.safe_join(OUTDIR, asset)
    seen = set()
    ordered = sorted(entries, key=lambda e: au.normalize_rel(e["arc"]))
    with au.atomic_zipfile(path, zipfile.ZIP_DEFLATED, ZIP_LEVEL) as archive:
        for entry in ordered:
            arc = au.normalize_rel(entry["arc"])
            if arc in seen:
                raise ValueError("ZIP 条目重复: " + arc)
            seen.add(arc)
            if entry.get("text") is not None:
                au.write_zip_bytes(archive, entry["text"], arc,
                                   level=ZIP_LEVEL, stored=False)
            else:
                stored = arc.lower().endswith(STORE_EXT)
                au.write_zip_file(archive, entry["src"], arc,
                                  level=ZIP_LEVEL, stored=stored)
    return os.path.getsize(path), sha256(path)


# ---------- 单个组件的处理 ----------


def _component_cache_key(cid, version, content, asset):
    return au.artifact_key(
        "component:" + cid,
        {"version": version, "content": content, "asset": asset},
        options={"compression": "deflate-or-store", "level": ZIP_LEVEL,
                 "format": "fixed-zip-v3"},
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )


def _output_record_matches(path, record):
    if not isinstance(record, dict) or not os.path.isfile(path):
        return False
    if record.get("size") != os.path.getsize(path):
        return False
    st = os.stat(path)
    old_mtime = record.get("output_mtime_ns")
    old_ctime = record.get("output_ctime_ns")
    now_mtime = int(getattr(st, "st_mtime_ns", int(st.st_mtime * 1e9)))
    now_ctime = int(getattr(st, "st_ctime_ns", int(st.st_ctime * 1e9)))
    if old_mtime == now_mtime and old_ctime == now_ctime:
        return True
    return record.get("sha256", "").lower() == sha256(path).lower()


def component_state_ok(state, cid, version, content, asset, entries):
    """判断能否复用已有 zip：版本、内容、目标上下文和输出记录必须一致。"""
    prev = state.get(cid)
    if not isinstance(prev, dict):
        return False
    if (state.get("_platform") != TARGET_PLATFORM or
            state.get("_arch") != TARGET_ARCH or
            prev.get("platform") != TARGET_PLATFORM or
            prev.get("arch") != TARGET_ARCH):
        return False
    if prev.get("version") != version or prev.get("content") != content:
        return False
    if prev.get("asset") != asset:
        return False
    if prev.get("cache_key") != _component_cache_key(cid, version, content, asset):
        return False
    path = au.safe_join(OUTDIR, asset)
    if not _output_record_matches(path, prev):
        return False
    return prev.get("files") == manifest_files(entries)


def process_component(cid, version, tier, required, kind, target,
                      asset, entries, cache, state, force, ts):
    """打包或复用，返回 (manifest 节点, 状态)。"""
    if kind == "zip":
        content = fingerprint(entries)
        cache_key = _component_cache_key(cid, version, content, asset)
        prev = state.get(cid) or {}
        if (prev.get("platform") == TARGET_PLATFORM and
                prev.get("arch") == TARGET_ARCH and
                prev.get("version") == version and
                prev.get("content") != content):
            raise SystemExit(
                f"{cid} 内容已变但版本仍是 {version}；"
                f"请先提升 scripts/components.json 中的 {cid} 版本"
            )
        reused = (not force) and component_state_ok(
            state, cid, version, content, asset, entries)
        path = au.safe_join(OUTDIR, asset)
        if reused:
            size = os.path.getsize(path)
            digest = state[cid]["sha256"]
            status = "复用"
        else:
            t0 = time.time()
            size, digest = build_zip(asset, entries)
            status = "新建"
            print(f"      {asset}  {human(size)}  耗时 {time.time()-t0:.1f}s")
        component_platforms = (SHARED_GUEST_PLATFORMS
                               if cid in ("kernel", "image")
                               else [TARGET_PLATFORM + "-" + TARGET_ARCH])
        node = {
            "id": cid,
            "version": version,
            "tier": tier,
            "required": required,
            "asset": asset,
            "size": size,
            "sha256": digest,
            "kind": "zip",
            "target": target,
            "platforms": component_platforms,
            "files": manifest_files(entries),
        }
        st = os.stat(path)
        state[cid] = {
            "version": version,
            "content": content,
            "asset": asset,
            "size": size,
            "sha256": digest,
            "files": node["files"],
            "platform": TARGET_PLATFORM,
            "arch": TARGET_ARCH,
            "cache_key": cache_key,
            "output_mtime_ns": int(getattr(st, "st_mtime_ns", int(st.st_mtime * 1e9))),
            "output_ctime_ns": int(getattr(st, "st_ctime_ns", int(st.st_ctime * 1e9))),
        }
        return node, status

    full = os.path.join(SRC, "assets", IMAGE_NAME)
    if not os.path.isfile(full):
        sys.exit("缺少镜像 " + full)
    size = os.path.getsize(full)
    digest = file_sha256(full, cache)
    component_platforms = (SHARED_GUEST_PLATFORMS
                           if cid in ("kernel", "image")
                           else [TARGET_PLATFORM + "-" + TARGET_ARCH])
    node = {
        "id": cid,
        "version": version,
        "tier": tier,
        "required": required,
        "asset": os.path.basename(IMAGE_NAME),
        "size": size,
        "sha256": digest,
        "kind": "file",
        "target": target,
        "platforms": component_platforms,
        "files": [{"path": os.path.basename(IMAGE_NAME),
                   "size": size, "sha256": digest}],
    }
    prev = state.get(cid)
    if (isinstance(prev, dict) and
            prev.get("platform") == TARGET_PLATFORM and
            prev.get("arch") == TARGET_ARCH and
            prev.get("version") == version and
            prev.get("content") != digest):
        raise SystemExit(
            f"{cid} 内容已变但版本仍是 {version}；"
            f"请先提升 scripts/components.json 中的 {cid} 版本"
        )
    status = "复用" if (prev and not force
                        and prev.get("version") == version
                        and prev.get("sha256") == digest
                        and prev.get("size") == size
                        and prev.get("platform") == TARGET_PLATFORM
                        and prev.get("arch") == TARGET_ARCH) else "登记"
    state[cid] = {
        "version": version,
        "content": digest,
        "asset": node["asset"],
        "size": size,
        "sha256": digest,
        "files": node["files"],
        "generated": ts,
        "platform": TARGET_PLATFORM,
        "arch": TARGET_ARCH,
        "cache_key": _component_cache_key(cid, version, digest, node["asset"]),
    }
    return node, status


# ---------- 补丁 ----------


def image_asset_name(image_version):
    """版本化的镜像资产名（r4 起）：pwnbox-pwn-<image_version>.oci.tar。"""
    return "pwnbox-pwn-{}.oci.tar".format(image_version)


def snapshot_image_incremental(image_version, image_digest):
    """从嵌入清单快照里取同版本 image 节点的增量元数据（增量层更新用）。"""
    snap = load_json(os.path.join(ROOT, "app", "manifest_snapshot.json"), None)
    if not isinstance(snap, dict):
        return None
    components = (((snap.get("channels") or {}).get("windows-amd64") or {})
                  .get("components") or snap.get("components") or [])
    for node in components:
        if not isinstance(node, dict) or node.get("id") != "image":
            continue
        if (node.get("version") == image_version and
                str(node.get("sha256", "")).lower() == str(image_digest).lower() and
                isinstance(node.get("incremental"), dict)):
            return copy.deepcopy(node["incremental"])
    return None


def sync_release_outputs(app_path):
    """把主程序与发布清单原子同步到 out/release。"""
    paths.ensure(paths.RELEASE)
    dst = os.path.join(paths.RELEASE, APP_ASSET)
    au.atomic_link_or_copy(app_path, dst, mode=0o755)
    au.atomic_copy_file(MANIFEST_PATH, os.path.join(paths.RELEASE, "manifest.json"))


def collect_patches(args, old_manifest, cache=None):
    """合并历史补丁条目，按 from 去重，新条目覆盖旧条目。"""
    patches = []
    for patch in (old_manifest or {}).get("app", {}).get("patches", []):
        if not isinstance(patch, dict) or "from" not in patch or "asset" not in patch:
            continue
        try:
            ppath = au.safe_join(OUTDIR, patch["asset"])
        except ValueError:
            print(f"      ! 历史补丁路径非法：{patch.get('asset')}（跳过）")
            continue
        entry = {"from": patch["from"], "asset": patch["asset"],
                 "size": patch.get("size", 0), "sha256": patch.get("sha256", "")}
        if os.path.isfile(ppath):
            entry["size"] = os.path.getsize(ppath)
            entry["sha256"] = file_sha256(ppath, cache)
        else:
            print(f"      ! 历史补丁缺失：{patch['asset']}（保留登记，需重新生成）")
        patches.append(entry)

    if not args.from_exe:
        if args.from_version:
            print("      ! 给了 --from 但没给 --from-exe，不生成新补丁")
        return patches
    if not args.from_version:
        sys.exit("给了 --from-exe 就必须给 --from")

    try:
        import bsdiff4
    except ImportError:
        sys.exit("缺 bsdiff4：pip install bsdiff4（或去掉 --from-exe）")

    new_path = os.path.join(SRC, APP_ASSET)
    if not os.path.isfile(args.from_exe):
        sys.exit("找不到旧文件：" + args.from_exe)
    with open(args.from_exe, "rb") as stream:
        old = stream.read()
    with open(new_path, "rb") as stream:
        new = stream.read()
    if old == new:
        print("      旧 exe 与当前一致，跳过补丁")
        return patches

    t0 = time.time()
    patch = bsdiff4.diff(old, new)
    asset = f"pwnbox-{args.from_version}-to-{args.version}-win64.bsdiff"
    ppath = au.safe_join(OUTDIR, asset)
    old_bytes = None
    if os.path.isfile(ppath):
        with open(ppath, "rb") as stream:
            old_bytes = stream.read()
    if old_bytes != patch:
        au.atomic_write_bytes(ppath, patch)
    digest = hashlib.sha256(patch).hexdigest()
    entry = {"from": args.from_version, "asset": asset,
             "size": len(patch), "sha256": digest}
    saved = 100 - len(patch) * 100 / len(new) if new else 0
    print(f"      {asset}  {human(len(patch))} "
          f"（原 {human(len(new))}，省 {saved:.0f}%）耗时 {time.time()-t0:.1f}s")

    patches = [p for p in patches if p.get("from") != entry["from"]]
    patches.append(entry)
    return patches


# ---------- 主流程 ----------


def main():
    ap = argparse.ArgumentParser(
        description="生成 app + 组件资产与 manifest.json（schema 4）")
    ap.add_argument("--version", required=True, help="本次发布的 app 版本号，如 0.1.1")
    ap.add_argument("--from", dest="from_version", help="上一版本号（生成差分补丁时必填）")
    ap.add_argument("--from-exe", help="上一版本的 pwnbox.exe 路径")
    ap.add_argument("--only", choices=["app"], help="只更新 app 节点与补丁，不重打组件")
    ap.add_argument("--force", action="store_true", help="无视缓存强制作")
    args = ap.parse_args()
    try:
        au.validate_version(args.version)
        if args.from_version:
            au.validate_version(args.from_version)
    except ValueError as exc:
        ap.error(str(exc))

    if not os.path.isdir(SRC):
        sys.exit("缺少 " + SRC)
    if not os.path.isfile(os.path.join(SRC, APP_ASSET)):
        sys.exit("缺少 " + os.path.join(SRC, APP_ASSET))
    versions = load_json(VERSIONS_FILE, None)
    if not isinstance(versions, dict):
        sys.exit("缺少或无法解析 " + VERSIONS_FILE)
    for key in ("runtime", "qemu", "kernel", "image"):
        if not versions.get(key):
            sys.exit(f"{VERSIONS_FILE} 缺少 {key} 版本号")

    paths.ensure(OUTDIR, paths.STATE, paths.RELEASE)
    legacy_state = os.path.join(ROOT, "dist", "components", ".release-state.json")
    if not os.path.exists(STATE_PATH) and os.path.exists(legacy_state):
        au.atomic_copy_file(legacy_state, STATE_PATH)
        print(f"      迁移旧状态缓存 → {paths.rel(STATE_PATH)}")

    state = load_json(STATE_PATH, {}) or {}
    if not isinstance(state, dict):
        state = {}
    cache_data = au.read_json(paths.HASH_CACHE, {})
    if ((not isinstance(cache_data, dict) or
         cache_data.get("schema") != au.HASH_CACHE_SCHEMA) and
            isinstance(state.get("_cache"), dict)):
        cache_data = state["_cache"]
    hasher = au.HashCache(
        cache_data,
        root=ROOT,
        platform=TARGET_PLATFORM,
        arch=TARGET_ARCH,
    )
    old_manifest = load_json(MANIFEST_PATH, None) or {}
    ts = release_timestamp()

    print(f"[1/4] app {APP_ASSET}")
    app_path = os.path.join(SRC, APP_ASSET)
    app_size = os.path.getsize(app_path)
    app_sha = file_sha256(app_path, hasher)
    print(f"      {human(app_size)}  sha256 {app_sha[:12]}…")

    print("[2/4] 差分补丁")
    patches = collect_patches(args, old_manifest, hasher)
    for patch in patches:
        print(f"      {patch['from']} → {args.version}: {patch['asset']}")

    print("[3/4] 组件")
    rows = []
    if args.only == "app":
        print("      --only app：沿用旧 manifest 的组件节点")
        components = copy.deepcopy((old_manifest or {}).get("components") or [])
        if [c.get("id") for c in components if isinstance(c, dict)] != [
                "runtime", "qemu", "kernel", "image"]:
            sys.exit("旧 manifest 里没有完整 4 个组件节点，无法 --only app")
        for component in components:
            component["platforms"] = (SHARED_GUEST_PLATFORMS
                                      if component.get("id") in ("kernel", "image")
                                      else [TARGET_PLATFORM + "-" + TARGET_ARCH])
            component.pop("source", None)
            rows.append((component["asset"], component["size"],
                         component["sha256"], "沿用"))
    else:
        components = []
        nodes = [
            ("runtime", versions["runtime"], 1, True, "zip", "install",
             f"pwnbox-runtime-{versions['runtime']}-win64.zip",
             lambda: runtime_entries(hasher)),
            ("qemu", versions["qemu"], 2, True, "zip", "data",
             f"pwnbox-qemu-{versions['qemu']}-win64.zip",
             lambda: qemu_entries(hasher)),
            ("kernel", versions["kernel"], 2, True, "zip", "data",
             f"pwnbox-kernel-{versions['kernel']}.zip",
             lambda: kernel_entries(versions["kernel"], hasher)),
            ("image", versions["image"], 3, False, "file", "data/incoming",
             os.path.basename(IMAGE_NAME), lambda: None),
        ]
        for cid, ver, tier, required, kind, target, asset, entries_fn in nodes:
            entries = entries_fn()
            node, status = process_component(
                cid, ver, tier, required, kind, target, asset,
                entries or [], hasher, state, args.force, ts)
            components.append(node)
            rows.append((asset, node["size"], node["sha256"], status))
            if kind == "file":
                print(f"      {asset}  {human(node['size'])} "
                      f"（不复制，登记 {node['source']}）")

    print("[4/4] manifest")
    app_node = {
        "version": args.version,
        "asset": APP_ASSET,
        "size": app_size,
        "sha256": app_sha,
        "patches": patches,
    }
    channel_key = TARGET_PLATFORM + "-" + TARGET_ARCH
    channels = {}
    if int(old_manifest.get("schema", 0)) >= 4 and isinstance(old_manifest.get("channels"), dict):
        channels = copy.deepcopy(old_manifest["channels"])
    channels[channel_key] = {
        "app": app_node,
        "components": components,
    }
    manifest = {
        "schema": SCHEMA,
        "generated": ts,
        # 顶层始终是 Windows amd64 镜像，供只认识 schema 3 字段的旧客户端读取。
        "app": copy.deepcopy(app_node),
        "components": copy.deepcopy(components),
        "channels": channels,
    }
    write_json(MANIFEST_PATH, manifest)
    sync_release_outputs(app_path)

    # The old flat _cache was path/mtime based and could cross-contaminate
    # targets.  The shared cache is now content/context addressed.
    state.pop("_cache", None)
    state["_schema"] = STATE_SCHEMA
    state["_platform"] = TARGET_PLATFORM
    state["_arch"] = TARGET_ARCH
    state["_target"] = TARGET_PLATFORM + "-" + TARGET_ARCH
    write_json(STATE_PATH, state)
    hasher.save(paths.HASH_CACHE)

    loaded = au.read_json(MANIFEST_PATH, {})
    assert loaded.get("schema") == 4, "schema 不是 4"
    channel = (loaded.get("channels") or {}).get(channel_key) or {}
    assert channel.get("app") == loaded.get("app"), "Windows channel app 镜像不一致"
    assert channel.get("components") == loaded.get("components"), "Windows channel components 镜像不一致"
    assert len(loaded.get("components", [])) == 4, "组件数不是 4"
    ids = [c["id"] for c in loaded["components"]]
    assert ids == ["runtime", "qemu", "kernel", "image"], f"组件顺序/ID 异常：{ids}"
    for component in loaded["components"]:
        if component["kind"] != "zip":
            continue
        zpath = au.safe_join(OUTDIR, component["asset"])
        with zipfile.ZipFile(zpath) as archive:
            infos = {info.filename: info for info in archive.infolist()
                     if not info.is_dir()}
            names = set(infos)
        for item in component["files"]:
            assert item["path"] in names, f"{component['asset']} 缺条目 {item['path']}"
            assert infos[item["path"]].file_size == item["size"], \
                f"{component['asset']} 条目大小不符 {item['path']}"
        assert len(names) == len(component["files"]), \
            f"{component['asset']} 条目数 {len(names)} != files {len(component['files'])}"
    print("      自检通过：schema=4、Windows 镜像一致、zip 条目与 files 一一对应")

    print("\n" + "-" * 88)
    print(f"{'资产':<46}{'体积':>14}  {'sha256':<12}  状态")
    print("-" * 88)
    for asset, size, digest, status in rows:
        print(f"{asset:<46}{human(size):>14}  {digest[:12]:<12}  {status}")
    print("-" * 88)
    print(f"总资产体积（不含镜像副本）：{human(sum(s for _, s, _, _ in rows))}")

    snap = os.path.join(ROOT, "app", "manifest_snapshot.json")
    snapshot_channels = {}
    for key, channel in channels.items():
        snapshot_components = copy.deepcopy(channel.get("components") or [])
        for component in snapshot_components:
            component.pop("source", None)
        snapshot_channels[key] = {"components": snapshot_components}
    snapshot_components = copy.deepcopy(snapshot_channels[channel_key]["components"])
    slim = {
        "schema": 4,
        "channels": snapshot_channels,
        "components": snapshot_components,
    }
    changed = au.atomic_write_json_if_changed(snap, slim)
    print(f"manifest.json → {MANIFEST_PATH}")
    print(f"离线快照      → {snap}（仅组件，{'已更新' if changed else '无变化'}，需重新构建）")
    print(f"状态缓存      → {STATE_PATH}")


if __name__ == "__main__":
    main()

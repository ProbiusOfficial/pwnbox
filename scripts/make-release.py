#!/usr/bin/env python3
"""把"一个 685 MB 全量 zip"拆成 app + 4 个独立组件（manifest schema 3）。

全量包 717 MB，其中镜像 546 MB + qemu 170 MB 几乎不变，却每次都要整包重下。
这个脚本把发布物拆成可单独缓存/更新的资产：

    pwnbox.exe                                    app 本体（差分补丁单独发）
    pwnbox-runtime-<ver>-win64.zip                runtime_windows_amd64.exe
    pwnbox-qemu-<ver>-win64.zip                   qemu/（287 个文件）
    pwnbox-kernel-<ver>.zip                       initramfs + vmlinuz + kernels/current
    pwnbox-pwn-ubuntu24.oci.tar                   镜像（546 MB，不复制，只登记）
    manifest.json                                 schema 3，客户端按字段名解析

用法：
    python scripts/make-release.py --version 0.1.1
    python scripts/make-release.py --version 0.1.1 --from 0.1.0 --from-exe dist/old-0.1.0-pwnbox.exe
    python scripts/make-release.py --version 0.1.1 --only app        # 只动 app 节点与补丁
    python scripts/make-release.py --version 0.1.1 --force           # 无视缓存重打

缓存：dist/components/.release-state.json

    { "qemu": {"version", "content", "asset", "size", "sha256", "files": [...]}, ...,
      "_cache": {"<绝对路径>": {"size", "mtime", "sha256"}} }

- component.version 与 scripts/components.json 一致，且 content 指纹（参与打包文件的
  路径+大小+sha256 排序后整体 sha256；镜像就是它自身的 sha256）未变，且 zip 还在、
  大小/哈希都对得上 → 直接复用，不重打。
- _cache 只是"按 mtime+size 记住已算过的文件 sha256"，省掉每次都重读 546 MB 镜像；
  mtime 或 size 一变就当没缓存重新算。语义与全量重算完全一致。
- image 组件不复制、不重打包：manifest 里用 asset（落地文件名）+ source（仓库内
  绝对路径）+ size + sha256 登记，供上传脚本去取。

manifest 的 files[] 是"解压/落地后的相对路径"：runtime 相对安装目录，qemu/kernel
相对数据目录，image 是落地的单文件名。
"""

import argparse
import hashlib
import json
import shutil
import os
import re
import sys
import time
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT
SRC = paths.STAGE
OUTDIR = paths.COMPONENTS
VERSIONS_FILE = os.path.join(ROOT, "scripts", "components.json")
MANIFEST_PATH = os.path.join(OUTDIR, "manifest.json")
STATE_PATH = os.path.join(paths.STATE, ".release-state.json")

SCHEMA = 3
APP_ASSET = "pwnbox.exe"
IMAGE_NAME = "pwnbox-pwn-ubuntu24.oci.tar"
# 已经压缩过的内容：deflate 只会浪费时间，但按发布规范统一用 DEFLATED level 6
ZIP_LEVEL = 6

# 内核引导用的 "current" 指针内容（由 components.json 的 kernel 版本去掉 -rN 得到）
KERNEL_POINTER = "kernels/current"

STATE_SCHEMA = 1


# ---------- 基础工具 ----------

def sha256(path):
    """与 make-update.py 一致：8 MB 分块。"""
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(8 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def file_sha256(path, cache):
    """带 mtime+size 缓存的 sha256（只影响速度，不影响结果）。"""
    st = os.stat(path)
    ent = cache.get(path)
    if ent and ent.get("size") == st.st_size and ent.get("mtime") == st.st_mtime_ns:
        return ent["sha256"]
    digest = sha256(path)
    cache[path] = {"size": st.st_size, "mtime": st.st_mtime_ns, "sha256": digest}
    return digest


def load_json(path, default):
    if not os.path.isfile(path):
        return default
    try:
        with open(path, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        print(f"      ! {path} 读取失败（{e}），按空处理")
        return default


def write_json(path, obj):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8", newline="\n") as f:
        json.dump(obj, f, ensure_ascii=False, indent=2)
        f.write("\n")
    os.replace(tmp, path)


def human(n):
    for unit in ("B", "KB", "MB", "GB"):
        if n < 1024 or unit == "GB":
            return f"{n:.1f} {unit}" if unit != "B" else f"{n} B"
        n /= 1024.0


def walk_sorted(base):
    """按 (路径) 排序遍历，返回 [(full, rel_with_slash)]。"""
    out = []
    for dirpath, dirs, names in os.walk(base):
        dirs.sort()
        for name in sorted(names):
            full = os.path.join(dirpath, name)
            out.append((full, os.path.relpath(full, base).replace(os.sep, "/")))
    out.sort(key=lambda t: t[1])
    return out


# ---------- 组件定义 ----------

def kernel_pointer_text(kver):
    """6.12-lts-r1 → 6.12-lts（内核目录里这个值是纯版本，不带 -rN 修订号）。"""
    return re.sub(r"-r\d+$", "", kver)


def runtime_entries(cache):
    full = os.path.join(SRC, "runtime_windows_amd64.exe")
    if not os.path.isfile(full):
        sys.exit("缺少 " + full)
    # 清单只登记 sandbox 里这一份。仓库 runtime/ 下刚编过却没同步过来时，
    # 本地打出的包一律「对不上」——客户端会把用户手上的本地构建报成大小不符。
    repo_bin = os.path.join(ROOT, "runtime", "runtime_windows_amd64.exe")
    if os.path.isfile(repo_bin):
        a, b = os.path.getsize(repo_bin), os.path.getsize(full)
        if a != b:
            print(f"      ! runtime 与 sandbox 不同步：runtime/={human(a)}，"
                  f"sandbox={human(b)}（清单按 sandbox 这份登记）")
    return [{
        "arc": "runtime_windows_amd64.exe",  # 顶层无目录前缀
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
    if verbose:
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
    # 内核指针：纯文本，无换行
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
    """内容指纹：路径+大小+sha256 排序后整体 sha256。"""
    h = hashlib.sha256()
    for e in sorted(entries, key=lambda x: x["arc"]):
        h.update(("%s\t%d\t%s\n" % (e["arc"], e["size"], e["sha256"])).encode("utf-8"))
    return h.hexdigest()


def manifest_files(entries):
    return [{"path": e["arc"], "size": e["size"], "sha256": e["sha256"]}
            for e in sorted(entries, key=lambda x: x["arc"])]


def build_zip(asset, entries):
    """ZIP_DEFLATED level 6 写 entries；返回 (size, sha256)。"""
    path = os.path.join(OUTDIR, asset)
    tmp = path + ".tmp"
    # 文本条目用固定时间戳（1980-01-01），保证重打得到相同字节 → 相同 sha256；
    # 真实文件由 z.write 沿用源文件 mtime，同样可复现。
    fixed_time = (1980, 1, 1, 0, 0, 0)
    with zipfile.ZipFile(tmp, "w", zipfile.ZIP_DEFLATED, compresslevel=ZIP_LEVEL) as z:
        for e in entries:
            if e["text"] is not None:
                zi = zipfile.ZipInfo(e["arc"], date_time=fixed_time)
                zi.compress_type = zipfile.ZIP_DEFLATED
                z.writestr(zi, e["text"], compresslevel=ZIP_LEVEL)
            else:
                z.write(e["src"], e["arc"], compress_type=zipfile.ZIP_DEFLATED,
                        compresslevel=ZIP_LEVEL)
    os.replace(tmp, path)
    return os.path.getsize(path), sha256(path)


# ---------- 单个组件的处理 ----------

def component_state_ok(state, cid, version, content, asset, entries):
    """判断能否复用已有 zip：版本、内容指纹、文件存在、大小与 sha256 都对得上。"""
    prev = state.get(cid)
    if not prev:
        return False
    if prev.get("version") != version or prev.get("content") != content:
        return False
    if prev.get("asset") != asset:
        return False
    path = os.path.join(OUTDIR, asset)
    if not os.path.isfile(path):
        return False
    if prev.get("size") != os.path.getsize(path):
        return False
    if prev.get("sha256") != sha256(path):
        return False
    # files 必须和这次算出来的一致，否则 manifest 会失真
    files = manifest_files(entries)
    return prev.get("files") == files


def process_component(cid, version, tier, required, kind, target,
                      asset, entries, cache, state, force, ts):
    """打包或复用，返回 (manifest 节点, 是否新建)。"""
    if kind == "zip":
        content = fingerprint(entries)
        reused = (not force) and component_state_ok(
            state, cid, version, content, asset, entries)
        if reused:
            path = os.path.join(OUTDIR, asset)
            size, digest = os.path.getsize(path), state[cid]["sha256"]
            status = "复用"
        else:
            t0 = time.time()
            prev = state.get(cid) or {}
            if prev.get("version") == version and prev.get("content") != content:
                # 内容变了但版本号没动：客户端按版本判升级，会一直以为已是最新。
                print(f"      ! {cid} 内容已变但版本仍是 {version}"
                      f"（建议升 scripts/components.json 再发版）")
            size, digest = build_zip(asset, entries)
            status = "新建"
            print(f"      {asset}  {human(size)}  耗时 {time.time()-t0:.1f}s")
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
            "files": manifest_files(entries),
        }
        state[cid] = {
            "version": version,
            "content": content,
            "asset": asset,
            "size": size,
            "sha256": digest,
            "files": node["files"],
        }
        return node, status

    # kind == "file"：镜像不复制、不重打包，只登记绝对路径/大小/哈希
    full = os.path.join(SRC, "assets", IMAGE_NAME)
    if not os.path.isfile(full):
        sys.exit("缺少镜像 " + full)
    size = os.path.getsize(full)
    digest = file_sha256(full, cache)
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
        "source": full.replace(os.sep, "/"),
        "files": [{"path": os.path.basename(IMAGE_NAME),
                   "size": size, "sha256": digest}],
    }
    prev = state.get(cid)
    status = "复用" if (prev and not force
                        and prev.get("version") == version
                        and prev.get("sha256") == digest
                        and prev.get("size") == size) else "登记"
    state[cid] = {
        "version": version,
        "content": digest,
        "asset": node["asset"],
        "size": size,
        "sha256": digest,
        "files": node["files"],
        "source": node["source"],
        "generated": ts,
    }
    return node, status


# ---------- 补丁 ----------

def sync_release_outputs(app_path):
    """把主程序与发布清单同步到 out/release —— 上传集合的唯一出口。

    pwnbox.exe 用同卷硬链接，不额外占 13MB 空间；不支持时退回复制。
    """
    paths.ensure(paths.RELEASE)
    dst = os.path.join(paths.RELEASE, APP_ASSET)
    try:
        if os.path.exists(dst):
            os.remove(dst)
        os.link(app_path, dst)
    except OSError:
        shutil.copy2(app_path, dst)
    shutil.copy2(MANIFEST_PATH, os.path.join(paths.RELEASE, "manifest.json"))


def version_key(v):
    return [int(x) if x.isdigit() else x for x in re.split(r"[.\-+]", v)]

def collect_patches(args, old_manifest):
    """合并历史补丁条目，去重（按 from），新的覆盖旧的。"""
    patches = []
    for p in (old_manifest or {}).get("app", {}).get("patches", []):
        if not isinstance(p, dict) or "from" not in p or "asset" not in p:
            continue
        ppath = os.path.join(OUTDIR, p["asset"])
        entry = {"from": p["from"], "asset": p["asset"],
                 "size": p.get("size", 0), "sha256": p.get("sha256", "")}
        if os.path.isfile(ppath):
            entry["size"] = os.path.getsize(ppath)
            entry["sha256"] = sha256(ppath)
        else:
            print(f"      ! 历史补丁缺失：{p['asset']}（保留登记，需重新生成）")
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
    with open(args.from_exe, "rb") as f:
        old = f.read()
    with open(new_path, "rb") as f:
        new = f.read()
    if old == new:
        print("      旧 exe 与当前一致，跳过补丁")
        return patches

    t0 = time.time()
    patch = bsdiff4.diff(old, new)
    asset = f"pwnbox-{args.from_version}-to-{args.version}.bsdiff"
    ppath = os.path.join(OUTDIR, asset)
    with open(ppath, "wb") as f:
        f.write(patch)
    entry = {"from": args.from_version, "asset": asset,
             "size": len(patch), "sha256": hashlib.sha256(patch).hexdigest()}
    saved = 100 - len(patch) * 100 / len(new) if new else 0
    print(f"      {asset}  {human(len(patch))} "
          f"（原 {human(len(new))}，省 {saved:.0f}%）耗时 {time.time()-t0:.1f}s")

    # 同一 from 去重，新条目替换旧条目
    patches = [p for p in patches
               if not (p["from"] == entry["from"] and p["asset"] == entry["asset"])]
    patches.append(entry)
    return patches


# ---------- 主流程 ----------

def main():
    ap = argparse.ArgumentParser(
        description="生成 app + 组件资产与 manifest.json（schema 3）")
    ap.add_argument("--version", required=True, help="本次发布的 app 版本号，如 0.1.1")
    ap.add_argument("--from", dest="from_version", help="上一版本号（生成差分补丁时必填）")
    ap.add_argument("--from-exe", help="上一版本的 pwnbox.exe 路径")
    ap.add_argument("--only", choices=["app"], help="只更新 app 节点与补丁，不重打组件")
    ap.add_argument("--force", action="store_true", help="无视缓存强制作")
    args = ap.parse_args()

    if not os.path.isdir(SRC):
        sys.exit("缺少 " + SRC)
    if not os.path.isfile(os.path.join(SRC, APP_ASSET)):
        sys.exit("缺少 " + os.path.join(SRC, APP_ASSET))
    versions = load_json(VERSIONS_FILE, None)
    if not isinstance(versions, dict):
        sys.exit("缺少或无法解析 " + VERSIONS_FILE)
    for k in ("runtime", "qemu", "kernel", "image"):
        if not versions.get(k):
            sys.exit(f"{VERSIONS_FILE} 缺少 {k} 版本号")

    paths.ensure(OUTDIR, paths.STATE)
    # 一次性兼容：老布局的缓存状态在 dist/components 下，搬过来省一次全组件重打。
    legacy_state = os.path.join(ROOT, "dist", "components", ".release-state.json")
    if not os.path.exists(STATE_PATH) and os.path.exists(legacy_state):
        shutil.copy2(legacy_state, STATE_PATH)
        print(f"      迁移旧状态缓存 → {paths.rel(STATE_PATH)}")
    state = load_json(STATE_PATH, {}) or {}
    cache = state.get("_cache")
    if not isinstance(cache, dict):
        cache = {}
    old_manifest = load_json(MANIFEST_PATH, None) or {}
    ts = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())

    # [1] app 本体
    print(f"[1/4] app {APP_ASSET}")
    app_path = os.path.join(SRC, APP_ASSET)
    app_size = os.path.getsize(app_path)
    app_sha = sha256(app_path)
    print(f"      {human(app_size)}  sha256 {app_sha[:12]}…")

    # [2] 补丁（累积历史）
    print("[2/4] 差分补丁")
    patches = collect_patches(args, old_manifest)
    for p in patches:
        print(f"      {p['from']} → {args.version}: {p['asset']}")

    # [3] 组件
    print("[3/4] 组件")
    rows = []
    if args.only == "app":
        print("      --only app：沿用旧 manifest 的组件节点")
        components = (old_manifest or {}).get("components") or []
        if len(components) != 4:
            sys.exit("旧 manifest 里没有完整 4 个组件节点，无法 --only app")
        for c in components:
            rows.append((c["asset"], c["size"], c["sha256"], "沿用"))
    else:
        components = []
        nodes = [
            ("runtime", versions["runtime"], 1, True, "zip", "install",
             f"pwnbox-runtime-{versions['runtime']}-win64.zip",
             lambda: runtime_entries(cache)),
            ("qemu", versions["qemu"], 2, True, "zip", "data",
             f"pwnbox-qemu-{versions['qemu']}-win64.zip",
             lambda: qemu_entries(cache)),
            ("kernel", versions["kernel"], 2, True, "zip", "data",
             f"pwnbox-kernel-{versions['kernel']}.zip",
             lambda: kernel_entries(versions["kernel"], cache)),
            ("image", versions["image"], 3, False, "file", "data/incoming",
             os.path.basename(IMAGE_NAME),
             lambda: None),
        ]
        for cid, ver, tier, required, kind, target, asset, entries_fn in nodes:
            entries = entries_fn()
            node, status = process_component(
                cid, ver, tier, required, kind, target, asset,
                entries or [], cache, state, args.force, ts)
            components.append(node)
            rows.append((asset, node["size"], node["sha256"], status))
            if kind == "file":
                print(f"      {asset}  {human(node['size'])} "
                      f"（不复制，登记 {node['source']}）")

    # [4] manifest
    print("[4/4] manifest")
    manifest = {
        "schema": SCHEMA,
        "generated": ts,
        "app": {
            "version": args.version,
            "asset": APP_ASSET,
            "size": app_size,
            "sha256": app_sha,
            "patches": patches,
        },
        "components": components,
    }
    write_json(MANIFEST_PATH, manifest)

    # 上传物只认 out/release：主程序与清单各放一份。
    # pwnbox.exe 用硬链接（同卷不占空间），失败才退回复制。
    sync_release_outputs(app_path)

    state["_cache"] = cache
    state["_schema"] = STATE_SCHEMA
    write_json(STATE_PATH, state)

    # 自检
    m = load_json(MANIFEST_PATH, {})
    assert m.get("schema") == 3, "schema 不是 3"
    assert len(m.get("components", [])) == 4, "组件数不是 4"
    ids = [c["id"] for c in m["components"]]
    assert ids == ["runtime", "qemu", "kernel", "image"], f"组件顺序/ID 异常：{ids}"
    for c in m["components"]:
        if c["kind"] != "zip":
            continue
        zpath = os.path.join(OUTDIR, c["asset"])
        with zipfile.ZipFile(zpath) as z:
            names = set(z.namelist())
        for f in c["files"]:
            assert f["path"] in names, f"{c['asset']} 缺条目 {f['path']}"
        assert len(names) == len(c["files"]), \
            f"{c['asset']} 条目数 {len(names)} != files {len(c['files'])}"
    print("      自检通过：schema=3、4 个组件、zip 条目与 files 一一对应")

    # 汇总表
    print("\n" + "-" * 88)
    print(f"{'资产':<46}{'体积':>14}  {'sha256':<12}  状态")
    print("-" * 88)
    for asset, size, digest, status in rows:
        print(f"{asset:<46}{human(size):>14}  {digest[:12]:<12}  {status}")
    print("-" * 88)
    print(f"总资产体积（不含镜像副本）：{human(sum(s for _, s, _, _ in rows))}")
    # 同步一份快照进 app/，由 go:embed 打进 exe —— 没网时首启靠它列出组件。
    # 必须**剔除 app 节点**：快照里有 exe 自己的 sha256，嵌进 exe 后哈希就变了，
    # 下次启动会以为"本地文件被改过"，从而反复提示更新（自我引用）。
    snap = os.path.join(ROOT, "app", "manifest_snapshot.json")
    # generated 也去掉：每次打包时间不同，留着会让快照每次都产生无意义 diff
    slim = {k: v for k, v in manifest.items() if k not in ("app", "generated")}
    with open(snap, "w", encoding="utf-8", newline="\n") as f:
        json.dump(slim, f, ensure_ascii=False, indent=2)
        f.write("\n")
    print(f"manifest.json → {MANIFEST_PATH}")
    print(f"离线快照      → {snap}（仅组件，已嵌入 exe，需重新构建）")
    print(f"状态缓存      → {STATE_PATH}")


if __name__ == "__main__":
    main()

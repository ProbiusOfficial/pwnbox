#!/usr/bin/env python3
"""
构建 pwnbox PWN 环境镜像 (pwnbox/pwn:ubuntu24) 并导入 runtime。

前提：
  1. runtime daemon 已启动 (GAMEBOX_ADDR=127.0.0.1:19735)
  2. 有一台运行中的 VM，其中 containerd snapshot 里已装好工具链
     (pwntools / pwndbg / gdb / gcc-multilib)，默认读 snapshots/5/fs
  3. runtime 已编译 cmd/export-layer (见 runtime/cmd/export-layer)

流程：
  step 1: 通过 guest-agent 流式 gRPC 把 snapshot 增量层导成 layer.tar.gz
  step 2: 基于 python:3.12-slim 的 4 层 + 新层，构造 OCI layout archive
  step 3: POST /v1/images/load 导入镜像库

注意：必须用 OCI layout 格式，不能用 Docker archive —— runtime 的
loadDockerArchive 会对已 gzip 的层二次压缩，导致 containerd 解包失败
(invalid tar header)。OCI 路径的 normalizeLayerBlob 检测 gzip magic 后
直接保存 blob，不会二次压缩。

用法：
  python scripts/build-pwn-image.py --export           # 重新从 guest 导出层
  python scripts/build-pwn-image.py --build-archive    # 用已有 layer.tar.gz 构造 OCI archive
  python scripts/build-pwn-image.py --load             # 导入 archive 到 runtime
  python scripts/build-pwn-image.py --all              # 全流程
"""
import argparse, gzip, hashlib, json, os, subprocess, sys, tarfile, io, urllib.request, urllib.error

# 脚本在 scripts/ 下，仓库根要往上两级；产物仍落在仓库根。
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
RUNTIME = os.path.join(ROOT, "runtime")
RT_EXE = os.path.join(RUNTIME, "runtime_windows_amd64.exe")
EXPORT_EXE = os.path.join(ROOT, ".export-layer.exe")
LAYER = os.path.join(ROOT, "pwn-layer.tar.gz")
ARCHIVE = os.path.join(ROOT, "pwnbox-pwn-ubuntu24.oci.tar")
ARCHIVE_V2 = os.path.join(ROOT, "pwnbox-pwn-ubuntu24.v2.oci.tar")
ARCHIVE_V3 = os.path.join(ROOT, "pwnbox-pwn-ubuntu24.v3.oci.tar")
# PWNBOX_HOME 可指向任意数据目录（便携安装的 <安装位置>\data 也适用）；
# 不设时退回旧的 ~/.helloctf。
HOME_DIR = os.environ.get("PWNBOX_HOME") or os.path.join(os.path.expanduser("~"), ".helloctf")
IMAGES = os.path.join(HOME_DIR, "images")
BLOBS = os.path.join(IMAGES, "blobs", "sha256")
BASE = "http://127.0.0.1:19735"
TOKEN_FILE = os.path.join(HOME_DIR, "run", "admin.token")
VM_JSON = os.path.join(HOME_DIR, "vms", "helloctf-vm.json")

SNAPSHOT = "/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots/5/fs"
EXCLUDES = (
    "--exclude=./root/.cache "
    "--exclude=./root/workspace --exclude=./root/workspace/* "
    "--exclude=./root/workspace-backup-* --exclude=./root/reset_workspace.sh "
    "--exclude=./root/.bash_history "
    "--exclude=./tmp --exclude=./var/tmp --exclude=./var/log "
    "--exclude=./opt/pwndbg/.git --exclude=./opt/pwndbg/tests --exclude=./opt/pwndbg/docs "
    "--exclude=./var/cache/apt --exclude=./var/lib/apt/lists"
)
MT_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
MT_CONFIG = "application/vnd.oci.image.config.v1+json"
MT_LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
REF = "pwnbox/pwn:ubuntu24"


def token():
    return open(TOKEN_FILE).read().strip()


def http(method, path, data=None, timeout=300):
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(BASE + path, data=body, method=method,
        headers={"Authorization": "Bearer " + token(), "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace")


def sha_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for c in iter(lambda: f.read(1 << 20), b""):
            h.update(c)
    return h.hexdigest(), os.path.getsize(p)


def step_export(snapshot_src=SNAPSHOT):
    vm = json.load(open(VM_JSON))
    addr = "127.0.0.1:%d" % vm["agent_port"]
    tok = vm["agent_token"]
    if not os.path.exists(EXPORT_EXE):
        print("building export-layer CLI ...")
        subprocess.run(["go", "build", "-o", EXPORT_EXE, "./cmd/export-layer"],
                       cwd=RUNTIME, check=True)
    env = os.environ.copy()
    env["MSYS_NO_PATHCONV"] = "1"
    env["MSYS2_ARG_CONV_EXCL"] = "*"
    cmd = [EXPORT_EXE, "-addr", addr, "-token", tok, "-src", snapshot_src,
           "-out", LAYER, "-tar-args", EXCLUDES, "-timeout", "1800"]
    print("exporting guest layer via gRPC stream (src=%s) ..." % snapshot_src)
    subprocess.run(cmd, cwd=ROOT, env=env, check=True)


def step_build_archive():
    orig_cfg_path = os.path.join(BLOBS,
        "54a0b2beae90fe14c2131f1e880e1388c9df77390bc260d7317e589765e064e8")
    orig_manifest = json.load(open(os.path.join(IMAGES, "manifests", "python", "3.12-slim.json")))
    cfg = json.load(open(orig_cfg_path))

    layers = []
    for desc in orig_manifest["layers"]:
        d = desc["digest"].split(":", 1)[1]
        p = os.path.join(BLOBS, d)
        h, sz = sha_file(p)
        layers.append((p, h, sz))
    h, sz = sha_file(LAYER)
    layers.append((LAYER, h, sz))

    raw = hashlib.sha256()
    with open(LAYER, "rb") as f:
        g = gzip.GzipFile(fileobj=f, mode="rb")
        while True:
            c = g.read(1 << 20)
            if not c:
                break
            raw.update(c)
    diff_id = "sha256:" + raw.hexdigest()

    new_cfg = dict(cfg)
    env = []
    for e in cfg.get("config", {}).get("Env", []):
        env.append("PATH=/opt/pwn-venv/bin:" + e.split("=", 1)[1] if e.startswith("PATH=") else e)
    if not any(e.startswith("PATH=") for e in env):
        env.append("PATH=/opt/pwn-venv/bin:/usr/local/bin:/usr/bin:/bin")
    cs = dict(cfg.get("config", {})); cs["Env"] = env
    new_cfg["config"] = cs
    new_cfg["rootfs"] = {"type": "layers", "diff_ids": list(cfg["rootfs"]["diff_ids"]) + [diff_id]}
    hist = list(cfg.get("history", []))
    hist.append({"created": "2026-12-10T00:00:00Z", "created_by": "pwnbox toolchain",
                 "comment": "pwntools+pwndbg"})
    new_cfg["history"] = hist
    cfg_bytes = json.dumps(new_cfg, separators=(",", ":")).encode()
    cfg_sha = hashlib.sha256(cfg_bytes).hexdigest()

    manifest = {
        "schemaVersion": 2, "mediaType": MT_MANIFEST,
        "config": {"mediaType": MT_CONFIG, "digest": "sha256:" + cfg_sha, "size": len(cfg_bytes)},
        "layers": [{"mediaType": MT_LAYER, "digest": "sha256:" + h, "size": sz} for _, h, sz in layers],
    }
    mb = json.dumps(manifest, separators=(",", ":")).encode()
    m_sha = hashlib.sha256(mb).hexdigest()

    with tarfile.open(ARCHIVE, "w") as out:
        def add_bytes(name, data):
            ti = tarfile.TarInfo(name=name); ti.size = len(data)
            out.addfile(ti, io.BytesIO(data))
        add_bytes("oci-layout", b'{"imageLayoutVersion":"1.0.0"}')
        add_bytes("blobs/sha256/" + cfg_sha, cfg_bytes)
        add_bytes("blobs/sha256/" + m_sha, mb)
        for p, h, sz in layers:
            out.add(p, arcname="blobs/sha256/" + h)
        index = {"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
                 "manifests": [{"mediaType": MT_MANIFEST, "digest": "sha256:" + m_sha,
                                "size": len(mb),
                                "annotations": {"org.opencontainers.image.ref.name": REF}}]}
        add_bytes("index.json", json.dumps(index, separators=(",", ":")).encode())
    print("archive=%s size=%d" % (ARCHIVE, os.path.getsize(ARCHIVE)))


def step_load(archive_path=ARCHIVE):
    # remove stale index so load doesn't hit tag conflict
    for sub in ("manifests", "index"):
        p = os.path.join(IMAGES, sub, "pwnbox", "ubuntu24.json")
        if os.path.exists(p):
            os.remove(p)
    with open(archive_path, "rb") as f:
        data = f.read()
    req = urllib.request.Request(BASE + "/v1/images/load?tag=" + REF.replace("/", "%2F"),
        data=data, method="POST", headers={"Authorization": "Bearer " + token(),
        "Content-Type": "application/octet-stream"})
    with urllib.request.urlopen(req, timeout=600) as r:
        print(r.read().decode("utf-8", "replace"))


def step_add_layer():
    """把 .tmp-overlay 打成新层，追加到现有 pwnbox/pwn:ubuntu24 之上。

    用于往成品镜像里补预置文件（如 /root/workspace 的说明与 pwnbox_dbg.py），
    不需要重启容器、也不会把做题残留带进镜像。
    产物写到 pwnbox-pwn-ubuntu24.v2.oci.tar。
    """
    src = os.path.join(ROOT, ".tmp-overlay")
    if not os.path.isdir(src):
        sys.exit("missing overlay dir: " + src)

    manifest_path = os.path.join(IMAGES, "manifests", "pwnbox", "pwn", "ubuntu24.json")
    if not os.path.exists(manifest_path):
        sys.exit("image not found in local store: " + manifest_path)
    manifest = json.load(open(manifest_path))
    cfg_digest = manifest["config"]["digest"].split(":", 1)[1]
    cfg = json.load(open(os.path.join(BLOBS, cfg_digest)))

    # 1) 未压缩 tar（路径统一 ./ 前缀，与 containerd 现有层一致）
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w", format=tarfile.GNU_FORMAT) as t:
        def put(arc, full, isdir):
            ti = tarfile.TarInfo(arc)
            ti.uid, ti.gid, ti.uname, ti.gname = 0, 0, "root", "root"
            if isdir:
                ti.type = tarfile.DIRTYPE
                ti.mode = 0o755
                t.addfile(ti)
            else:
                ti.mode = 0o644
                ti.size = os.path.getsize(full)
                with open(full, "rb") as f:
                    t.addfile(ti, f)

        put(".", src, True)
        for cur, dirs, files in os.walk(src):
            dirs.sort()
            rel = os.path.relpath(cur, src).replace(os.sep, "/")
            base = "./" if rel == "." else "./" + rel + "/"
            for d in dirs:
                put(base + d, os.path.join(cur, d), True)
            for f in sorted(files):
                put(base + f, os.path.join(cur, f), False)

    raw_bytes = raw.getvalue()
    diff_id = hashlib.sha256(raw_bytes).hexdigest()
    gz = gzip.compress(raw_bytes, 6)
    blob_sha = hashlib.sha256(gz).hexdigest()
    print("layer: diff_id=%s blob=%s size=%d" % (diff_id[:16], blob_sha[:16], len(gz)))

    # 2) config 追加 diff_id 与 history
    cfg["rootfs"]["diff_ids"] = list(cfg["rootfs"]["diff_ids"]) + ["sha256:" + diff_id]
    hist = list(cfg.get("history", []))
    hist.append({"created": "2026-12-10T22:45:00Z", "created_by": "pwnbox workspace seed",
                 "comment": "/root/workspace/README.md + pwnbox_dbg.py"})
    cfg["history"] = hist
    cfg_bytes = json.dumps(cfg, separators=(",", ":")).encode()
    cfg_sha = hashlib.sha256(cfg_bytes).hexdigest()

    # 3) manifest 追加层
    layers = list(manifest["layers"]) + [
        {"mediaType": MT_LAYER, "digest": "sha256:" + blob_sha, "size": len(gz)}
    ]
    new_manifest = {
        "schemaVersion": 2, "mediaType": MT_MANIFEST,
        "config": {"mediaType": MT_CONFIG, "digest": "sha256:" + cfg_sha, "size": len(cfg_bytes)},
        "layers": layers,
    }
    mb = json.dumps(new_manifest, separators=(",", ":")).encode()
    m_sha = hashlib.sha256(mb).hexdigest()

    # 4) 打 OCI archive
    out_path = ARCHIVE_V2
    with tarfile.open(out_path, "w") as out:
        def add_bytes(name, data):
            ti = tarfile.TarInfo(name=name)
            ti.size = len(data)
            out.addfile(ti, io.BytesIO(data))

        add_bytes("oci-layout", b'{"imageLayoutVersion":"1.0.0"}')
        add_bytes("blobs/sha256/" + cfg_sha, cfg_bytes)
        add_bytes("blobs/sha256/" + blob_sha, gz)
        add_bytes("blobs/sha256/" + m_sha, mb)
        for desc in manifest["layers"]:
            d = desc["digest"].split(":", 1)[1]
            p = os.path.join(BLOBS, d)
            if not os.path.exists(p):
                sys.exit("missing base blob: " + p)
            out.add(p, arcname="blobs/sha256/" + d)
        index = {"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
                 "manifests": [{"mediaType": MT_MANIFEST, "digest": "sha256:" + m_sha,
                                "size": len(mb),
                                "annotations": {"org.opencontainers.image.ref.name": REF}}]}
        add_bytes("index.json", json.dumps(index, separators=(",", ":")).encode())
    print("archive=%s size=%d" % (out_path, os.path.getsize(out_path)))


def step_append_layer(layer_path=LAYER, out_path=ARCHIVE_V3,
                      comment="pwnbox toolchain update"):
    """把已导出的 layer.tar.gz 追加到当前 pwnbox/pwn:ubuntu24 之上。

    与 step_add_layer 不同，层内容来自 guest 导出的 tar.gz（而不是
    .tmp-overlay 目录），用于在现有镜像上叠加新装的工具链，保留
    镜像已有的全部层（不会像 --build-archive 那样丢层）。
    产物写到 pwnbox-pwn-ubuntu24.v3.oci.tar。
    """
    if not os.path.exists(layer_path):
        sys.exit("missing layer: " + layer_path)
    manifest_path = os.path.join(IMAGES, "manifests", "pwnbox", "pwn", "ubuntu24.json")
    if not os.path.exists(manifest_path):
        sys.exit("image not found in local store: " + manifest_path)
    manifest = json.load(open(manifest_path))
    cfg_digest = manifest["config"]["digest"].split(":", 1)[1]
    cfg = json.load(open(os.path.join(BLOBS, cfg_digest)))

    blob_sha, blob_sz = sha_file(layer_path)
    raw = hashlib.sha256()
    with open(layer_path, "rb") as f:
        g = gzip.GzipFile(fileobj=f, mode="rb")
        while True:
            c = g.read(1 << 20)
            if not c:
                break
            raw.update(c)
    diff_id = "sha256:" + raw.hexdigest()
    print("layer: diff_id=%s blob=%s size=%d" % (diff_id[:16], blob_sha[:16], blob_sz))

    cfg["rootfs"]["diff_ids"] = list(cfg["rootfs"]["diff_ids"]) + [diff_id]
    hist = list(cfg.get("history", []))
    hist.append({"created": "2026-12-23T00:00:00Z", "created_by": "pwnbox toolchain update",
                 "comment": comment})
    cfg["history"] = hist
    cfg_bytes = json.dumps(cfg, separators=(",", ":")).encode()
    cfg_sha = hashlib.sha256(cfg_bytes).hexdigest()

    layers = list(manifest["layers"]) + [
        {"mediaType": MT_LAYER, "digest": "sha256:" + blob_sha, "size": blob_sz}
    ]
    new_manifest = {
        "schemaVersion": 2, "mediaType": MT_MANIFEST,
        "config": {"mediaType": MT_CONFIG, "digest": "sha256:" + cfg_sha, "size": len(cfg_bytes)},
        "layers": layers,
    }
    mb = json.dumps(new_manifest, separators=(",", ":")).encode()
    m_sha = hashlib.sha256(mb).hexdigest()

    with tarfile.open(out_path, "w") as out:
        def add_bytes(name, data):
            ti = tarfile.TarInfo(name=name)
            ti.size = len(data)
            out.addfile(ti, io.BytesIO(data))

        add_bytes("oci-layout", b'{"imageLayoutVersion":"1.0.0"}')
        add_bytes("blobs/sha256/" + cfg_sha, cfg_bytes)
        add_bytes("blobs/sha256/" + m_sha, mb)
        out.add(layer_path, arcname="blobs/sha256/" + blob_sha)
        for desc in manifest["layers"]:
            d = desc["digest"].split(":", 1)[1]
            p = os.path.join(BLOBS, d)
            if not os.path.exists(p):
                sys.exit("missing base blob: " + p)
            out.add(p, arcname="blobs/sha256/" + d)
        index = {"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
                 "manifests": [{"mediaType": MT_MANIFEST, "digest": "sha256:" + m_sha,
                                "size": len(mb),
                                "annotations": {"org.opencontainers.image.ref.name": REF}}]}
        add_bytes("index.json", json.dumps(index, separators=(",", ":")).encode())
    print("archive=%s size=%d" % (out_path, os.path.getsize(out_path)))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--export", action="store_true")
    p.add_argument("--build-archive", action="store_true")
    p.add_argument("--add-layer", action="store_true")
    p.add_argument("--append-layer", action="store_true")
    p.add_argument("--load", action="store_true")
    p.add_argument("--all", action="store_true")
    p.add_argument("--snapshot-src", default=SNAPSHOT)
    p.add_argument("--archive", default=ARCHIVE)
    args = p.parse_args()
    if args.export or args.all:
        step_export(args.snapshot_src)
    if args.build_archive or args.all:
        step_build_archive()
    if args.add_layer:
        step_add_layer()
    if args.append_layer:
        step_append_layer()
    if args.load or args.all:
        step_load(args.archive)


if __name__ == "__main__":
    main()

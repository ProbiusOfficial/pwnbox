#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""pwnbox 的构建入口 —— 一进（stage）一出（release）。

    python scripts/build.py runtime                     # 编 runtime → out/stage
    python scripts/build.py app --version 0.1.3         # 编桌面端 → out/stage
    python scripts/build.py release 0.1.3 [--build]     # 组件 + 安装器 + 校验清单 一条链
    python scripts/build.py bundle 0.1.3 [--offline]    # 学员整包 / 离线包 → out/bundle
    python scripts/build.py publish 0.1.3 [--dry-run]   # 只从 out/release 上传
    python scripts/build.py migrate                     # 旧 dist/ + build/ 搬进 out/
    python scripts/build.py status                      # 看 out/ 现状
    python scripts/build.py clean [--all]               # 清中间件（--all 清整个 out/）

约定见 scripts/paths.py：除工具链镜像外，上传物只在 out/release/ 里；
单文件安装器的中间件（out/state/payload-<ver>.zip，约 240MB）成功后自动删除。
"""

import argparse
import os
import shutil
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402

ROOT = paths.ROOT
APP = os.path.join(ROOT, "app")
RUNTIME = os.path.join(ROOT, "runtime")
SCRIPTS = os.path.join(ROOT, "scripts")


# ---------- 基础 ----------

def run(cmd, cwd=ROOT, env=None):
    print("  $ " + " ".join(cmd))
    e = os.environ.copy()
    if env:
        e.update(env)
    r = subprocess.run(cmd, cwd=cwd, env=e)
    if r.returncode != 0:
        sys.exit(f"命令失败（exit {r.returncode}）：{' '.join(cmd)}")


def rm_tree(path):
    """逐文件删除：部分机器的安全策略会拦批量递归删除。"""
    if not os.path.isdir(path):
        return
    for base, dirs, files in os.walk(path, topdown=False):
        for f in files:
            try:
                os.remove(os.path.join(base, f))
            except OSError:
                pass
        for d in dirs:
            try:
                os.rmdir(os.path.join(base, d))
            except OSError:
                pass
    try:
        os.rmdir(path)
    except OSError:
        pass


def need_tool(name, hint):
    if shutil.which(name) is None:
        sys.exit(f"找不到 {name}：{hint}")


# ---------- 编译 ----------

def build_runtime():
    print("[runtime] → out/stage/runtime_windows_amd64.exe")
    paths.ensure(paths.STAGE)
    out = os.path.join(paths.STAGE, "runtime_windows_amd64.exe")
    run(["go", "build", "-ldflags=-s -w", "-trimpath", "-o", out, "./cmd/runtime"],
        cwd=RUNTIME, env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"})
    # 源码树里那份 go build 默认产物是历史遗留，别留
    stale = os.path.join(RUNTIME, "runtime_windows_amd64.exe")
    if os.path.exists(stale):
        os.remove(stale)
        print("      已删源码树里的旧 runtime 副本")
    print(f"      {paths.human(os.path.getsize(out))}")


def build_app(version):
    if os.name != "nt":
        sys.exit("build.py app 面向 Windows 分发包（out/stage/pwnbox.exe）；"
                 "Linux 请按 docs/build.md 加 -tags webkit2_41 构建，macOS 请用 scripts/build-macos.sh")
    print(f"[app] 版本 {version} → out/stage/pwnbox.exe")
    need_tool("wails", "go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2")
    paths.ensure(paths.STAGE)
    run(["wails", "build", "-clean", "-s", "-o", "pwnbox.exe",
         "-ldflags", f"-X main.appVersion={version}"], cwd=APP)
    src = os.path.join(APP, "build", "bin", "pwnbox.exe")
    if not os.path.isfile(src):
        sys.exit("wails 没产出 app/build/bin/pwnbox.exe")
    dst = os.path.join(paths.STAGE, "pwnbox.exe")
    shutil.copy2(src, dst)
    # 源码树里另存的那份 exe 也是历史遗留
    stale = os.path.join(APP, "pwnbox.exe")
    if os.path.isfile(stale):
        os.remove(stale)
        print("      已删 app/ 下的旧 exe 副本")
    print(f"      {paths.human(os.path.getsize(dst))}")


# ---------- 打包 ----------

def build_release(version, from_version="", from_exe="", do_build=False, keep=False):
    paths.ensure()
    snap_path = os.path.join(APP, "manifest_snapshot.json")
    snap_before = b""
    if do_build:
        build_runtime()
        build_app(version)
        if os.path.isfile(snap_path):
            snap_before = open(snap_path, "rb").read()

    for name, where in (("pwnbox.exe", "python scripts/build.py app --version " + version),
                        ("runtime_windows_amd64.exe", "python scripts/build.py runtime")):
        if not os.path.isfile(os.path.join(paths.STAGE, name)):
            sys.exit(f"out/stage 缺 {name}，先跑：{where}")

    print("[components] 组件包 + manifest.json")
    cmd = [sys.executable, os.path.join(SCRIPTS, "make-release.py"), "--version", version]
    if from_version and from_exe:
        cmd += ["--from", from_version, "--from-exe", from_exe]
    run(cmd)

    # 组件变了 → out/components/manifest.json 与内嵌快照都会变，但 exe 里嵌的还是旧的。
    # 必须重编一次，否则离线首装按旧快照走（尺寸/哈希与发布清单不一致）。
    if do_build and os.path.isfile(snap_path):
        snap_after = open(snap_path, "rb").read()
        if snap_after != snap_before:
            print("[app] 组件清单已变化，重编以嵌入新快照")
            build_app(version)
            run(cmd + ["--only", "app"])

    print("[installer] 单文件安装器")
    cmd = [sys.executable, os.path.join(SCRIPTS, "make-installer.py"), "--version", version]
    if keep:
        cmd.append("--keep")
    run(cmd)

    print("[sums] 校验清单 + 上传索引")
    run([sys.executable, os.path.join(SCRIPTS, "gen-sums.py"), "--version", version])

    leftovers = [n for n in os.listdir(paths.STATE) if n.startswith("payload-")]
    if leftovers:
        print("      ! 还有中间件没清：" + "、".join(leftovers) + "（本不该发生，检查 --keep）")
    show_release()


def build_bundle(version, offline=False, no_image=False):
    paths.ensure()
    if offline:
        cmd = [sys.executable, os.path.join(SCRIPTS, "make-offline.py"), "--version", version]
        if no_image:
            cmd.append("--no-image")
        run(cmd)
    else:
        run([sys.executable, os.path.join(SCRIPTS, "make-package.py")])
    for name in sorted(os.listdir(paths.BUNDLE)):
        p = os.path.join(paths.BUNDLE, name)
        print(f"      {paths.human(os.path.getsize(p)):>9}  out/bundle/{name}")


def publish(version, dry_run=False, with_offline=False):
    cmd = [sys.executable, os.path.join(SCRIPTS, "upload-release.py"), "--version", version]
    if dry_run:
        cmd.append("--dry-run")
    if with_offline:
        cmd.append("--with-offline")
    run(cmd)


# ---------- 展示 ----------

def show_release():
    print("\n待上传（out/release）：")
    total = 0
    for name in sorted(os.listdir(paths.RELEASE)):
        p = os.path.join(paths.RELEASE, name)
        if not os.path.isfile(p):
            continue
        total += os.path.getsize(p)
        print(f"  {paths.human(os.path.getsize(p)):>9}  {name}")
    print(f"  {'':>9}  ── 合计 {paths.human(total)}（镜像在 out/stage/assets，不复制）")


def status():
    if not os.path.isdir(paths.OUT):
        print("out/ 还不存在：先跑 python scripts/build.py release <版本>")
        return
    for root_name in ("stage", "components", "bundle", "release", "state"):
        d = os.path.join(paths.OUT, root_name)
        if not os.path.isdir(d):
            continue
        n, size = 0, 0
        for base, _dirs, files in os.walk(d):
            for f in files:
                n += 1
                try:
                    size += os.path.getsize(os.path.join(base, f))
                except OSError:
                    pass
        print(f"  out/{root_name:<11} {n:>4} 个文件  {paths.human(size):>9}")
    legacy = [p for p in ("dist", os.path.join("build", "installer")) if os.path.isdir(os.path.join(ROOT, p))]
    if legacy:
        print("  还留着旧布局：" + "、".join(legacy) + "（跑 build.py migrate）")


# ---------- 迁移与清理 ----------

def migrate():
    """旧 dist/ 与 build/installer → out/。只移动，不复制，不删非空未知目录。"""
    paths.ensure()
    moved = []

    legacy_stage = os.path.join(ROOT, "dist", "pwnbox-sandbox")
    if os.path.isdir(legacy_stage):
        if os.path.isdir(paths.STAGE) and not os.listdir(paths.STAGE):
            os.rmdir(paths.STAGE)
        if not os.path.exists(paths.STAGE):
            shutil.move(legacy_stage, paths.STAGE)
            moved.append(("dist/pwnbox-sandbox", "out/stage"))

    legacy_comp = os.path.join(ROOT, "dist", "components")
    if os.path.isdir(legacy_comp):
        for name in os.listdir(legacy_comp):
            src = os.path.join(legacy_comp, name)
            if name == ".release-state.json":
                dst = os.path.join(paths.STATE, ".release-state.json")
            else:
                dst = os.path.join(paths.COMPONENTS, name)
            if os.path.exists(dst):
                continue
            shutil.move(src, dst)
            moved.append((f"dist/components/{name}", paths.rel(dst)))

    for name in os.listdir(os.path.join(ROOT, "dist")) if os.path.isdir(os.path.join(ROOT, "dist")) else []:
        src = os.path.join(ROOT, "dist", name)
        if not os.path.isfile(src):
            continue
        if "offline" in name or "sandbox-win64" in name:
            dst = os.path.join(paths.BUNDLE, name)
        elif name == "SHA256SUMS.txt" or name.endswith(".exe"):
            dst = os.path.join(paths.RELEASE, name)
        else:
            continue
        if os.path.exists(dst):
            os.remove(src)
        else:
            shutil.move(src, dst)
            moved.append((f"dist/{name}", paths.rel(dst)))

    # 中间件：旧的安装器工作区直接清
    old_installer = os.path.join(ROOT, "build", "installer")
    if os.path.isdir(old_installer):
        rm_tree(old_installer)
        moved.append(("build/installer", "（删除：中间件）"))

    dist_dir = os.path.join(ROOT, "dist")
    if os.path.isdir(dist_dir) and not os.listdir(dist_dir):
        os.rmdir(dist_dir)

    for a, b in moved:
        print(f"  {a} → {b}")
    if not moved:
        print("  没有需要迁移的旧产物")
    status()


def clean(all_out=False):
    if all_out:
        if not os.path.isdir(paths.OUT):
            print("out/ 本来就不存在")
            return
        # Windows 整树删除走系统命令：一条 rmdir 比逐个删几千个文件稳，也不撞批量删除阈值
        if os.name == "nt":
            rc = subprocess.call(["cmd", "/c", "rmdir", "/s", "/q", paths.OUT])
            print("已删除整个 out/" if rc == 0 else f"删除失败（exit {rc}），请手动删 out/")
        else:
            shutil.rmtree(paths.OUT)
            print("已删除整个 out/")
        return

    removed = 0
    if os.path.isdir(paths.STATE):
        for name in os.listdir(paths.STATE):
            p = os.path.join(paths.STATE, name)
            if os.path.isfile(p) and (name.startswith("payload-") or name.endswith(".part")):
                os.remove(p)
                removed += 1
    # __pycache__ 也算无用产物
    for base, dirs, _files in os.walk(SCRIPTS):
        for d in list(dirs):
            if d == "__pycache__":
                rm_tree(os.path.join(base, d))
                removed += 1
    print(f"已清理 {removed} 项中间件（--all 可连 out/ 一起删）")


# ---------- 入口 ----------

def main():
    ap = argparse.ArgumentParser(description="pwnbox 构建入口：产物统一在 out/")
    sub = ap.add_subparsers(dest="cmd", required=True)

    sub.add_parser("runtime", help="编 runtime 到 out/stage")

    p = sub.add_parser("app", help="编桌面端到 out/stage")
    p.add_argument("--version", required=True)

    p = sub.add_parser("release", help="组件 + 安装器 + 校验清单")
    p.add_argument("version")
    p.add_argument("--from", dest="from_version", default="")
    p.add_argument("--from-exe", default="")
    p.add_argument("--build", action="store_true", help="顺手先编 runtime 与 app")
    p.add_argument("--keep", action="store_true", help="保留安装器中间件")

    p = sub.add_parser("bundle", help="学员整包 / 离线包")
    p.add_argument("version")
    p.add_argument("--offline", action="store_true", help="打离线一键包而不是学员整包")
    p.add_argument("--no-image", action="store_true")

    p = sub.add_parser("publish", help="上传 out/release 里的资产")
    p.add_argument("version")
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--with-offline", action="store_true")

    sub.add_parser("migrate", help="旧 dist/ 与 build/ 搬进 out/")
    sub.add_parser("status", help="查看 out/ 现状")

    p = sub.add_parser("clean", help="清中间件")
    p.add_argument("--all", action="store_true", help="连整个 out/ 一起删")

    args = ap.parse_args()

    if args.cmd == "runtime":
        build_runtime()
    elif args.cmd == "app":
        build_app(args.version)
    elif args.cmd == "release":
        build_release(args.version, args.from_version, args.from_exe, args.build, args.keep)
    elif args.cmd == "bundle":
        build_bundle(args.version, args.offline, args.no_image)
    elif args.cmd == "publish":
        publish(args.version, args.dry_run, args.with_offline)
    elif args.cmd == "migrate":
        migrate()
    elif args.cmd == "status":
        status()
    elif args.cmd == "clean":
        clean(args.all)


if __name__ == "__main__":
    main()

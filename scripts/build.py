#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""pwnbox 的构建入口 —— 一进（stage）一出（release）。

    python scripts/build.py runtime                         # 按 host 编 runtime
    python scripts/build.py runtime --target linux/arm64   # 交叉编 runtime
    python scripts/build.py app --version 0.1.3             # Windows CLI 兼容入口
    scripts/build-linux.sh 0.1.3 --arch amd64               # Linux app + runtime
    python scripts/build.py release 0.1.3 [--build]         # Windows 组件 + 安装器
    python scripts/build.py bundle 0.1.3 [--offline]        # 学员整包 / 离线包
    python scripts/build.py publish 0.1.3 [--dry-run]       # 只从 out/release 上传
    python scripts/build.py migrate                         # 旧 dist/ + build/ 搬进 out/
    python scripts/build.py status                          # 看 out/ 现状
    python scripts/build.py clean [--all]                   # 清中间件（--all 清整个 out/）

约定见 scripts/paths.py：除工具链镜像外，上传物只在 out/release/ 里；
单文件安装器的中间件（out/state/payload-<ver>.zip，约 240MB）成功后自动删除。
"""

import argparse
import os
import platform
import shutil
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import paths  # noqa: E402
import toolchain  # noqa: E402

ROOT = paths.ROOT
APP = os.path.join(ROOT, "app")
RUNTIME = os.path.join(ROOT, "runtime")
SCRIPTS = os.path.join(ROOT, "scripts")


# ---------- 基础 ----------

SUPPORTED_OS = ("windows", "linux", "darwin")
SUPPORTED_ARCH = ("amd64", "arm64")
APP_TARGET_OS = ("windows", "linux")


def command_text(cmd):
    # 保持旧 CLI 的命令行展示格式；实际执行仍通过参数列表，不经 shell 拼接。
    return " ".join(str(part) for part in cmd)


def run(cmd, cwd=ROOT, env=None, dry_run=False):
    print("  $ " + command_text(cmd))
    if dry_run:
        return
    e = os.environ.copy()
    if env:
        e.update(env)
    r = subprocess.run(cmd, cwd=cwd, env=e)
    if r.returncode != 0:
        sys.exit(f"命令失败（exit {r.returncode}）：{command_text(cmd)}")


def normalize_os(value):
    value = str(value or "").strip().lower()
    aliases = {
        "mac": "darwin",
        "macos": "darwin",
        "osx": "darwin",
        "win": "windows",
        "win32": "windows",
    }
    return aliases.get(value, value)


def normalize_arch(value):
    value = str(value or "").strip().lower()
    aliases = {
        "x86_64": "amd64",
        "x86-64": "amd64",
        "x64": "amd64",
        "aarch64": "arm64",
    }
    return aliases.get(value, value)


def parse_platform_pair(value, option):
    value = str(value or "").strip()
    if value.count("/") != 1:
        raise ValueError(f"{option} 必须是 OS/ARCH，例如 linux/amd64")
    os_name, arch = value.split("/", 1)
    os_name = normalize_os(os_name)
    arch = normalize_arch(arch)
    if not os_name or not arch:
        raise ValueError(f"{option} 必须是 OS/ARCH，例如 linux/amd64")
    return os_name, arch


def detect_host_platform():
    """返回当前构建机的规范化 host OS/arch，不依赖 Go 是否已安装。"""
    return normalize_os(platform.system()), normalize_arch(platform.machine())


def validate_platform_values(host_os, host_arch, target_os, target_arch):
    for label, value, allowed in (
        ("host OS", host_os, SUPPORTED_OS),
        ("target OS", target_os, SUPPORTED_OS),
        ("host arch", host_arch, SUPPORTED_ARCH),
        ("target arch", target_arch, SUPPORTED_ARCH),
    ):
        if value not in allowed:
            choices = ", ".join(allowed)
            raise ValueError(f"不支持的 {label} {value!r}（可选：{choices}）")


def _merge_platform_option(pair, os_value, arch_value, option):
    if pair is None:
        return os_value, arch_value
    pair_os, pair_arch = parse_platform_pair(pair, option)
    if os_value is not None and normalize_os(os_value) != pair_os:
        raise ValueError(f"{option} 与 --{option}-os 冲突")
    if arch_value is not None and normalize_arch(arch_value) != pair_arch:
        raise ValueError(f"{option} 与 --{option}-arch 冲突")
    return pair_os, pair_arch


def resolve_platform_args(args):
    """解析 host/target，默认 host 为本机；Windows 默认目标仍为 amd64。"""
    detected_os, detected_arch = detect_host_platform()

    host_os, host_arch = _merge_platform_option(
        getattr(args, "host", None),
        getattr(args, "host_os", None),
        getattr(args, "host_arch", None),
        "host",
    )
    target_os, target_arch = _merge_platform_option(
        getattr(args, "target", None),
        getattr(args, "target_os", None),
        getattr(args, "target_arch", None),
        "target",
    )

    host_os = normalize_os(host_os or detected_os)
    host_arch = normalize_arch(host_arch or detected_arch)

    # 没有显式 target 时，尊重显式设置给 Go 的 GOOS/GOARCH；否则 Windows
    # 继续保持发行链的 amd64 默认，其他 host 采用本机架构。
    if target_os is None and target_arch is None:
        env_target_os = os.environ.get("GOOS")
        env_target_arch = os.environ.get("GOARCH")
        if env_target_os or env_target_arch:
            target_os = normalize_os(env_target_os or host_os)
            target_arch = normalize_arch(env_target_arch or host_arch)
        else:
            target_os = host_os
            target_arch = "amd64" if host_os == "windows" else host_arch
    else:
        target_os = normalize_os(target_os or host_os)
        target_arch = normalize_arch(target_arch or host_arch)

    validate_platform_values(host_os, host_arch, target_os, target_arch)
    return host_os, host_arch, target_os, target_arch


def resolve_build_platform(host_os=None, host_arch=None, target_os=None, target_arch=None):
    if any(value is None for value in (host_os, host_arch, target_os, target_arch)):
        options = argparse.Namespace(
            host=None,
            host_os=host_os,
            host_arch=host_arch,
            target=None,
            target_os=target_os,
            target_arch=target_arch,
        )
        return resolve_platform_args(options)
    host_os = normalize_os(host_os)
    host_arch = normalize_arch(host_arch)
    target_os = normalize_os(target_os)
    target_arch = normalize_arch(target_arch)
    validate_platform_values(host_os, host_arch, target_os, target_arch)
    return host_os, host_arch, target_os, target_arch


def validate_host_identity(host_os, host_arch, dry_run=False):
    if dry_run:
        return
    detected_os, detected_arch = detect_host_platform()
    if (host_os, host_arch) != (detected_os, detected_arch):
        raise ValueError(
            "声明的 host 与当前构建机不一致："
            f"host={host_os}/{host_arch}，实际={detected_os}/{detected_arch}；"
            "跨平台预览请加 --dry-run"
        )


def validate_app_platform(host_os, host_arch, target_os, target_arch, dry_run=False):
    validate_platform_values(host_os, host_arch, target_os, target_arch)
    validate_host_identity(host_os, host_arch, dry_run=dry_run)
    if target_os not in APP_TARGET_OS:
        if target_os == "darwin" and dry_run:
            return
        raise ValueError(
            f"build.py app 暂不支持 target {target_os}/{target_arch}；"
            "macOS 请使用 scripts/build-macos.sh"
        )
    if not dry_run and (host_os, host_arch) != (target_os, target_arch):
        raise ValueError(
            "Wails app 需要原生 CGO 构建：host 与 target 必须一致，"
            f"当前 host={host_os}/{host_arch} target={target_os}/{target_arch}；"
            "跨架构请先准备对应的原生 Linux/macOS/Windows 构建环境，runtime 可单独交叉编译"
        )


def runtime_artifact_name(target_os, target_arch):
    suffix = ".exe" if target_os == "windows" else ""
    return f"runtime_{target_os}_{target_arch}{suffix}"


def app_artifact_name(target_os, target_arch):
    # pwnbox.exe 是 Windows 0.1.x 客户端与打包脚本的兼容契约；其它平台显式带平台与架构。
    if target_os == "windows" and target_arch == "amd64":
        return "pwnbox.exe"
    suffix = ".exe" if target_os == "windows" else ""
    return f"pwnbox_{target_os}_{target_arch}{suffix}"


def app_wails_output_name(target_os):
    return "pwnbox.exe" if target_os == "windows" else "pwnbox"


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


def validate_toolchain(kind, binary="go", module=None):
    try:
        if kind == "go":
            return toolchain.validate_go(binary, module)
        return toolchain.validate_wails(binary)
    except (OSError, ValueError) as exc:
        sys.exit(str(exc))


# ---------- 编译 ----------

def build_runtime(host_os=None, host_arch=None, target_os=None, target_arch=None,
                  dry_run=False):
    host_os, host_arch, target_os, target_arch = resolve_build_platform(
        host_os, host_arch, target_os, target_arch)
    validate_host_identity(host_os, host_arch, dry_run=dry_run)

    name = runtime_artifact_name(target_os, target_arch)
    out = os.path.join(paths.STAGE, name)
    print(f"[runtime] host {host_os}/{host_arch} → target {target_os}/{target_arch} → {paths.rel(out)}")
    print("      env CGO_ENABLED=0 GOOS={} GOARCH={}".format(target_os, target_arch))
    cmd = ["go", "build", "-mod=readonly", "-buildvcs=false",
           "-ldflags=-s -w", "-trimpath", "-o", out, "./cmd/runtime"]
    if not dry_run:
        need_tool("go", "安装 go.mod 指定的 Go toolchain，并确认 go 在 PATH 中")
        validate_toolchain("go", module="runtime")
        paths.ensure(paths.STAGE)
    run(cmd, cwd=RUNTIME,
        env={"CGO_ENABLED": "0", "GOOS": target_os, "GOARCH": target_arch},
        dry_run=dry_run)
    if dry_run:
        return

    # 源码树里那份 go build 默认产物是历史遗留，只清理当前目标的副本。
    stale = os.path.join(RUNTIME, name)
    if os.path.exists(stale):
        os.remove(stale)
        print("      已删源码树里的旧 runtime 副本")
    print(f"      {paths.human(os.path.getsize(out))}")


def build_app(version, host_os=None, host_arch=None, target_os=None, target_arch=None,
              dry_run=False):
    host_os, host_arch, target_os, target_arch = resolve_build_platform(
        host_os, host_arch, target_os, target_arch)
    validate_app_platform(host_os, host_arch, target_os, target_arch, dry_run=dry_run)

    name = app_artifact_name(target_os, target_arch)
    source_name = app_wails_output_name(target_os)
    out = os.path.join(paths.STAGE, name)
    print(f"[app] 版本 {version} host {host_os}/{host_arch} → "
          f"target {target_os}/{target_arch} → {paths.rel(out)}")

    # Wails 在 Linux 通过 cgo 链接 WebKitGTK；明确打开 cgo，避免继承 shell 中的 CGO_ENABLED=0。
    env = {"GOOS": target_os, "GOARCH": target_arch}
    if target_os == "linux":
        env["CGO_ENABLED"] = "1"
        print("      env CGO_ENABLED=1 GOOS={} GOARCH={} tags=webkit2_41".format(
            target_os, target_arch))
    else:
        print("      env GOOS={} GOARCH={}".format(target_os, target_arch))

    cmd = ["wails", "build", "-clean", "-s", "-platform",
           f"{target_os}/{target_arch}", "-o", source_name]
    if target_os == "linux":
        cmd += ["-tags", "webkit2_41"]
    cmd += ["-ldflags", f"-X main.appVersion={version}"]

    if not dry_run:
        wails_version = toolchain.expected_wails_version()
        need_tool("wails", "go install github.com/wailsapp/wails/v2/cmd/wails@v" +
                  wails_version)
        validate_toolchain("go", module="app")
        validate_toolchain("wails", binary="wails")
        paths.ensure(paths.STAGE)
    run(cmd, cwd=APP, env=env, dry_run=dry_run)
    if dry_run:
        return

    src = os.path.join(APP, "build", "bin", source_name)
    if not os.path.isfile(src):
        sys.exit(f"wails 没产出 app/build/bin/{source_name}")
    shutil.copy2(src, out)
    # 源码树里另存的那份 Windows exe 是历史遗留；只处理当前 source name。
    stale = os.path.join(APP, source_name)
    if os.path.isfile(stale):
        os.remove(stale)
        print("      已删 app/ 下的旧 app 副本")
    print(f"      {paths.human(os.path.getsize(out))}")


# ---------- 打包 ----------

def build_release(version, from_version="", from_exe="", do_build=False, keep=False):
    paths.ensure()
    snap_path = os.path.join(APP, "manifest_snapshot.json")
    snap_before = b""
    host_os, host_arch = detect_host_platform()
    if do_build:
        # release / make-release / make-installer 仍是 Windows amd64 兼容链；
        # Linux/macOS 源码构建请分别使用 runtime/app 子命令或 build-linux.sh。
        build_runtime(host_os, host_arch, "windows", "amd64")
        build_app(version, host_os, host_arch, "windows", "amd64")
        if os.path.isfile(snap_path):
            snap_before = open(snap_path, "rb").read()

    release_app_name = app_artifact_name("windows", "amd64")
    release_runtime_name = runtime_artifact_name("windows", "amd64")
    for name, where in ((release_app_name, "python scripts/build.py app --version " + version),
                        (release_runtime_name, "python scripts/build.py runtime")):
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
            build_app(version, host_os, host_arch, "windows", "amd64")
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

def add_build_platform_options(parser):
    parser.add_argument("--host", metavar="OS/ARCH",
                        help="构建机平台，默认自动检测；例如 linux/amd64")
    parser.add_argument("--host-os", "--gohostos", dest="host_os", metavar="OS",
                        help="构建机 OS（windows/linux/darwin）")
    parser.add_argument("--host-arch", "--gohostarch", dest="host_arch", metavar="ARCH",
                        help="构建机架构（amd64/arm64）")
    parser.add_argument("--target", "--platform", dest="target", metavar="OS/ARCH",
                        help="目标平台，例如 linux/arm64")
    parser.add_argument("--target-os", "--goos", dest="target_os", metavar="OS",
                        help="目标 OS（windows/linux/darwin）")
    parser.add_argument("--target-arch", "--goarch", dest="target_arch", metavar="ARCH",
                        help="目标架构（amd64/arm64）")


def main():
    ap = argparse.ArgumentParser(
        description="pwnbox 构建入口：产物统一在 out/stage 等平台目录",
        epilog=("runtime/app 可用 --host OS/ARCH 与 --target OS/ARCH；"
                "Linux app + runtime 使用 scripts/build-linux.sh VERSION --arch amd64|arm64"),
        formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("runtime", help="按 host/target 编 runtime 到 out/stage")
    add_build_platform_options(p)
    p.add_argument("--dry-run", action="store_true", help="只打印命令，不调用 Go/写产物")

    p = sub.add_parser("app", help="按 host/target 编桌面端到 out/stage")
    p.add_argument("--version", required=True)
    add_build_platform_options(p)
    p.add_argument("--dry-run", action="store_true", help="只打印命令，不调用 Wails/写产物")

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

    try:
        if args.cmd == "runtime":
            host_os, host_arch, target_os, target_arch = resolve_platform_args(args)
            build_runtime(host_os, host_arch, target_os, target_arch,
                          dry_run=args.dry_run)
        elif args.cmd == "app":
            host_os, host_arch, target_os, target_arch = resolve_platform_args(args)
            build_app(args.version, host_os, host_arch, target_os, target_arch,
                      dry_run=args.dry_run)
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
    except ValueError as exc:
        ap.error(str(exc))


if __name__ == "__main__":
    main()

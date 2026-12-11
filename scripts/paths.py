#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""产物目录的唯一约定 —— 所有脚本只从这里取路径。

全部产物落在 out/，按职责分五个子目录：输入（stage）与输出（release）分开，
中间件（state）随时可删。想换根目录设环境变量 PWNBOX_OUT。

    out/
    ├── stage/       组装区：分发包形态（pwnbox.exe + runtime + qemu/ + assets/）
    ├── components/  组件包 + manifest.json（发布清单）
    ├── bundle/      学员整包 / 离线包（本地分发，不上传 Release）
    ├── release/     仅待上传的资产 + SHA256SUMS.txt
    └── state/       缓存与中间件：.release-state.json、.hash-cache.json、
                       .artifact-cache.json、artifacts.json、payload-<ver>.zip

约定：
  - 除工具链镜像（545MB，只登记不复制）外，上传物只在 release/ 里；
  - stage 是 make-release 的输入，release 是它的输出，二者不共用目录；
  - state/payload-<ver>.zip 是单文件安装器的中间件，make-installer 成功后默认删除。
"""

import os

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = os.path.abspath(os.environ.get("PWNBOX_OUT") or os.path.join(ROOT, "out"))

STAGE = os.path.join(OUT, "stage")
COMPONENTS = os.path.join(OUT, "components")
BUNDLE = os.path.join(OUT, "bundle")
RELEASE = os.path.join(OUT, "release")
STATE = os.path.join(OUT, "state")

# Cache files are shared by multiple packaging commands. Each caller supplies
# its concrete target to artifact_utils; paths.py deliberately has no global
# target default.
HASH_CACHE = os.path.join(STATE, ".hash-cache.json")
ARTIFACT_CACHE = os.path.join(STATE, ".artifact-cache.json")

ALL_DIRS = (STAGE, COMPONENTS, BUNDLE, RELEASE, STATE)


def ensure(*dirs):
    """按需建目录；不给参数就建齐五个。"""
    for d in dirs or ALL_DIRS:
        os.makedirs(d, exist_ok=True)


def rel(path):
    """仓库内相对路径，打印用。"""
    return os.path.relpath(path, ROOT).replace(os.sep, "/")


def human(n):
    if n < 1 << 10:
        return f"{n} B"
    if n < 1 << 20:
        return f"{n / 1024:.0f} KB"
    if n < 1 << 30:
        return f"{n / (1 << 20):.1f} MB"
    return f"{n / (1 << 30):.2f} GB"

# scripts

构建、镜像制作、打包与发布脚本，全部使用 Python 标准库（3.9+）或 Bash，请在**仓库根目录**执行。

产物统一输出到 `out/`（路径约定见 `paths.py`，可用 `PWNBOX_OUT` 覆盖）：

```text
out/stage       编译好的各平台 app、runtime 与静态资产
out/components  Windows 组件 zip、manifest.json 与增量补丁
out/bundle      本地离线分发包（不上传 Release）
out/release     待上传到 GitHub Release 的正式产物与 SHA256SUMS.txt
out/state       缓存、临时中间件与上传索引
```

## 脚本一览

| 文件 | 用途 |
|---|---|
| `build.py` | 统一构建入口：`runtime` / `app` / `release` / `bundle` / `publish` / `status` / `clean` |
| `build-macos.sh` | macOS `.app` 构建与签名脚本（同时编入同架构 runtime） |
| `build-linux.sh` | Linux app 与 runtime 构建脚本（自动传入 `-tags webkit2_41`） |
| `paths.py` | `out/` 目录路径定义 |
| `toolchain.py` | 从 `go.mod` 读取并校验 Go 与 Wails CLI 版本 |
| `components.json` | 组件版本配置（runtime / qemu / kernel / image） |
| `qemu-components.lock.json` | 独立发布的便携 QEMU 组件锁定文件 |
| `make-release.py` | 生成 Windows 组件包、`manifest.json` 与 bsdiff 增量补丁 |
| `make-installer.py` | 组装 Windows 单文件 full 安装器 |
| `make-platform-package.py` | 打包 macOS / Linux 精简包与 full 包 |
| `make-package.py` / `make-offline.py` | 生成本地学员分发包与离线一键包（输出至 `out/bundle/`） |
| `stage-qemu.py` / `qemu-component.py` | 便携 QEMU 的收集、打包与校验 |
| `platform-components.py` / `materialize-full-assets.py` | 生成平台组件清单并校验 full 包内的共享内核与镜像 |
| `gen-sums.py` / `list-release-assets.py` / `upload-release.py` | 生成 `SHA256SUMS.txt`、上传索引及手动发布 |
| `verify-windows-installer.py` | 校验 Windows 单文件安装器结构与载荷完整性 |
| `build-pwn-image.py` | 工具链镜像的导出、打包、导入与增量加层 |
| `pwnbox_dbg.py` | 容器内预装的 `pwndbg` 分屏联动模块源码 |

## 常用命令

```bash
# 编译与打包（Windows 本地发布链）
python scripts/build.py release <ver> --build
python scripts/build.py publish <ver> --dry-run
python scripts/build.py publish <ver>          # 需要 GITHUB_TOKEN

# 生成本地离线包（不上传 Release）
python scripts/build.py bundle <ver> --offline

# 查看产物状态与清理
python scripts/build.py status
python scripts/build.py clean                  # 清理中间件
python scripts/build.py clean --all            # 删除整个 out/
```

完整的跨平台编译与 CI 发版说明见 [docs/build.md](../docs/build.md)。

## 更新 `pwnbox_dbg.py`

`pwnbox_dbg.py` 预装在容器的 Python 虚拟环境中，更新时不需要重导整个镜像，直接追加一层即可：

```bash
mkdir -p .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages
cp scripts/pwnbox_dbg.py .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages/
PWNBOX_HOME=/path/to/data python3 scripts/build-pwn-image.py --add-layer
```

不要把该文件放进 `/root/workspace`，避免污染工作目录。

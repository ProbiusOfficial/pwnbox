# scripts

构建与打包脚本。纯标准库 Python（3.8+），在**仓库根目录**执行。

所有产物统一落在 `out/`，路径只在 `paths.py` 里定义一次：

```
out/stage       组装区（分发包形态）
out/components  组件 zip + manifest.json
out/bundle      学员整包 / 离线包（不上传）
out/release     只放要上传的（主程序、清单、安装器、SHA256SUMS.txt）
out/state       缓存与中间件（.release-state.json、artifacts.json、payload-*.zip）
```

| 文件 | 用途 |
|---|---|
| `paths.py` | 产物目录的唯一约定（`out/` 五个子目录），其它脚本都从这里取路径。 |
| `artifact_utils.py` | 共享哈希缓存、内容键、安全路径、确定性 ZIP 与原子写入。 |
| `toolchain.py` | 从三个 `go.mod` 与 app Wails 依赖派生并校验精确工具链版本。 |
| `requirements-release-windows.lock` | Windows Release 的 `bsdiff4` wheel 版本与 SHA256 锁。 |
| `test_artifact_utils.py` | 产物缓存、路径、确定性、去重、schema 4 与 vendor 钉住测试。 |
| `build.py` | 构建入口：`runtime` / `app` / `release` / `bundle` / `publish` / `migrate` / `status` / `clean`。日常只需要它。 |
| `components.json` | 组件版本表（runtime / qemu / kernel / image），组件内容变了就在这里升版本号。 |
| `make-release.py` | 生成 4 个组件包 + `manifest.json`（schema 4，顶层保留 Windows 镜像）+ bsdiff，并同步 `out/release`。内容没变就复用上次的包。 |
| `make-installer.py` | 从 `out/stage` 直接打单文件安装器（payload 追加在 exe 末尾自解包，不依赖 7-Zip / NSIS）。 |
| `make-package.py` | 把 `out/stage` 打成学员分发包 `out/bundle/pwnbox-sandbox-win64.zip`（仅本地/离线用，不上传）。 |
| `make-offline.py` | 把组件包合成离线一键包 `out/bundle/pwnbox-offline-<ver>-win64.zip`。 |
| `make-platform-package.py` | 生成确定性的 macOS `.app.zip` 与 Linux app+runtime `.tar.gz`。 |
| `gen-sums.py` | 生成 `SHA256SUMS.txt` 与绑定 commit/ref/channel 的上传索引 `artifacts.json`。 |
| `list-release-assets.py` | 按索引列出待上传资产（CI 用）。 |
| `upload-release.py` | 手动上传（读索引，可重复运行，已传且哈希一致会跳过）。 |
| `build-pwn-image.py` | 工具链镜像的导出 / 构造 OCI archive / 导入 / 增量加层（`--export` / `--build-archive` / `--load` / `--add-layer`）。 |
| `pwnbox_dbg.py` | 镜像内预装的 gdb 联动模块源码。打包镜像时复制进容器的 `/opt/pwn-venv/lib/python3.12/site-packages/`。 |

## 发版顺序（线上）

```bash
python scripts/build.py release <ver> --build \
    --from <上一版> --from-exe out/state/old-<上一版>-pwnbox.exe
python scripts/build.py publish <ver> --dry-run   # 先看清单
python scripts/build.py publish <ver>             # 需要 GITHUB_TOKEN
```

`build.py release` 依次做：编（可选）→ 组件与清单 → 安装器 → 校验清单与上传索引，
结束时安装器的 `payload-<ver>.zip` 已被删除。

日常改界面只动 `pwnbox.exe` 与 `manifest.json` 两件，组件包显示「复用」、不必重传。

## 本地/离线打包

```bash
python scripts/build.py bundle <ver>              # 学员整包
python scripts/build.py bundle <ver> --offline    # 离线一键包
```

产物只留在 `out/bundle/`，不上传 Release。

## 清理

```bash
python scripts/build.py clean          # 清中间件（payload.zip、__pycache__）
python scripts/build.py clean --all    # 连 out/ 一起删
python scripts/build.py status         # 看各目录文件数与体积
```

完整流程与目录结构见 [../docs/build.md](../docs/build.md)。

## pwnbox_dbg.py

容器里 `import pwnbox_dbg` 任意目录可用（已在 pwn venv 中）。它往
`/root/workspace/.pwnbox/` 写请求文件，前端轮询到就为当前页签开分屏、在新栏里跑 gdb。

升级镜像时把它加进新层（不必重导整个镜像）：

```bash
mkdir -p .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages
cp scripts/pwnbox_dbg.py .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages/
PWNBOX_HOME=/path/to/data python scripts/build-pwn-image.py --add-layer
```

注意**不要**把它放进容器的工作目录（`/root/workspace`）—— 那里只该有题目和学员自己的文件。

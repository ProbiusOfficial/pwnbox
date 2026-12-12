# scripts

构建与打包脚本。纯标准库 Python（3.8+），在**仓库根目录**执行。

所有产物统一落在 `out/`；固定目录由 `paths.py` 定义，平台 job 的临时输入也放在该根目录：

```
out/stage       各平台 app/runtime 与 Windows 组件的组装区
out/components  Windows 组件 zip + schema 4 manifest.json + bsdiff
out/bundle      本地学员整包 / 离线包（不由 Release workflow 上传）
out/release     精确上传集合：主程序、Unix 瘦包、各平台 full、清单与校验文件
out/state       缓存、metadata 与中间件（artifacts.json、payload-*.zip 等）
```

| 文件 | 用途 |
|---|---|
| `paths.py` | 固定产物目录约定；其它脚本从这里读取 `out/` 子目录。 |
| `artifact_utils.py` | 共享哈希缓存、内容键、安全路径、确定性 ZIP 与原子写入。 |
| `toolchain.py` | 从三个 `go.mod` 与 app Wails 依赖派生并校验精确工具链版本。 |
| `requirements-release-windows.lock` | Windows Release 的 `bsdiff4` wheel 版本与 SHA256 锁。 |
| `test_artifact_utils.py` | 产物缓存、路径、确定性、去重、schema 4 与 vendor 钉住测试。 |
| `build.py` | 构建入口：`runtime` / `app` / `release` / `bundle` / `publish` / `migrate` / `status` / `clean`。 |
| `components.json` | Windows 组件版本表（runtime / qemu / kernel / image）；组件内容变化时升版本。 |
| `qemu-components.lock.json` | 独立原生 QEMU 组件总锁，按平台固定组件版本、Release tag、资产/metadata SHA 与内容指纹。 |
| `make-release.py` | 生成 Windows 组件包、schema 4 清单与 bsdiff，并同步 `out/release`；内容未变时复用组件包。 |
| `make-installer.py` | 按 Windows channel 的精确 manifest 文件集生成单文件 full `.exe`；payload 含 app、runtime、QEMU、kernel/initramfs 与 OCI image。 |
| `make-package.py` | 把 `out/stage` 打成学员分发包 `out/bundle/pwnbox-sandbox-win64.zip`（仅本地/离线用）。 |
| `make-offline.py` | 把组件包合成离线一键包 `out/bundle/pwnbox-offline-<ver>-win64.zip`。 |
| `install-macos-intel-qemu.sh` | 在 Intel macOS runner 上按固定 formula、bottle 与 SHA 安装 QEMU 运行时依赖，避免 Homebrew 当前 formula 触发整棵源构建。 |
| `install-macos-arm64-qemu.sh` | 在 Apple Silicon runner 上安装固定 formula 与 bottle 的 QEMU，供独立组件工作流使用。 |
| `stage-qemu.py` | 在目标原生 runner 上把 Homebrew 或 Ubuntu 22.04 dpkg QEMU 便携化；收集二进制、依赖、插件、x86 固件、许可/来源 metadata，并校验架构、文件哈希、动态依赖与 `--version`。 |
| `qemu-component.py` | 把原生 QEMU payload 确定性打包为平台组件，按 lock 验证 archive/metadata/逐文件记录，安全解包并交叉验证 full fragment。 |
| `platform-components.py` | 用 QEMU metadata、`components.json` 与已评审 Windows schema 4 快照生成 Unix full fragment；full 的 runtime/QEMU 为 bundled，瘦 snapshot 的 QEMU 为 system provider，kernel/image 复用共享锁定节点。 |
| `materialize-full-assets.py` | 按平台 fragment 校验 kernel ZIP 与 OCI tar，物化恰好一对 amd64 kernel/initramfs 和一个镜像，输出逐文件 metadata。 |
| `make-platform-package.py` | 生成确定性的 Unix 瘦包和 full 包：macOS `.app` ZIP、Linux app+runtime tar.gz；full 会强制检查 runtime、QEMU、amd64 boot pair、唯一 OCI image 与文档。 |
| `gen-sums.py` | 遍历 schema 4 各 channel 的 app、patch、component 与可选 `bundles.full`，生成 `SHA256SUMS.txt` 和绑定 commit/ref/channel 的上传索引。 |
| `list-release-assets.py` | 按索引列出待上传资产（CI 用）。 |
| `upload-release.py` | 手动上传（读索引，可重复运行，已传且哈希一致会跳过）。 |
| `build-pwn-image.py` | 工具链镜像的导出 / 构造 OCI archive / 导入 / 增量加层。 |
| `pwnbox_dbg.py` | 镜像内预装的 gdb 联动模块源码。 |

## 发版顺序（线上）

QEMU components workflow 只在组件 tag 或手动触发时运行：`darwin-amd64`、
`darwin-arm64`、`linux-amd64` 分别在原生 runner 上 stage 一次，输出确定性 ZIP、metadata、
逐平台 lock、GitHub asset digest 与 provenance。`qemu-components.lock.json` 经评审提交后，
app 的 Release workflow 只下载并验证锁定组件，不再重复安装 Homebrew/apt QEMU。

Release workflow 在原生 runner 上分别出包：

1. macOS Intel 使用 `macos-15-intel`，Apple Silicon 使用 `macos-latest`；两者下载并验证
   锁定 QEMU 组件，再输出瘦 `.app.zip` 与 full `.app.zip`。
2. Linux 使用 Ubuntu 22.04；下载并验证锁定 QEMU 组件，再输出 app+runtime 瘦包与 full
   `.tar.gz`。
3. Windows job 验证并复用上一稳定版的组件，构建 app/runtime、Windows full、schema 4
   清单、补丁与精确上传索引。
4. 汇总 job 校验 tracked QEMU lock、metadata、fragment、每个 full 的内部文件及 manifest
   哈希，事务式发布 draft，读回资产集合与 GitHub digest 后才公开。

Unix full 的共享 kernel/image 复用锁是：从已提交的 Windows 内嵌快照取得资产名和文件元数据，
从上一稳定版下载同名资产，`platform-components.py` 原样复制锁定节点，
`materialize-full-assets.py` 再按节点逐项验证 size/SHA-256；最终汇总还会把构建结果与已评审
快照比较。任一内容变化都要求显式更新组件版本/快照，不能静默复用旧包。

Windows 本地发布链仍可单独运行：

```bash
python scripts/build.py release <ver> --build \
    --from <上一版> --from-exe out/state/old-<上一版>-pwnbox.exe
python scripts/build.py publish <ver> --dry-run
python scripts/build.py publish <ver>             # 需要 GITHUB_TOKEN
```

`build.py release` 依次执行构建（可选）→ Windows 组件与清单 → full 安装器 → 校验清单与
上传索引；结束时安装器中间件 `payload-<ver>.zip` 已删除。Unix 瘦包/full 依赖原生 GUI 与
包管理器环境，应由 workflow 的对应平台 job 构建。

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

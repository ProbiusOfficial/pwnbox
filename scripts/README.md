# scripts

构建与打包脚本。纯标准库 Python（3.8+），在**仓库根目录**执行。

| 文件 | 用途 |
|---|---|
| `build-pwn-image.py` | 工具链镜像的导出 / 构造 OCI archive / 导入 / 增量加层（`--export` / `--build-archive` / `--load` / `--add-layer`）。 |
| `make-release.py` | 生成**发布资产**：`dist/components/` 下 4 个组件包 + `manifest.json`（schema 3）。内容没变就复用上次的包，发版只传 app 与 manifest。 |
| `components.json` | 组件版本表（runtime / qemu / kernel / image），组件内容变了就在这里升版本号。 |
| `make-installer.py` | 把 `dist/pwnbox-sandbox/` 打成单文件安装器 `dist/pwnbox-full-setup-<版本>-win64.exe`。payload 追加在 exe 末尾自解包，不依赖 7-Zip / NSIS。**仅本地分发用，不再上传。** |
| `make-package.py` | 把 `dist/pwnbox-sandbox/` 打成学员分发包 `dist/pwnbox-sandbox-win64.zip`。**仅本地/离线教学用，不再上传**——线上分发走 `make-release.py` 的组件资产。 |
| `pwnbox_dbg.py` | 镜像内预装的 gdb 联动模块源码。打包镜像时复制进容器的 `/opt/pwn-venv/lib/python3.12/site-packages/`。 |

## 发版顺序（线上）

1. `wails build -clean -s -o pwnbox.exe -ldflags "-X main.appVersion=<ver>"`
2. 复制到 `dist/pwnbox-sandbox/`
3. `python scripts/make-release.py --version <ver> --from <上一版> --from-exe <旧exe>`
4. 上传 Release：`manifest.json` + `pwnbox.exe` + 本次变化的组件包 + `.bsdiff`
5. 重新生成 `dist/SHA256SUMS.txt`

日常改界面只动 `pwnbox.exe` 与 `manifest.json` 两件，组件包会显示"复用"、不必重传。

## 本地/离线打包

1. `python scripts/make-installer.py` → 全量安装器（自带运行时/QEMU/内核，不含镜像）
2. `python scripts/make-package.py` → 685 MB 学员包（含镜像，供离线教学）
3. 这两个产物**只留在本地**，不再上传 Release。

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

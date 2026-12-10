# scripts

构建与打包脚本。纯标准库 Python（3.8+），在**仓库根目录**执行。

| 文件 | 用途 |
|---|---|
| `build-pwn-image.py` | 工具链镜像的导出 / 构造 OCI archive / 导入 / 增量加层（`--export` / `--build-archive` / `--load` / `--add-layer`）。 |
| `make-installer.py` | 把 `dist/pwnbox-sandbox/` 打成单文件安装器 `dist/pwnbox-setup-<版本>-win64.exe`。payload 追加在 exe 末尾自解包，不依赖 7-Zip / NSIS。 |
| `make-package.py` | 把 `dist/pwnbox-sandbox/` 打成学员分发包 `dist/pwnbox-sandbox-win64.zip`。顶层带 `pwnbox-sandbox/` 目录，中文文件名用 `zipfile` 写入（7z 的通配会漏掉）。 |
| `pwnbox_dbg.py` | 镜像内预装的 gdb 联动模块源码。打包镜像时复制进容器的 `/opt/pwn-venv/lib/python3.12/site-packages/`。 |

## 打包顺序

1. `wails build -clean -o pwnbox.exe`，把产物复制到 `dist/pwnbox-sandbox/`
2. `python scripts/make-installer.py`
3. `python scripts/make-package.py`
4. 重新生成 `dist/SHA256SUMS.txt`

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

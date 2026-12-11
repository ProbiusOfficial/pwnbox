# -*- coding: utf-8 -*-
import argparse
import glob
import hashlib
import io
import json
import os

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_DIST = os.path.join(ROOT, "dist")


def sha(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for c in iter(lambda: f.read(8 << 20), b''):
            h.update(c)
    return h.hexdigest()


def build_rows(dist, version):
    rows = [
        ('pwnbox-sandbox/pwnbox.exe', 'pwnbox.exe    # 主程序（Release 资产名就叫这个）'),
        (f'pwnbox-full-setup-{version}-win64.exe',
         f'pwnbox-full-setup-{version}-win64.exe    # 全量安装器（自带运行时/QEMU/内核）'),
    ]

    manifest_path = os.path.join(dist, 'components', 'manifest.json')
    if os.path.isfile(manifest_path):
        with open(manifest_path, 'r', encoding='utf-8') as f:
            m = json.load(f)
        for comp in m.get('components', []):
            asset = comp.get('asset', '')
            if not asset:
                continue
            if comp.get('kind') == 'file':
                rows.append((f'pwnbox-sandbox/assets/{asset}', f'{asset}    # 组件：{comp.get("id")}'))
            else:
                rows.append((f'components/{asset}', f'{asset}    # 组件：{comp.get("id")}'))
        for p in m.get('app', {}).get('patches', []):
            asset = p.get('asset', '')
            if asset:
                rows.append((f'components/{asset}', f'{asset}    # 增量补丁（{p.get("from")} → {version}）'))
    else:
        for pat, desc in [
            ('components/pwnbox-runtime-*-win64.zip', '组件：运行时'),
            ('components/pwnbox-qemu-*-win64.zip', '组件：QEMU'),
            ('components/pwnbox-kernel-*.zip', '组件：内核与 initramfs'),
            ('pwnbox-sandbox/assets/pwnbox-pwn-ubuntu24.oci.tar', '工具链镜像（组件）'),
            ('components/pwnbox-*.bsdiff', '增量补丁'),
        ]:
            for match in sorted(glob.glob(os.path.join(dist, pat))):
                rel = os.path.relpath(match, dist).replace(os.sep, '/')
                rows.append((rel, f'{os.path.basename(match)}    # {desc}'))

    rows.extend([
        ('pwnbox-sandbox-win64.zip', 'pwnbox-sandbox-win64.zip    # 学员全量包（仅本地/离线用，不上传）'),
        (f'pwnbox-offline-{version}-win64.zip', f'pwnbox-offline-{version}-win64.zip    # 离线包（一键装齐，导入用）'),
    ])
    return rows


def main():
    ap = argparse.ArgumentParser(description='生成 dist/SHA256SUMS.txt')
    ap.add_argument('--dist', default=DEFAULT_DIST, help='dist 目录路径')
    ap.add_argument('--version', default='0.1.1', help='版本号（默认 0.1.1）')
    args = ap.parse_args()

    lines = []
    for rel, label in build_rows(args.dist, args.version):
        p = os.path.join(args.dist, rel)
        # 清理后某些产物会被删掉（可重打），清单只列实际存在的，不留 MISSING 噪音
        if not os.path.exists(p):
            continue
        lines.append(sha(p) + '  ' + label)

    out = os.path.join(args.dist, 'SHA256SUMS.txt')
    io.open(out, 'w', encoding='utf-8', newline='\n').write('\n'.join(lines) + '\n')
    print(io.open(out, encoding='utf-8').read())


if __name__ == '__main__':
    main()

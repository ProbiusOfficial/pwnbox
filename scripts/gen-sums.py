# -*- coding: utf-8 -*-
import hashlib
import io
import os

DIST = 'C:/Users/admin/Desktop/pwnbox/dist'


def sha(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for c in iter(lambda: f.read(8 << 20), b''):
            h.update(c)
    return h.hexdigest()


rows = [
    ('pwnbox-sandbox/pwnbox.exe', 'pwnbox.exe    # 主程序（Release 资产名就叫这个）'),
    ('pwnbox-full-setup-0.1.1-win64.exe', 'pwnbox-full-setup-0.1.1-win64.exe    # 全量安装器（自带运行时/QEMU/内核）'),
    ('components/pwnbox-runtime-1.0.0-win64.zip', 'pwnbox-runtime-1.0.0-win64.zip    # 组件：运行时'),
    ('components/pwnbox-qemu-8.2.0-r1-win64.zip', 'pwnbox-qemu-8.2.0-r1-win64.zip    # 组件：QEMU'),
    ('components/pwnbox-kernel-6.12-lts-r1.zip', 'pwnbox-kernel-6.12-lts-r1.zip    # 组件：内核与 initramfs'),
    ('pwnbox-sandbox/assets/pwnbox-pwn-ubuntu24.oci.tar', 'pwnbox-pwn-ubuntu24.oci.tar    # 工具链镜像（组件）'),
    ('components/pwnbox-0.1.0-to-0.1.1.bsdiff', 'pwnbox-0.1.0-to-0.1.1.bsdiff    # 增量补丁（0.1.0 → 0.1.1）'),
    ('pwnbox-sandbox-win64.zip', 'pwnbox-sandbox-win64.zip    # 学员全量包（仅本地/离线用，不上传）'),
    ('pwnbox-offline-0.1.1-win64.zip', 'pwnbox-offline-0.1.1-win64.zip    # 离线包（一键装齐，导入用）'),
]

lines = []
for rel, label in rows:
    p = os.path.join(DIST, rel)
    # 清理后某些产物会被删掉（可重打），清单只列实际存在的，不留 MISSING 噪音
    if not os.path.exists(p):
        continue
    lines.append(sha(p) + '  ' + label)

out = os.path.join(DIST, 'SHA256SUMS.txt')
io.open(out, 'w', encoding='utf-8', newline='\n').write('\n'.join(lines) + '\n')
print(io.open(out, encoding='utf-8').read())

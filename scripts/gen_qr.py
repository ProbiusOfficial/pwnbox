#!/usr/bin/env python3
"""生成 pwnbox 风格的赞助二维码。

    python scripts/gen_qr.py

输出：app/frontend/src/assets/images/sponsor.png
风格：纸色底（--surface）+ 墨色模块（--ink）+ 中心品牌标记（含 --primary 小块）。

参数是调出来的，别随手改：
- ECC = Q（25%）：中心标记只覆盖约 1.6% 面积，Q 足够，且模块数从 41 降到 33，
  同样显示尺寸下每个模块更大，手机上更好扫。
- 模块保持直角实心：加圆角会在相邻模块交界处咬出小孔，看起来像脏点（rad=0.14 时尤其明显）。
- 中心标记内径 4.2 模块：实测到 5.4 模块时 OpenCV 就解不出来了。
"""
import sys
from pathlib import Path

import qrcode
from PIL import Image, ImageDraw

URL = "https://qr.alipay.com/tsx17272tzjokznizoqcwa2"
OUT = Path(__file__).resolve().parents[1] / "app/frontend/src/assets/images/sponsor.png"

CREAM = (252, 250, 245)   # --surface
INK = (33, 31, 25)        # --ink
PRIM = (212, 74, 42)      # --primary
LINE = (226, 221, 207)    # 标记块的描边

B = 26     # 每模块像素
Q = 4      # 静区模块数（扫码必需，缺了会扫不出来）


def main() -> int:
    qr = qrcode.QRCode(error_correction=qrcode.constants.ERROR_CORRECT_Q, border=0)
    qr.add_data(URL)
    qr.make(fit=True)
    m = qr.get_matrix()
    n = len(m)
    side = (n + Q * 2) * B

    img = Image.new("RGB", (side, side), CREAM)
    d = ImageDraw.Draw(img)

    for y in range(n):
        for x in range(n):
            if m[y][x]:
                X, Y = (x + Q) * B, (y + Q) * B
                d.rectangle([X, Y, X + B - 1, Y + B - 1], fill=INK)

    # 中心品牌标记：24x24 viewBox 的品牌图形，8 倍超采样后缩小
    S = int(B * 4.2)
    pad = int(S * 0.12)
    total = S + pad * 2
    x0 = side // 2 - total // 2
    d.rounded_rectangle([x0, x0, x0 + total, x0 + total],
                        radius=int(total * 0.24), fill=CREAM, outline=LINE, width=2)

    sc = 8
    mk = Image.new("RGBA", (24 * sc, 24 * sc), (0, 0, 0, 0))
    md = ImageDraw.Draw(mk)
    sw = int(1.5 * sc)
    md.rounded_rectangle([2.5 * sc, 2.5 * sc, 21.5 * sc, 21.5 * sc],
                         radius=5 * sc, outline=INK + (255,), width=sw)
    # P：竖笔 + 右半圆碗
    md.line([(9.2 * sc, 17.0 * sc), (9.2 * sc, 7.0 * sc)], fill=INK + (255,), width=sw)
    md.arc([7.8 * sc, 7.0 * sc, 15.4 * sc, 14.6 * sc],
           start=-90, end=90, fill=INK + (255,), width=sw)
    md.line([(11.6 * sc, 14.6 * sc), (9.2 * sc, 14.6 * sc)], fill=INK + (255,), width=sw)
    md.rounded_rectangle([15.7 * sc, 15.3 * sc, 18.7 * sc, 18.3 * sc],
                         radius=.6 * sc, fill=PRIM + (255,))
    mk = mk.resize((S, S), Image.LANCZOS)
    img.paste(mk, (x0 + pad, x0 + pad), mk)

    OUT.parent.mkdir(parents=True, exist_ok=True)
    img.save(OUT, optimize=True)
    print(f"wrote {OUT}  {img.size[0]}x{img.size[1]}  modules={n}")

    # 自检：两种解码器 + 多个显示尺寸
    try:
        import cv2
        import numpy as np

        def ok(im):
            got = cv2.QRCodeDetector().detectAndDecode(
                cv2.cvtColor(np.array(im), cv2.COLOR_RGB2BGR))[0]
            return got == URL

        for px in (0, 240, 168, 132):
            t = img if px == 0 else img.resize((px, px), Image.LANCZOS)
            print(f"  cv2   {px or 'native':>6}  {'OK' if ok(t) else 'FAIL'}")
    except ImportError:
        print("  (cv2 未安装，跳过自检)")

    return 0


if __name__ == "__main__":
    sys.exit(main())

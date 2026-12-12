#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把生图产出的方形图片加工成 AgentAwake 的图标资产。

用法（在仓库根目录执行）：

    python tools/make-icons.py <源图> [留白百分比]

例：
    python tools/make-icons.py %USERPROFILE%\\Downloads\\logo.png 0.8

流程：从四边泛洪去掉「与边缘连通的纯白」→ 裁到内容包围盒 → 补成正方形画布
（四周留白占边长 percentage，默认 0.8）→ LANCZOS 导出多尺寸 PNG 与多尺寸 ICO。

产出（相对仓库根目录，直接覆盖）：
    panel/assets/icon-{16,20,24,32,48,64,128,256,512}.png
    panel/web/icon.png          面板标题栏用，256
    panel/icon.ico              托盘/面板 exe 图标
    cli/icon.ico                awake.exe 图标

写完还要重生成资源，否则 exe 里还是旧图标：
    cd panel && go generate ./...            # 需要 go-winres
    cd cli && go-winres simply --icon icon.ico
"""
import os
import sys
from collections import deque

import numpy as np
from PIL import Image, ImageFilter

SIZES = [16, 20, 24, 32, 48, 64, 128, 256, 512]
ICO_SIZES = [(16, 16), (20, 20), (24, 24), (32, 32), (40, 40), (48, 48), (64, 64), (128, 128), (256, 256)]


def strip_outer_white(img):
    """把与图像四边连通的近白像素设为透明，返回 RGBA 图。

    JPEG 没有 alpha，生图的外围白底只能这样判断：纯白 + 与边缘连通。
    只吃外部，画里本来就白的地方（没连到边框）保留。
    """
    w, h = img.size
    mn = np.asarray(img).min(axis=2)
    seed = mn >= 248
    outside = np.zeros((h, w), bool)
    q = deque()
    for x in range(w):
        for y in (0, h - 1):
            if seed[y, x] and not outside[y, x]:
                outside[y, x] = True
                q.append((y, x))
    for y in range(h):
        for x in (0, w - 1):
            if seed[y, x] and not outside[y, x]:
                outside[y, x] = True
                q.append((y, x))
    while q:
        y, x = q.popleft()
        for ny, nx in ((y - 1, x), (y + 1, x), (y, x - 1), (y, x + 1)):
            if 0 <= ny < h and 0 <= nx < w and seed[ny, nx] and not outside[ny, nx]:
                outside[ny, nx] = True
                q.append((ny, nx))
    alpha = np.where(outside, 0, 255).astype(np.uint8)
    am = Image.fromarray(alpha, "L").filter(ImageFilter.GaussianBlur(0.8))
    out = img.convert("RGBA")
    out.putalpha(am)
    return out


def main():
    if len(sys.argv) < 2:
        print(__doc__)
        return 2
    src = sys.argv[1]
    margin_pct = float(sys.argv[2]) if len(sys.argv) > 2 else 0.8
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

    art = strip_outer_white(Image.open(src).convert("RGB"))
    box = art.getbbox()
    if not box:
        print("源图看起来是全白，没有内容可裁", file=sys.stderr)
        return 1
    art = art.crop(box)

    # 补成正方形并留白，小尺寸下图标才不会贴边、和系统其他图标一样有呼吸感
    side = max(art.size)
    pad = round(side * margin_pct / 100.0)
    canvas_side = side + pad * 2
    canvas = Image.new("RGBA", (canvas_side, canvas_side), (0, 0, 0, 0))
    canvas.paste(art, ((canvas_side - art.width) // 2, (canvas_side - art.height) // 2), art)

    for s in SIZES:
        canvas.resize((s, s), Image.LANCZOS).save(os.path.join(root, "panel", "assets", "icon-%d.png" % s))
    canvas.resize((256, 256), Image.LANCZOS).save(os.path.join(root, "panel", "web", "icon.png"))

    ico = canvas.resize((256, 256), Image.LANCZOS)
    for rel in (os.path.join("panel", "icon.ico"), os.path.join("cli", "icon.ico")):
        ico.save(os.path.join(root, rel), format="ICO", sizes=ICO_SIZES)

    print("art %dx%d, canvas %d, margin %.2f%%" % (art.width, art.height, canvas_side, margin_pct))
    print("写好了 PNG/ICO；记得重生成 syso：cd panel && go generate ./... ；cd cli && go-winres simply --icon icon.ico")
    return 0


if __name__ == "__main__":
    sys.exit(main())

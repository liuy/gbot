#!/usr/bin/env python3
"""Generate the icon surfaces from one geometry source (F4 '残影瞳').

Pure-geometry draw with Pillow, 4x supersampled then downscaled for AA.
Shape source-of-truth is the F4 design artifact (kept in the project-space
artifacts dir, not this repo):
G ring (315° sweep, gap at upper right) + eye dot with two fading echoes
(残影瞳). Desktop outputs (cmd/gbot/icon.png + icon.ico) are TRANSPARENT —
a white square block stands out against Windows titlebars/desktops. Android
outputs (app/android res mipmaps + drawable-nodpi) are WHITE-TILED — the OEM
notification pipeline extracts a bitmap app icon and the shade avatar renders
it, so it must carry the same white tile as the adaptive icon's background
layer (2026-12-12). Re-run after any design tweak:
    python3 scripts/gen-icon.py
"""
import math
import os

from PIL import Image, ImageDraw

S = 4                      # supersample factor
CANVAS = 1024 * S
CX = CY = CANVAS // 2      # ring center (48,48 in 96-space)
SCALE = CANVAS / 96.0
STROKE = int(10 * SCALE)   # ring stroke width
RING_R = int(26 * SCALE)
EYE = (int(66 * SCALE), int(44 * SCALE))
EYE_R = int(7 * SCALE)
ECHO1 = (int(57 * SCALE), int(42 * SCALE), int(5 * SCALE), 0.45)
ECHO2 = (int(48 * SCALE), int(40 * SCALE), int(3.5 * SCALE), 0.22)
CAP_R = STROKE // 2

ICO_SIZES = (16, 24, 32, 48, 64, 128, 256)

# glyph-only palette — the dark ink was chosen for contrast on a white tile;
# it stays so the mark shape is untouched (only the background/alpha changed)
INK = (34, 36, 58, 255)      # #22243A
ACCENT = (90, 120, 232, 255)  # #5A78E8


def pol(cx, cy, r, deg):
    a = math.radians(deg)
    return (cx + r * math.cos(a), cy + r * math.sin(a))


img = Image.new("RGBA", (CANVAS, CANVAS), (0, 0, 0, 0))
d = ImageDraw.Draw(img)

# echoes on their own alpha layer
echo = Image.new("RGBA", (CANVAS, CANVAS), (0, 0, 0, 0))
ed = ImageDraw.Draw(echo)
for (ex, ey, er, op) in (ECHO1, ECHO2):
    c = ACCENT[:3] + (int(255 * op),)
    ed.ellipse((ex - er, ey - er, ex + er, ey + er), fill=c)
img = Image.alpha_composite(img, echo)
d = ImageDraw.Draw(img)

# ring: 315° sweep, gap between 315°..360° (upper-right). PIL angles are
# clockwise from 3 o'clock: arc(0..315) covers the same region as the SVG's
# counterclockwise sweep — direction is irrelevant for static geometry.
# PIL strokes inward from the bbox ellipse, so bbox sits at r+CAP_R to put the
# band at r±CAP_R centered on the spec's r=26 centerline (same as the caps).
bbox = (CX - RING_R - CAP_R, CY - RING_R - CAP_R, CX + RING_R + CAP_R, CY + RING_R + CAP_R)
d.arc(bbox, start=0, end=315, fill=INK, width=STROKE)
# round caps at both arc ends
for deg in (0, 315):
    x, y = pol(CX, CY, RING_R, deg)
    r = CAP_R
    d.ellipse((x - r, y - r, x + r, y + r), fill=INK)

# F4 残影瞳：无横杠 —— S4 血脉只有环 + 眼点（demo 与桌面/移动端一致）。

# eye dot (残影瞳主瞳) — EYE/EYE_R are already supersampled canvas coords
ex, ey = EYE
d.ellipse((ex - EYE_R, ey - EYE_R, ex + EYE_R, ey + EYE_R), fill=ACCENT)

out = img.resize((1024, 1024), Image.LANCZOS)
base = os.path.join(os.path.dirname(__file__), "..", "cmd", "gbot")
png = os.path.join(base, "icon.png")
out.save(png)
print("wrote", os.path.normpath(png), out.size)

# ICO from the same 1024 master: Pillow LANCZOS-downscales each size with
# alpha preserved; the 96-space mark keeps ~17/96 padding so 16px stays legible
ico = os.path.join(base, "icon.ico")
out.save(ico, format="ICO", sizes=[(s, s) for s in ICO_SIZES])
print("wrote", os.path.normpath(ico), ICO_SIZES)

# Android bitmaps: white rounded tile + glyph, matching the adaptive icon's
# white background layer — the OEM shade avatar renders the APP icon (adaptive
# on API 26+), so every surface must carry the same white tile (2026-12-12
# design call: consistency over the disc variant). Adaptive XML alone breaks
# the bitmap-extracting notification pipeline (the "MD" default-icon bug).
# The glyph is scaled 4/3 before compositing: the adaptive foreground puts the
# ring at 62/72=86% of the visible mask, while the desktop master draws it at
# 62/96=65% — unscaled, bitmap surfaces would show a ~30% smaller mark.
MIPMAP_SIZES = {"mdpi": 48, "hdpi": 72, "xhdpi": 96, "xxhdpi": 144, "xxxhdpi": 192}
big = img.resize((CANVAS * 4 // 3, CANVAS * 4 // 3), Image.LANCZOS)
off = (big.width - CANVAS) // 2
glyph = big.crop((off, off, off + CANVAS, off + CANVAS))
tile = Image.new("RGBA", (CANVAS, CANVAS), (0, 0, 0, 0))
td = ImageDraw.Draw(tile)
tile_r = int(22 * SCALE)
td.rounded_rectangle((0, 0, CANVAS - 1, CANVAS - 1), radius=tile_r, fill=(255, 255, 255, 255))
tile = Image.alpha_composite(tile, glyph)
res = os.path.join(os.path.dirname(__file__), "..", "app", "android", "app", "src", "main", "res")
for dens, px in MIPMAP_SIZES.items():
    small = tile.resize((px, px), Image.LANCZOS)
    mdir = os.path.join(res, f"mipmap-{dens}")
    os.makedirs(mdir, exist_ok=True)
    small.save(os.path.join(mdir, "ic_launcher.png"))
# drawable-nodpi copy for notification small/large icons: mipmap ids resolve to
# the adaptive XML on API 26+ (anydpi-v26 outranks density PNGs) — SystemUI
# can't render an AdaptiveIconDrawable as the small icon and BitmapFactory.
# decodeResource returns null for it, so notifications need a plain bitmap.
nd = os.path.join(res, "drawable-nodpi")
os.makedirs(nd, exist_ok=True)
tile.resize((192, 192), Image.LANCZOS).save(os.path.join(nd, "ic_gbot.png"))
print("wrote android mipmaps", sorted(MIPMAP_SIZES.values()))

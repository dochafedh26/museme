#!/usr/bin/env python3
"""Generate MuseME brand icon assets (original linked-node M mark).

Design: bold geometric M whose two top vertices are connection nodes
(white-cored rings) joined by a faint bridge arc - Muse + ME, two
ends personally linked. Blue->cyan gradient (consent-card accent
#0A84FF family) on a dark navy rounded square. Readable at 16px:
thick strokes, no fine detail beyond the node cores.
Outputs assets/icon/: SVG master, PNG 16..1024, multi-size .ico
(normal + amber control variant), monochrome silhouette PNG.
"""
from PIL import Image, ImageDraw
import os

ROOT = os.path.join(os.path.dirname(__file__), "..", "assets", "icon")
os.makedirs(ROOT, exist_ok=True)
SS = 4  # supersample

def lerp(a, b, t):
    return tuple(int(a[i] + (b[i] - a[i]) * t) for i in range(3))

def gradient(size, c1, c2, diagonal=True):
    img = Image.new("RGB", (size, size))
    px = img.load()
    for y in range(size):
        for x in range(size):
            t = (x + y) / (2 * size) if diagonal else x / size
            px[x, y] = lerp(c1, c2, t)
    return img

def draw_icon(size, variant="normal"):
    S = size * SS
    img = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    if variant == "warning":
        bg1, bg2 = (43, 24, 8), (24, 14, 6)
        g1, g2 = (255, 159, 10), (255, 69, 58)   # amber -> red
    else:
        bg1, bg2 = (22, 35, 61), (9, 16, 32)     # navy
        g1, g2 = (10, 132, 255), (34, 211, 238)  # accent blue -> cyan
    # Background rounded square (full bleed; OS masks corners further)
    bg = gradient(S, bg1, bg2).convert("RGBA")
    mask = Image.new("L", (S, S), 0)
    ImageDraw.Draw(mask).rounded_rectangle([0, 0, S - 1, S - 1], radius=int(S * 0.22), fill=255)
    img.paste(bg, (0, 0), mask)
    d = ImageDraw.Draw(img)
    # subtle inner border
    d.rounded_rectangle([S*0.012, S*0.012, S*0.988, S*0.988], radius=int(S*0.21),
                        outline=(255, 255, 255, 36), width=max(1, int(S*0.008)))
    # M geometry (100-grid): nodes at top vertices
    def P(x, y): return (x / 100 * S, y / 100 * S)
    pts = [P(27, 74), P(27, 30), P(50, 57), P(73, 30), P(73, 74)]
    stroke = int(S * 0.125)
    # gradient-filled M via mask
    m_mask = Image.new("L", (S, S), 0)
    md = ImageDraw.Draw(m_mask)
    md.line(pts, fill=255, width=stroke, joint="curve")
    for (x, y) in (pts[0], pts[-1]):
        r = stroke / 2
        md.ellipse([x - r, y - r, x + r, y + r], fill=255)
    grad = gradient(S, g1, g2, diagonal=False).convert("RGBA")
    img.paste(grad, (0, 0), m_mask)
    d = ImageDraw.Draw(img)
    # bridge arc linking the two nodes (faint)
    arc_w = max(1, int(S * 0.022))
    d.arc([P(27, 30)[0], S*0.10, P(73, 30)[0], S*0.42], start=180, end=360,
          fill=g2 + (110,), width=arc_w)
    # node rings + white cores at top vertices
    for (x, y) in (pts[1], pts[3]):
        r = S * 0.088
        d.ellipse([x - r, y - r, x + r, y + r], fill=lerp(g1, g2, x / S) + (255,))
        r2 = S * 0.038
        d.ellipse([x - r2, y - r2, x + r2, y + r2], fill=(255, 255, 255, 255))
    return img.resize((size, size), Image.LANCZOS)

def draw_mono(size):
    S = size * SS
    img = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    d = ImageDraw.Draw(img)
    def P(x, y): return (x / 100 * S, y / 100 * S)
    pts = [P(24, 78), P(24, 26), P(50, 56), P(76, 26), P(76, 78)]
    stroke = int(S * 0.15)
    d.line(pts, fill=(255, 255, 255, 255), width=stroke, joint="curve")
    for (x, y) in (pts[0], pts[-1], pts[1], pts[3]):
        r = stroke / 2
        d.ellipse([x - r, y - r, x + r, y + r], fill=(255, 255, 255, 255))
    # node holes
    for (x, y) in (pts[1], pts[3]):
        r = S * 0.035
        d.ellipse([x - r, y - r, x + r, y + r], fill=(0, 0, 0, 0))
    return img.resize((size, size), Image.LANCZOS)

SIZES = [16, 20, 24, 32, 40, 48, 64, 128, 256, 512, 1024]
for s in SIZES:
    draw_icon(s).save(os.path.join(ROOT, f"museme-{s}.png"))
draw_icon(256, "warning").save(os.path.join(ROOT, "museme-warning-256.png"))
draw_mono(512).save(os.path.join(ROOT, "museme-mono-512.png"))
ICO_SIZES = [(16,16),(20,20),(24,24),(32,32),(40,40),(48,48),(64,64),(128,128),(256,256)]
draw_icon(256).save(os.path.join(ROOT, "museme.ico"), sizes=ICO_SIZES)
draw_icon(256, "warning").save(os.path.join(ROOT, "museme-warning.ico"), sizes=ICO_SIZES)
print("assets in", ROOT)

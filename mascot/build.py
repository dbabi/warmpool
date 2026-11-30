#!/usr/bin/env python3
"""Build Kip's images from the pixel grids in this directory.

Sources (edit these):  poses/*.json, icons/favicon.json, the GLYPHS below.
Outputs (do not edit): poses/*.png, warmpool-mascot.png/.svg, banner.png,
                       social-preview.png, icons/*.png

Usage:  python3 mascot/build.py           # check, then write every output
        python3 mascot/build.py --check   # check the grids only
        python3 mascot/build.py --verify  # check, and compare the committed PNGs
                                          # pixels with a fresh render (CI)

Standard library only. Each grid is a list of rows of palette keys; "." is
transparent. Every image is a whole-number scale of its grid, so the art
pixels stay square and sharp.
"""
import json
import os
import struct
import sys
import zlib

HERE = os.path.dirname(os.path.abspath(__file__))

# Key: (hex, name). The style guide in README.md documents each use.
PALETTE = {
    "o": ("#1f2a44", "Ink"),
    "h": ("#fffaf2", "Highlight"),
    "t": ("#fff1d6", "Top"),
    "c": ("#ffe2b8", "Cream"),
    "C": ("#f2bd82", "Cream shade"),
    "r": ("#ff6b5e", "Coral"),
    "R": ("#d9473f", "Coral shade"),
    "H": ("#e9d9d0", "Stripe shade"),
    "p": ("#ff9fb2", "Blush"),
    "f": ("#ffb63d", "Flame"),
    "F": ("#ff7a1a", "Flame core"),
    "d": ("#7a5230", "Wick"),
    "v": ("#8fe3e1", "Surface"),
    "w": ("#4fc3c7", "Water"),
    "W": ("#2a8f9a", "Deep water"),
    "s": ("#e8fbff", "Steam"),
    "S": ("#7aa6c2", "Sleep"),
    "k": ("#3a4a6b", "Camera"),
    "l": ("#9fd8ff", "Lens"),
    "y": ("#ffe066", "Spark"),
}

# 5x8 lowercase glyphs for the wordmark. "#" is ink-outlined Coral; row 6 is
# the baseline, row 7 the descender.
GLYPHS = {
    "w": [".....", ".....", "#...#", "#...#", "#.#.#", "#.#.#", ".#.#.", "....."],
    "a": [".....", ".....", ".###.", "....#", ".####", "#...#", ".####", "....."],
    "r": [".....", ".....", "#.##.", "##..#", "#....", "#....", "#....", "....."],
    "m": [".....", ".....", "##.#.", "#.#.#", "#.#.#", "#.#.#", "#.#.#", "....."],
    "p": [".....", ".....", "####.", "#...#", "#...#", "####.", "#....", "#...."],
    "o": [".....", ".....", ".###.", "#...#", "#...#", "#...#", ".###.", "....."],
    "l": ["##...", ".#...", ".#...", ".#...", ".#...", ".#...", "###..", "....."],
}


def load(path):
    with open(path) as f:
        d = json.load(f)
    return d["rows"]


def check_grid(name, rows, size=None):
    """Raise ValueError on a ragged grid, a wrong size or an unknown key."""
    if not rows:
        raise ValueError(f"{name}: empty grid")
    w = len(rows[0])
    for i, r in enumerate(rows):
        if len(r) != w:
            raise ValueError(f"{name}: row {i} has {len(r)} cells, want {w}")
        for k in r:
            if k != "." and k not in PALETTE:
                raise ValueError(f"{name}: row {i} uses unknown key {k!r}")
    if size and (w, len(rows)) != tuple(size):
        raise ValueError(f"{name}: grid is {w}x{len(rows)}, want {size[0]}x{size[1]}")


def rgba(key, bg=None):
    if key == ".":
        return bg if bg else (0, 0, 0, 0)
    v = PALETTE[key][0]
    return (int(v[1:3], 16), int(v[3:5], 16), int(v[5:7], 16), 255)


def png_bytes(rows, scale, bg=None, pad=0):
    """Encode rows at an integer scale as RGBA PNG, with pad screen pixels of bg."""
    gw, gh = len(rows[0]), len(rows)
    w, h = gw * scale + 2 * pad, gh * scale + 2 * pad
    padc = bytes(bg if bg else (0, 0, 0, 0))
    raw = bytearray()
    blank = b"\x00" + padc * w
    for _ in range(pad):
        raw += blank
    for r in rows:
        line = padc * pad + b"".join(bytes(rgba(k, bg)) * scale for k in r) + padc * pad
        raw += (b"\x00" + line) * scale
    for _ in range(pad):
        raw += blank

    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)

    ihdr = struct.pack(">IIBBBBB", w, h, 8, 6, 0, 0, 0)
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(bytes(raw), 9)) + chunk(b"IEND", b"")


def svg_text(rows, scale):
    """Vector version: one rect per horizontal run of one color."""
    gw, gh = len(rows[0]), len(rows)
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{gw*scale}" height="{gh*scale}" '
           f'viewBox="0 0 {gw} {gh}" shape-rendering="crispEdges">']
    for y, r in enumerate(rows):
        x = 0
        while x < gw:
            k = r[x]
            n = 1
            while x + n < gw and r[x + n] == k:
                n += 1
            if k != ".":
                out.append(f'<rect x="{x}" y="{y}" width="{n}" height="1" fill="{PALETTE[k][0]}"/>')
            x += n
    out.append("</svg>")
    return "\n".join(out) + "\n"


def wordmark(text, scale=2):
    """Glyph rows for text at an integer scale, with a 1-cell Ink outline."""
    gap = 1
    cells = []  # (x, y) of filled cells
    x0 = 1
    for ch in text:
        g = GLYPHS[ch]
        gw = max(len(row.rstrip(".")) for row in g)
        for y, row in enumerate(g):
            for x, c in enumerate(row):
                if c == "#":
                    for dy in range(scale):
                        for dx in range(scale):
                            cells.append((x0 + x * scale + dx, 1 + y * scale + dy))
        x0 += gw * scale + gap * scale
    w = x0 + 1
    h = 8 * scale + 2
    grid = [["."] * w for _ in range(h)]
    for x, y in cells:
        grid[y][x] = "r"
    for x, y in cells:  # shade the lower half of each letter for depth
        if y >= 1 + 6 * scale and grid[y][x] == "r":
            grid[y][x] = "R"
    filled = set(cells)
    for y in range(h):
        for x in range(w):
            if (x, y) in filled:
                continue
            if any((x + dx, y + dy) in filled for dx in (-1, 0, 1) for dy in (-1, 0, 1)):
                grid[y][x] = "o"
    return ["".join(r) for r in grid]


def paste(dst, src, ox, oy):
    for y, r in enumerate(src):
        for x, k in enumerate(r):
            if k != ".":
                dst[oy + y][ox + x] = k


def banner(mascot_rows):
    word = wordmark("warmpool", 2)
    w = 4 + 32 + 6 + len(word[0]) + 4
    h = 40
    grid = [["h"] * w for _ in range(h)]
    paste(grid, mascot_rows, 4, 4)
    paste(grid, word, 4 + 32 + 6, (h - len(word)) // 2)
    return ["".join(r) for r in grid]


def decode_png(data):
    """Return (width, height, RGBA bytes) of an 8-bit RGBA PNG with filter 0
    rows, which is what png_bytes writes."""
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        raise ValueError("not a PNG")
    pos, idat, w, h = 8, b"", 0, 0
    while pos < len(data):
        (n,) = struct.unpack(">I", data[pos:pos + 4])
        kind, body = data[pos + 4:pos + 8], data[pos + 8:pos + 8 + n]
        if kind == b"IHDR":
            w, h = struct.unpack(">II", body[:8])
            if body[8:10] != b"\x08\x06":
                raise ValueError("want 8-bit RGBA")
        elif kind == b"IDAT":
            idat += body
        pos += 12 + n
    raw = zlib.decompress(idat)
    stride = 1 + 4 * w
    out = bytearray()
    for y in range(h):
        if raw[y * stride] != 0:
            raise ValueError("row filter is not 0; was this file written by build.py?")
        out += raw[y * stride + 1:(y + 1) * stride]
    return w, h, bytes(out)


def write(path, data, mode="wb"):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, mode) as f:
        f.write(data)


def main(argv):
    poses = {}
    for name in ("float", "nap", "snap", "ready"):
        rows = load(os.path.join(HERE, "poses", f"{name}.json"))
        check_grid(f"poses/{name}.json", rows, (32, 32))
        poses[name] = rows
    fav = load(os.path.join(HERE, "icons", "favicon.json"))
    check_grid("icons/favicon.json", fav, (16, 16))
    for ch, g in GLYPHS.items():
        if len(g) != 8 or any(len(r) != 5 or set(r) - set(".#") for r in g):
            raise ValueError(f"glyph {ch!r}: want 8 rows of 5 cells of '.' or '#'")
    ban = banner(poses["float"])
    check_grid("banner", ban)
    if "--check" in argv:
        print("ok: grids, palette and glyphs are valid")
        return 0

    pngs = {os.path.join("poses", f"{n}.png"): png_bytes(r, 8) for n, r in poses.items()}
    pngs["warmpool-mascot.png"] = png_bytes(poses["float"], 8)
    pngs["banner.png"] = png_bytes(ban, 4)
    # Social preview: 1280x640, the banner at 8x centered on Highlight.
    bw, bh = len(ban[0]), len(ban)
    sp = [["h"] * 160 for _ in range(80)]
    paste(sp, ban, (160 - bw) // 2, (80 - bh) // 2)
    pngs["social-preview.png"] = png_bytes(["".join(r) for r in sp], 8)
    pngs[os.path.join("icons", "favicon-16.png")] = png_bytes(fav, 1)
    pngs[os.path.join("icons", "favicon-32.png")] = png_bytes(fav, 2)
    for s in (64, 128, 256):
        pngs[os.path.join("icons", f"icon-{s}.png")] = png_bytes(poses["float"], s // 32)
    # Avatar: 460 px square, Kip at 14x on Surface with 6 px padding.
    pngs[os.path.join("icons", "avatar-460.png")] = png_bytes(poses["float"], 14, bg=rgba("v"), pad=6)
    svg = svg_text(poses["float"], 8)

    if "--verify" in argv:
        # Compare pixels, not bytes: zlib builds may compress differently.
        stale = []
        for rel, want in sorted(pngs.items()):
            try:
                with open(os.path.join(HERE, rel), "rb") as f:
                    if decode_png(f.read()) != decode_png(want):
                        stale.append(rel)
            except (OSError, ValueError):
                stale.append(rel)
        try:
            with open(os.path.join(HERE, "warmpool-mascot.svg")) as f:
                if f.read() != svg:
                    stale.append("warmpool-mascot.svg")
        except OSError:
            stale.append("warmpool-mascot.svg")
        if stale:
            print("stale (run python3 mascot/build.py): " + ", ".join(stale))
            return 1
        print(f"ok: {len(pngs) + 1} built files match their sources")
        return 0

    for rel, data in pngs.items():
        write(os.path.join(HERE, rel), data)
    write(os.path.join(HERE, "warmpool-mascot.svg"), svg, "w")
    print("ok: wrote poses, mascot, banner, social preview and icons")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

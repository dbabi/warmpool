"""Tests for build.py: python3 -m unittest discover -s mascot"""
import os
import struct
import sys
import unittest
import zlib

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import build  # noqa: E402


def decode_png(data):
    """Return (width, height, rows of RGBA tuples) for build.py's own PNGs."""
    assert data[:8] == b"\x89PNG\r\n\x1a\n"
    pos, idat, w, h = 8, b"", 0, 0
    while pos < len(data):
        (n,) = struct.unpack(">I", data[pos:pos + 4])
        kind, body = data[pos + 4:pos + 8], data[pos + 8:pos + 8 + n]
        if kind == b"IHDR":
            w, h = struct.unpack(">II", body[:8])
        elif kind == b"IDAT":
            idat += body
        pos += 12 + n
    raw = zlib.decompress(idat)
    stride = 1 + 4 * w
    rows = []
    for y in range(h):
        line = raw[y * stride + 1:(y + 1) * stride]
        rows.append([tuple(line[i:i + 4]) for i in range(0, len(line), 4)])
    return w, h, rows


class BuildTest(unittest.TestCase):
    def test_check_grid_rejects_bad_grids(self):
        build.check_grid("ok", ["o.", ".o"], (2, 2))
        with self.assertRaises(ValueError):
            build.check_grid("ragged", ["o.", "o"])
        with self.assertRaises(ValueError):
            build.check_grid("key", ["oZ"])
        with self.assertRaises(ValueError):
            build.check_grid("size", ["oo"], (2, 2))
        with self.assertRaises(ValueError):
            build.check_grid("empty", [])

    def test_png_scales_each_art_pixel(self):
        w, h, rows = decode_png(build.png_bytes(["o.", ".r"], 3))
        self.assertEqual((w, h), (6, 6))
        ink = build.rgba("o")
        self.assertEqual(rows[0][0], ink)
        self.assertEqual(rows[2][2], ink)       # same art pixel
        self.assertEqual(rows[0][3], (0, 0, 0, 0))  # transparent
        self.assertEqual(rows[5][5], build.rgba("r"))

    def test_png_pad_and_background(self):
        bg = build.rgba("v")
        w, h, rows = decode_png(build.png_bytes(["."], 2, bg=bg, pad=1))
        self.assertEqual((w, h), (4, 4))
        self.assertTrue(all(p == bg for r in rows for p in r))

    def test_svg_merges_runs(self):
        svg = build.svg_text(["ooo.r"], 8)
        self.assertIn('<rect x="0" y="0" width="3" height="1" fill="#1f2a44"/>', svg)
        self.assertIn('<rect x="4" y="0" width="1" height="1" fill="#ff6b5e"/>', svg)
        self.assertEqual(svg.count("<rect"), 2)

    def test_wordmark_is_outlined_and_valid(self):
        rows = build.wordmark("warmpool", 2)
        build.check_grid("wordmark", rows)
        self.assertEqual(len(rows), 18)
        # every filled cell is fenced by ink or more fill: no bare edge
        for y, r in enumerate(rows):
            for x, k in enumerate(r):
                if k in "rR":
                    for dx, dy in ((1, 0), (-1, 0), (0, 1), (0, -1)):
                        self.assertNotEqual(rows[y + dy][x + dx], ".")

    def test_sources_are_valid(self):
        self.assertEqual(build.main(["--check"]), 0)

    def test_decode_png_round_trip(self):
        w, h, px = build.decode_png(build.png_bytes(["or", ".h"], 2))
        self.assertEqual((w, h), (4, 4))
        self.assertEqual(px[0:4], bytes(build.rgba("o")))
        self.assertEqual(px[8:12], bytes(build.rgba("r")))
        with self.assertRaises(ValueError):
            build.decode_png(b"not a png")

    def test_committed_files_match_sources(self):
        self.assertEqual(build.main(["--verify"]), 0)


if __name__ == "__main__":
    unittest.main()

# Kip, the warmpool mascot

<p align="center">
<img src="poses/float.png" alt="Kip, a small cream microVM cube with a flame on top, floating in a coral swim ring in a warm pool" width="128">
<img src="poses/nap.png" alt="Kip napping in its ring, flame out, with sleep Zs" width="128">
<img src="poses/snap.png" alt="Kip holding a camera with a flash spark: taking a snapshot" width="128">
<img src="poses/ready.png" alt="Kip ready, with a big flame and sparks" width="128">
</p>

This page is the style guide for Kip: the story, the palette, the sizes, the rules, the
files and how to edit them.

## Story

Kip is a small microVM: a cream cube with a firecracker's flame on top. Kip floats in a
coral swim ring in a warm pool. To "kip" is to take a short nap, and that is Kip's job: a
restored VM naps in the pool, paused, until someone needs a sandbox. Then it wakes in tens of
milliseconds, already warm.

- **float**: the default. Awake and idling in the pool (warmpoold's `-pool-running`).
- **nap**: paused in the pool, flame out (a pool VM without `-pool-running`).
- **snap**: taking a snapshot. Every Kip in the pool is a copy of the one in the photo.
- **ready**: claimed. The flame flares, and the first exec is on its way.

The orange light on Kip's side is the status LED. The steam is the pool being warm.

## Palette

Twenty colors and transparent. Every image uses only these. The key is the character that
stands for the color in the grid JSON files. `build.py` defines the same table and rejects
any other key.

| Key | Hex | Name | Use |
|---|---|---|---|
| `o` | `#1f2a44` | Ink | The 1 px outline of everything, the eyes, the mouth, the wordmark outline. |
| `h` | `#fffaf2` | Highlight | Lit edges, eye catchlights, ring stripes and glint, ripple glints. Background of the banner and the social preview. |
| `t` | `#fff1d6` | Top | The cube's top face. |
| `c` | `#ffe2b8` | Cream | The cube's front face, and the arm in `snap`. |
| `C` | `#f2bd82` | Cream shade | The side face and the bottom band of the cube. |
| `r` | `#ff6b5e` | Coral | The swim ring. Wordmark fill. |
| `R` | `#d9473f` | Coral shade | The ring's lower edge. The lower half of each wordmark letter. |
| `H` | `#e9d9d0` | Stripe shade | The shaded ends of the ring's stripes. |
| `p` | `#ff9fb2` | Blush | Cheeks. |
| `f` | `#ffb63d` | Flame | The flame, and the lit half of the status LED. |
| `F` | `#ff7a1a` | Flame core | The flame's core, and the status LED. |
| `d` | `#7a5230` | Wick | The wick under the flame. |
| `v` | `#8fe3e1` | Surface | The pool's lit surface line and glints under water. Avatar background. |
| `w` | `#4fc3c7` | Water | The pool. |
| `W` | `#2a8f9a` | Deep water | The bottom of the pool. |
| `s` | `#e8fbff` | Steam | Steam wisps in `float`. |
| `S` | `#7aa6c2` | Sleep | The Zs in `nap`. |
| `k` | `#3a4a6b` | Camera | The camera body in `snap`. |
| `l` | `#9fd8ff` | Lens | The camera lens. |
| `y` | `#ffe066` | Spark | The flash in `snap` and the sparks in `ready`. |
| `.` | transparent | | Background. |

Light comes from the top-left: the top and left edges are lit, the right side and the bottom
are in shade. The outline is Ink, never pure black.

## Sizes

Every art pixel must cover a whole number of screen pixels, so show Kip only at a
whole-number multiple of its grid: the poses are 32x32 (shown at 4x = 128 px or 8x =
256 px), the favicon is 16x16 (1x and 2x), the banner is 140x40 (4x = 560x160). Scale
images in HTML with `width` set to such a multiple, and never with CSS smoothing.

## Rules

- Keep Kip a cube in a ring in water. Do not add arms except to hold a prop (`snap`).
- Kip has no mouth teeth, no eyebrows and no text on its body.
- One Kip per image, except for a group shot of the pool (all copies of one snapshot).
- Do not recolor Kip outside the palette, and do not add gradients or anti-aliasing.

## Files

| File | What | Source |
|---|---|---|
| `poses/{float,nap,snap,ready}.json` | 32x32 grids | edit these |
| `icons/favicon.json` | 16x16 grid for small sizes | edit this |
| `build.py` | palette, wordmark glyphs, renderer, checks | edit this |
| `poses/*.png` | each pose at 8x | built |
| `warmpool-mascot.png`, `warmpool-mascot.svg` | `float` at 8x, and as vector rects | built |
| `banner.png` | Kip and the `warmpool` wordmark, 560x160 | built |
| `social-preview.png` | the banner on a 1280x640 card (GitHub social preview) | built |
| `icons/favicon-16.png`, `favicon-32.png`, `icon-{64,128,256}.png`, `avatar-460.png` | icons | built |

## Editing

1. Edit a grid: one string per row, one palette key per cell, `.` for transparent.
2. Run `python3 mascot/build.py`. It checks every grid (size, keys) and the glyphs, then
   writes every built file. `--check` runs the checks only. `--verify` compares the
   committed files with a fresh render, pixel by pixel.
3. Run `python3 -m unittest discover -s mascot` for the build script's own tests.
4. Look at the PNGs at 100% zoom before you commit. CI runs `--verify` and fails if a
   committed file no longer matches its source.

Kip and these images are part of warmpool and use its license (Apache-2.0).

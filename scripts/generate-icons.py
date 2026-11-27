#!/usr/bin/env python3
"""Generate crisp PNG app icons for fn-cloudsync without external dependencies."""

from __future__ import annotations

import math
import os
import struct
import zlib
from pathlib import Path


def clamp(v: float, lo: float, hi: float) -> float:
    return lo if v < lo else (hi if v > hi else v)


def smoothstep(edge0: float, edge1: float, x: float) -> float:
    t = clamp((x - edge0) / (edge1 - edge0), 0.0, 1.0)
    return t * t * (3.0 - 2.0 * t)


def sd_rounded_box(px: float, py: float, bx: float, by: float, r: float) -> float:
    qx = abs(px) - bx + r
    qy = abs(py) - by + r
    return math.hypot(max(qx, 0.0), max(qy, 0.0)) + min(max(qx, qy), 0.0) - r


def sd_circle(px: float, py: float, cx: float, cy: float, r: float) -> float:
    return math.hypot(px - cx, py - cy) - r


def sd_arc(px: float, py: float, cx: float, cy: float, r: float, a0: float, a1: float, half_w: float) -> float:
    """Exact SDF for a circular arc from angle a0 to a1 (radians, a0 < a1) with rounded caps."""
    dx = px - cx
    dy = py - cy
    ang = math.atan2(dy, dx)
    # Normalize ang near the midpoint of [a0, a1] so clamping is seamless.
    mid = 0.5 * (a0 + a1)
    while ang - mid > math.pi:
        ang -= 2.0 * math.pi
    while ang - mid < -math.pi:
        ang += 2.0 * math.pi
    ac = clamp(ang, a0, a1)
    return math.hypot(dx - r * math.cos(ac), dy - r * math.sin(ac)) - half_w


def sd_triangle(px: float, py: float, p0: tuple[float, float], p1: tuple[float, float], p2: tuple[float, float]) -> float:
    """Exact 2D signed distance to triangle (negative inside)."""
    e0x, e0y = p1[0] - p0[0], p1[1] - p0[1]
    e1x, e1y = p2[0] - p1[0], p2[1] - p1[1]
    e2x, e2y = p0[0] - p2[0], p0[1] - p2[1]

    v0x, v0y = px - p0[0], py - p0[1]
    v1x, v1y = px - p1[0], py - p1[1]
    v2x, v2y = px - p2[0], py - p2[1]

    t0 = clamp((v0x * e0x + v0y * e0y) / (e0x * e0x + e0y * e0y), 0.0, 1.0)
    t1 = clamp((v1x * e1x + v1y * e1y) / (e1x * e1x + e1y * e1y), 0.0, 1.0)
    t2 = clamp((v2x * e2x + v2y * e2y) / (e2x * e2x + e2y * e2y), 0.0, 1.0)

    pq0x, pq0y = v0x - e0x * t0, v0y - e0y * t0
    pq1x, pq1y = v1x - e1x * t1, v1y - e1y * t1
    pq2x, pq2y = v2x - e2x * t2, v2y - e2y * t2

    s = 1.0 if (e0x * e2y - e0y * e2x) >= 0.0 else -1.0
    d0_sq = pq0x * pq0x + pq0y * pq0y
    d1_sq = pq1x * pq1x + pq1y * pq1y
    d2_sq = pq2x * pq2x + pq2y * pq2y

    c0 = s * (v0x * e0y - v0y * e0x)
    c1 = s * (v1x * e1y - v1y * e1x)
    c2 = s * (v2x * e2y - v2y * e2x)

    min_d_sq = min(d0_sq, d1_sq, d2_sq)
    min_c = min(c0, c1, c2)
    dist = math.sqrt(min_d_sq)
    return -dist if min_c > 0.0 else dist


def make_arrow_triangle(cx: float, cy: float, r: float, angle: float) -> tuple[tuple[float, float], tuple[float, float], tuple[float, float]]:
    ca, sa = math.cos(angle), math.sin(angle)
    px, py = cx + r * ca, cy + r * sa
    # Clockwise unit tangent and outward radial normal (screen coordinates: +y downward).
    tx, ty = -sa, ca
    nx, ny = ca, sa
    v0 = (px + 0.088 * tx, py + 0.088 * ty)
    v1 = (px - 0.022 * tx + 0.068 * nx, py - 0.022 * ty + 0.068 * ny)
    v2 = (px - 0.022 * tx - 0.068 * nx, py - 0.022 * ty - 0.068 * ny)
    return v0, v1, v2


def sd_cloud(x: float, y: float) -> float:
    return min(
        sd_circle(x, y, -0.30, 0.11, 0.23),
        sd_circle(x, y, -0.04, -0.07, 0.30),
        sd_circle(x, y, 0.24, 0.04, 0.22),
        sd_circle(x, y, 0.34, 0.14, 0.20),
        sd_rounded_box(x - 0.02, y - 0.19, 0.32, 0.15, 0.04),
    )


def blend_over(
    dst_r: float, dst_g: float, dst_b: float, dst_a: float,
    src_r: float, src_g: float, src_b: float, src_a: float,
) -> tuple[float, float, float, float]:
    out_a = src_a + dst_a * (1.0 - src_a)
    if out_a <= 1e-6:
        return 0.0, 0.0, 0.0, 0.0
    out_r = (src_r * src_a + dst_r * dst_a * (1.0 - src_a)) / out_a
    out_g = (src_g * src_a + dst_g * dst_a * (1.0 - src_a)) / out_a
    out_b = (src_b * src_a + dst_b * dst_a * (1.0 - src_a)) / out_a
    return out_r, out_g, out_b, out_a


def render_icon(size: int) -> bytes:
    aa = 2.0 / size
    edge = 0.75 * aa

    sync_cx, sync_cy = 0.01, 0.05
    sync_r = 0.165
    sync_w = 0.028

    a1_start, a1_end = math.radians(-155.0), math.radians(-28.0)
    a2_start, a2_end = math.radians(25.0), math.radians(152.0)

    tri1 = make_arrow_triangle(sync_cx, sync_cy, sync_r, a1_end)
    tri2 = make_arrow_triangle(sync_cx, sync_cy, sync_r, a2_end)

    raw = bytearray()
    for py in range(size):
        raw.append(0)  # PNG filter type 0 (None)
        y = ((py + 0.5) / size) * 2.0 - 1.0
        for px in range(size):
            x = ((px + 0.5) / size) * 2.0 - 1.0

            # 1. Rounded square blue gradient background.
            d_bg = sd_rounded_box(x, y, 0.90, 0.90, 0.24)
            bg_alpha = 1.0 - smoothstep(-edge, edge, d_bg)
            if bg_alpha <= 0.0:
                raw.extend((0, 0, 0, 0))
                continue

            g = clamp((x + y + 1.8) / 3.6, 0.0, 1.0)
            r = 56.0 + (20.0 - 56.0) * g
            gr = 158.0 + (78.0 - 158.0) * g
            b = 255.0 + (212.0 - 255.0) * g

            # Subtle top radial glow for depth.
            glow_d = math.hypot(x * 0.95, y + 0.55)
            glow = max(0.0, 1.0 - glow_d / 1.25)
            glow = glow * glow * 0.20
            r = r + (175.0 - r) * glow
            gr = gr + (225.0 - gr) * glow
            b = b + (255.0 - b) * glow

            # Crisp subtle inner rim highlight.
            rim = math.exp(-((d_bg + 0.022) / 0.024) ** 2) * 0.14
            r = min(255.0, r + 255.0 * rim)
            gr = min(255.0, gr + 255.0 * rim)
            b = min(255.0, b + 255.0 * rim)

            # 2. Soft drop shadow underneath cloud.
            d_shadow = sd_cloud(x, y - 0.045)
            shadow_alpha = (1.0 - smoothstep(-0.02, 0.09, d_shadow)) * 0.22
            if shadow_alpha > 0.0:
                r, gr, b, _ = blend_over(r, gr, b, 1.0, 8.0, 32.0, 96.0, shadow_alpha)

            # 3. Crisp white cloud emblem.
            d_cloud = sd_cloud(x, y)
            cloud_alpha = 1.0 - smoothstep(-edge, edge, d_cloud)
            if cloud_alpha > 0.0:
                # Very slight vertical sheen on the white cloud.
                cy_t = clamp((y + 0.37) / 0.71, 0.0, 1.0)
                cr = 255.0 - 8.0 * cy_t
                cg = 255.0 - 5.0 * cy_t
                cb = 255.0
                r, gr, b, _ = blend_over(r, gr, b, 1.0, cr, cg, cb, cloud_alpha)

            # 4. Bidirectional circular sync emblem centered inside the cloud.
            d_sync = min(
                sd_arc(x, y, sync_cx, sync_cy, sync_r, a1_start, a1_end, sync_w),
                sd_arc(x, y, sync_cx, sync_cy, sync_r, a2_start, a2_end, sync_w),
                sd_triangle(x, y, *tri1),
                sd_triangle(x, y, *tri2),
            )
            sync_alpha = 1.0 - smoothstep(-edge, edge, d_sync)
            if sync_alpha > 0.0:
                r, gr, b, _ = blend_over(r, gr, b, 1.0, 27.0, 102.0, 226.0, sync_alpha)

            raw.extend((
                int(clamp(round(r), 0, 255)),
                int(clamp(round(gr), 0, 255)),
                int(clamp(round(b), 0, 255)),
                int(clamp(round(bg_alpha * 255.0), 0, 255)),
            ))

    return encode_png(size, size, bytes(raw))


def png_chunk(chunk_type: bytes, data: bytes) -> bytes:
    crc = zlib.crc32(chunk_type + data) & 0xFFFFFFFF
    return struct.pack(">I", len(data)) + chunk_type + data + struct.pack(">I", crc)


def encode_png(width: int, height: int, raw_scanlines: bytes) -> bytes:
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 6, 0, 0, 0)  # 8-bit RGBA
    idat = zlib.compress(raw_scanlines, level=9)
    return (
        b"\x89PNG\r\n\x1a\n"
        + png_chunk(b"IHDR", ihdr)
        + png_chunk(b"IDAT", idat)
        + png_chunk(b"IEND", b"")
    )


def main() -> None:
    repo_root = Path(__file__).resolve().parent.parent
    fpk_dir = repo_root / "fpk"

    png_256 = render_icon(256)
    png_64 = render_icon(64)

    outputs = [
        (fpk_dir / "ICON.PNG", png_256),
        (fpk_dir / "ICON_256.PNG", png_256),
        (fpk_dir / "app" / "ui" / "images" / "icon_256.png", png_256),
        (fpk_dir / "app" / "ui" / "images" / "icon_64.png", png_64),
    ]

    for path, data in outputs:
        os.makedirs(path.parent, exist_ok=True)
        path.write_bytes(data)
        print(f"Generated {path.relative_to(repo_root)} ({len(data)} bytes)")


if __name__ == "__main__":
    main()

"""The pictures the vision cases send: drawn here, pixel by pixel, as PNG files.

The control plane ships no picture files and needs no imaging library for four small
test pictures: each one is drawn into a list of RGB pixels and written as a PNG with
``zlib`` and ``struct``. What each picture shows is fixed, so a case knows what a
model that sees it must say.
"""

from __future__ import annotations

import base64
import struct
import zlib

#: A 5x7 font of the characters the text picture needs.
BITMAP_FONT = {
    "H": ["10001", "10001", "11111", "10001", "10001", "10001", "10001"],
    "E": ["11111", "10000", "10000", "11110", "10000", "10000", "11111"],
    "L": ["10000", "10000", "10000", "10000", "10000", "10000", "11111"],
    "O": ["01110", "10001", "10001", "10001", "10001", "10001", "01110"],
    " ": ["00000", "00000", "00000", "00000", "00000", "00000", "00000"],
    "4": ["10001", "10001", "10001", "11111", "00001", "00001", "00001"],
    "2": ["01110", "10001", "00001", "00010", "00100", "01000", "11111"],
}


def create_png(width: int, height: int, pixels: list[tuple[int, int, int]]) -> bytes:
    """Generate a valid PNG from a flat list of (R, G, B) tuples."""
    def chunk(ct: bytes, data: bytes) -> bytes:
        c = ct + data
        return struct.pack(">I", len(data)) + c + struct.pack(">I", zlib.crc32(c) & 0xFFFFFFFF)

    raw = b""
    for y in range(height):
        raw += b"\x00"
        for x in range(width):
            raw += bytes(pixels[y * width + x])

    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(raw))
        + chunk(b"IEND", b"")
    )



def color_quadrants_png() -> bytes:
    """64x64: a red, a green, a blue and a yellow quadrant."""
    pixels = []
    for y in range(64):
        for x in range(64):
            if x < 32 and y < 32:
                pixels.append((255, 0, 0))
            elif x >= 32 and y < 32:
                pixels.append((0, 255, 0))
            elif x < 32 and y >= 32:
                pixels.append((0, 0, 255))
            else:
                pixels.append((255, 255, 0))
    return create_png(64, 64, pixels)


def hello_42_png() -> bytes:
    """The text HELLO 42 in black on white, in the 5x7 font above."""
    text = "HELLO 42"
    width = len(text) * 6 + 2
    height = 11
    pixels: list[tuple[int, int, int]] = [(255, 255, 255)] * (width * height)
    for char_index, char in enumerate(text):
        for glyph_y, row in enumerate(BITMAP_FONT.get(char, BITMAP_FONT[" "])):
            for glyph_x, bit in enumerate(row):
                if bit == "1":
                    px = 2 + char_index * 6 + glyph_x
                    py = 2 + glyph_y
                    if px < width and py < height:
                        pixels[py * width + px] = (0, 0, 0)
    return create_png(width, height, pixels)


def landscape_png() -> bytes:
    """128x96 scene: blue sky gradient, green ground, brown mountain, yellow sun."""
    width, height = 128, 96
    pixels: list[tuple[int, int, int]] = []
    horizon = 60
    mountain_peak_x, mountain_peak_y = 50, 20
    sun_cx, sun_cy, sun_r = 105, 18, 10

    for y in range(height):
        for x in range(width):
            if y < horizon:
                sky_factor = y / horizon
                r = int(100 + 55 * sky_factor)
                g = int(150 + 55 * sky_factor)
                b = int(255 - 30 * sky_factor)
                pixel = (r, g, b)

                dx = x - sun_cx
                dy = y - sun_cy
                if dx * dx + dy * dy <= sun_r * sun_r:
                    pixel = (255, 230, 50)
                elif dx * dx + dy * dy <= (sun_r + 4) * (sun_r + 4):
                    pixel = (255, 240, 150)

                mountain_half_width_at_y = int((y - mountain_peak_y) * 0.9)
                if y >= mountain_peak_y and abs(x - mountain_peak_x) <= mountain_half_width_at_y:
                    grey = 80 + int(40 * (y - mountain_peak_y) / (horizon - mountain_peak_y))
                    pixel = (grey, grey - 10, grey - 20)
                    if y < mountain_peak_y + 10 and abs(x - mountain_peak_x) <= mountain_half_width_at_y - 3:
                        pixel = (240, 245, 255)
            else:
                grass_factor = (y - horizon) / (height - horizon)
                g = int(120 - 40 * grass_factor)
                pixel = (40 + int(20 * grass_factor), g, 20)

            pixels.append(pixel)
    return create_png(width, height, pixels)


def dog_png() -> bytes:
    """128x96 scene: brown dog shape on green grass with blue sky."""
    width, height = 128, 96
    bg_sky = (135, 200, 235)
    bg_grass = (80, 140, 50)
    dog_body = (160, 110, 60)
    dog_dark = (120, 80, 40)
    eye_color = (30, 30, 30)
    nose_color = (20, 20, 20)
    horizon = 55
    pixels: list[tuple[int, int, int]] = []

    for y in range(height):
        for x in range(width):
            pixel = bg_sky if y < horizon else bg_grass

            body_cx, body_cy, body_rx, body_ry = 64, 62, 28, 16
            dx = (x - body_cx) / body_rx
            dy = (y - body_cy) / body_ry
            if dx * dx + dy * dy <= 1.0:
                pixel = dog_body

            head_cx, head_cy, head_r = 38, 48, 14
            hdx = x - head_cx
            hdy = y - head_cy
            if hdx * hdx + hdy * hdy <= head_r * head_r:
                pixel = dog_body

                if abs(x - 33) <= 2 and abs(y - 45) <= 2:
                    pixel = eye_color
                if abs(x - 32) <= 3 and abs(y - 53) <= 2:
                    pixel = nose_color

            ear_cx, ear_cy = 30, 38
            edx = x - ear_cx
            edy = y - ear_cy
            if edx * edx + edy * edy <= 36:
                pixel = dog_dark

            tail_cx, tail_cy = 95, 52
            tdx = x - tail_cx
            tdy = y - tail_cy
            if tdx >= 0 and tdx <= 12 and abs(tdy - tdx * 0.3) <= 3:
                pixel = dog_body

            for leg_x in [50, 58, 72, 80]:
                if abs(x - leg_x) <= 3 and 72 <= y <= 88:
                    pixel = dog_body if y < 82 else dog_dark

            pixels.append(pixel)
    return create_png(width, height, pixels)


def data_url(png: bytes) -> str:
    """The picture as the data URL an ``image_url`` part of a request carries."""
    return "data:image/png;base64," + base64.b64encode(png).decode()

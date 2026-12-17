"""Check the real CoreSimulator framebuffer without rewriting the original."""

import struct
import zlib

PNG = b"\x89PNG\r\n\x1a\n"
LIMIT = 32 * 1024**2
COLOR_METADATA = {b"cHRM", b"gAMA", b"iCCP", b"sRGB", b"cICP", b"mDCv", b"cLLi", b"sBIT", b"pHYs"}


def require(condition, note):
    if not condition:
        raise ValueError(note)


def chunks(raw):
    require(len(raw) <= LIMIT and raw.startswith(PNG), "Unexpected PNG signature or size.")
    offset = len(PNG)
    while offset + 12 <= len(raw):
        length, kind = struct.unpack_from(">I4s", raw, offset)
        end = offset + length + 12
        require(end <= len(raw), "PNG chunk is truncated.")
        want = struct.unpack_from(">I", raw, end - 4)[0]
        require(zlib.crc32(raw[offset + 4:end - 4]) == want, "PNG chunk CRC differs.")
        yield kind, raw[offset + 8:end - 4]
        offset = end
        if kind == b"IEND":
            require(length == 0 and offset == len(raw), "Data after PNG end.")
            return
    raise ValueError("Missing complete PNG end marker.")


def paeth(a, b, c):
    p = a + b - c
    x, y, z = abs(p - a), abs(p - b), abs(p - c)
    if x <= y and x <= z:
        return a
    return b if y <= z else c


def decode(raw, size):
    parts = list(chunks(raw))
    require(parts and parts[0][0] == b"IHDR" and len(parts[0][1]) == 13, "Missing PNG header.")
    width, height, depth, color, compression, filtering, interlace = struct.unpack(">IIBBBBB", parts[0][1])
    require((width, height) == size and 0 < width <= 2064 and 0 < height <= 2752,
            "Unexpected screenshot dimensions.")
    require(depth == 8 and color in (2, 6) and (compression, filtering, interlace) == (0, 0, 0),
            "Expected noninterlaced 8-bit RGB or RGBA from CoreSimulator.")
    require(not any(kind in {b"IHDR", b"tRNS", b"acTL", b"fcTL", b"fdAT"} for kind, _ in parts[1:]),
            "PNG contains extra image data or a transparency chunk.")
    critical = {b"IHDR", b"PLTE", b"IDAT", b"IEND"}
    require(all(kind in critical or (kind[0] & 32) != 0 for kind, _ in parts),
            "Unknown critical PNG chunk.")
    data_indices = [i for i, part in enumerate(parts) if part[0] == b"IDAT"]
    require(data_indices and data_indices == list(range(data_indices[0], data_indices[-1] + 1)),
            "Invalid PNG image data layout.")
    meta = [(kind, data) for kind, data in parts[1:data_indices[0]] if kind in COLOR_METADATA]
    require(len({kind for kind, _ in meta}) == len(meta) and
            not any(kind in COLOR_METADATA for kind, _ in parts[data_indices[0]:]),
            "Ambiguous PNG color metadata.")
    channels = 3 if color == 2 else 4
    stride = width * channels
    expected = (stride + 1) * height
    stream = zlib.decompressobj()
    body = stream.decompress(b"".join(parts[i][1] for i in data_indices), expected + 1)
    require(len(body) == expected and stream.eof and not stream.unused_data and not stream.unconsumed_tail,
            "PNG image data does not decode to its declared pixel count.")
    rows = bytearray()
    last = bytearray(stride)
    for scan in range(0, len(body), stride + 1):
        method = body[scan]
        require(0 <= method <= 4, "Unknown PNG row filter.")
        row = bytearray(body[scan + 1:scan + stride + 1])
        if method:
            for i, right in enumerate(row):
                left = row[i - channels] if i >= channels else 0
                above = last[i]
                diagonal = last[i - channels] if i >= channels else 0
                if method == 1:
                    predictor = left
                elif method == 2:
                    predictor = above
                elif method == 3:
                    predictor = (left + above) // 2
                else:
                    predictor = paeth(left, above, diagonal)
                row[i] = (right + predictor) & 255
        rows.extend(row)
        last = row
    if color == 2:
        return bytes(rows), meta, False
    require(all(value == 255 for value in rows[3::4]), "Screenshot contains transparent pixels.")
    rgb = bytearray(width * height * 3)
    for index in range(3):
        rgb[index::3] = rows[index::4]
    adjusted = []
    for kind, data in meta:
        if kind == b"sBIT":
            require(len(data) == 4 and all(0 < part <= 8 for part in data), "Malformed RGBA significance.")
            data = data[:3]
        adjusted.append((kind, data))
    return bytes(rgb), adjusted, True



def has_visible_content(raw, size):
    """Require contrast distributed across the app interior, clear of the system bars."""
    rgb, _, _ = decode(raw, size)
    width, height = size
    x_edges = [width * percent // 100 for percent in (8, 36, 64, 92)]
    y_edges = [height * percent // 100 for percent in (9, 23, 40, 67, 87)]
    occupied = set()
    for row, (top, bottom) in enumerate(zip(y_edges, y_edges[1:])):
        for column, (left, right) in enumerate(zip(x_edges, x_edges[1:])):
            dark = light = total = 0
            for y in range(top, bottom, 5):
                for x in range(left, right, 5):
                    offset = (y * width + x) * 3
                    red, green, blue = rgb[offset:offset + 3]
                    luma = (54 * red + 183 * green + 19 * blue) // 256
                    dark += luma < 195
                    light += luma > 225
                    total += 1
            if dark * 100 >= total and light * 10 >= total:
                occupied.add((row, column))
    return (len(occupied) >= 3 and len({row for row, _ in occupied}) >= 2
            and len({column for _, column in occupied}) >= 2)

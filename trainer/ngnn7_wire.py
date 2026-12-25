"""NGNN7 wire constants and little-endian quantized export."""

import struct
import zlib

import numpy as np

from trainer.export import QA, SCALE, quantize, quantize_transformer
from trainer.king_buckets import validate_map

L1, L2 = 8, 32
INPUT_SHIFT = 9
HEAD_SHIFT = 7
HEAD_Q = 1 << HEAD_SHIFT
BIAS_Q = HEAD_Q ** 2
BIAS_LIMIT = 1 << 23  # Leaves int32 headroom even for 2*2048 input bytes.
# NGNN3 header plus both widths and both fixed shifts.
HEADER7 = struct.Struct("<4s7I64s4I")


def export_ngnn7(state: dict) -> bytes:
    if "king_map" not in state or "threat_weights" in state:
        raise ValueError("NGNN7 requires a king map and piece-only transformer")
    king_map = validate_map(state["king_map"])
    king_buckets = max(king_map) + 1
    w1, b1 = quantize_transformer(state, king_map, king_buckets)
    hidden = w1.shape[1]
    l1 = quantize(state["l1"], HEAD_Q, "i1")
    buckets = l1.shape[0] if l1.ndim == 3 else 0
    if buckets not in (1, 2, 4, 8):
        raise ValueError("Invalid NGNN7 material bucket count")
    l2 = quantize(state["l2"], HEAD_Q, "i1")
    output = quantize(state["o"], HEAD_Q, "i1")
    if (l1.shape != (buckets, L1, 2 * hidden) or l2.shape != (buckets, L2, L1)
            or output.shape != (buckets, L2)):
        raise ValueError("Invalid NGNN7 head weight shape")
    biases = []
    for name, shape in (("l1b", (buckets, L1)), ("l2b", (buckets, L2)), ("ob", (buckets,))):
        bias = quantize(state[name], BIAS_Q, "<i4")
        if bias.shape != shape or np.any((bias < -BIAS_LIMIT) | (bias > BIAS_LIMIT)):
            raise ValueError(f"Invalid NGNN7 {name} shape or accumulator bias")
        biases.append(bias)
    l1b, l2b, ob = biases
    header = HEADER7.pack(b"NGN7", 7, hidden, king_buckets, buckets, QA, HEAD_Q, SCALE,
                          bytes(king_map), L1, L2, INPUT_SHIFT, HEAD_SHIFT)
    payload = [header, w1.tobytes(), b1.tobytes()]
    for bucket in range(buckets):
        payload.extend(array[bucket].tobytes() for array in (l1, l1b, l2, l2b, output, ob))
    data = b"".join(payload)
    return data + struct.pack("<I", zlib.crc32(data))

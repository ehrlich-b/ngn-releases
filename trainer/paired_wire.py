"""Owned paired-network wire format and conversion to exported integer units."""

import json
from pathlib import Path
import struct
import zlib

import numpy as np

from trainer.export import SCALE, quantize, quantize_transformer
from trainer.king_buckets import validate_map

AFFINE, STACK = "paired-affine", "paired-stack"
ARCHITECTURES = (AFFINE, STACK)
BUCKETS = 8
TRANSFORMER_Q = 254
PAIR_DIVISOR = 512
PAIR_Q = TRANSFORMER_Q ** 2 / PAIR_DIVISOR
HEAD_SHIFT = 6
HEAD_Q = 1 << HEAD_SHIFT
ACTIVATION_Q = 127
SCORE_DIVISOR = 16
OUTPUT_SCALE = 0.25
SCORE_DENOMINATOR = int(SCORE_DIVISOR / OUTPUT_SCALE)
ALIGNMENT = 32
HEADER = struct.Struct("<4s4I64s")
MAGIC, VERSION = b"NGP1", 1
LIMIT32 = 1 << 31


def widths(arch, hidden):
    if not 16 <= hidden <= 2048 or hidden % 16:
        raise ValueError("Paired width must be a multiple of 16 in [16, 2048]")
    if arch == AFFINE:
        return hidden, 1
    if arch == STACK:
        return hidden, 16, 32, 1
    raise ValueError("Unsupported paired head")


def stride(inputs):
    return (inputs + ALIGNMENT - 1) // ALIGNMENT * ALIGNMENT


def layer_scales(layout):
    """Float-to-integer multipliers for each affine weight and bias."""
    input_q = PAIR_Q
    for outputs in layout[1:]:
        bias_q = HEAD_Q * ACTIVATION_Q if outputs != 1 else SCALE * SCORE_DENOMINATOR
        yield bias_q / input_q, bias_q
        input_q = ACTIVATION_Q


def check_affine(weights, biases, max_input):
    # Check both signed bounds, including every possible partial sum when
    # accumulating from bias. Cancellation cannot conceal an overflow.
    low = biases + np.minimum(weights, 0).sum(axis=-1, dtype=np.int64) * max_input
    high = biases + np.maximum(weights, 0).sum(axis=-1, dtype=np.int64) * max_input
    if np.any(low < -LIMIT32) or np.any(high >= LIMIT32):
        raise ValueError("Paired affine accumulator would overflow int32")


def descriptor(arch, hidden, king_map):
    layout = widths(arch, hidden)
    return {
        "version": VERSION,
        "family": "sf17-layer-stack",
        "features": "relative-768",
        "king_buckets": max(king_map) + 1,
        "king_bucket_map": list(king_map),
        "widths": list(layout),
        "activations": ["pairwise"] + ["crelu"] * (len(layout) - 2),
        "psqt_buckets": 0,
        "stacks": BUCKETS,
        "stack_rule": "ngn-piece-count",
        "quantization": [1, TRANSFORMER_Q, PAIR_DIVISOR, HEAD_SHIFT, ACTIVATION_Q, SCORE_DIVISOR, 0],
        "encoding": "ngn-paired-v1",
        "output_scale": OUTPUT_SCALE,
    }


def export_paired(state):
    king_map = validate_map(state["king_map"])
    king_buckets = max(king_map) + 1
    weights, bias = quantize_transformer(state, king_map, king_buckets, qa=TRANSFORMER_Q)
    hidden = bias.size
    arch = STACK if "head_weights.2" in state else AFFINE
    layout = widths(arch, hidden)
    expected = {"king_map", "w1", "b1"} | {
        f"{name}.{i}" for i in range(len(layout) - 1) for name in ("head_weights", "head_biases")
    }
    if set(state) - {"w1_shared"} != expected:
        raise ValueError("Unexpected paired parameter set")
    header = HEADER.pack(MAGIC, VERSION, hidden, king_buckets, ARCHITECTURES.index(arch) + 1, bytes(king_map))
    payload = bytearray(header)
    payload.extend(bias.tobytes())
    payload.extend(weights.tobytes())
    layers = []
    for i, ((inputs, outputs), (weight_q, bias_q)) in enumerate(zip(zip(layout, layout[1:]), layer_scales(layout))):
        weight = quantize(state[f"head_weights.{i}"], weight_q, "i1")
        bias = quantize(state[f"head_biases.{i}"], bias_q, "<i4")
        if weight.shape != (BUCKETS, outputs, inputs) or bias.shape != (BUCKETS, outputs):
            raise ValueError(f"Invalid paired layer {i + 1} shape")
        if outputs != 1:
            # The kernel shifts right (floors); half a unit in the bias makes
            # this round to nearest, with ties upward before unsigned clipping.
            bias = bias.astype(np.int64) + HEAD_Q // 2
        check_affine(weight, bias, int(PAIR_Q) if i == 0 else ACTIVATION_Q)
        layers.append((np.pad(weight, ((0, 0), (0, 0), (0, stride(inputs) - inputs))),
                       bias.astype("<i4")))
    for bucket in range(BUCKETS):
        for weight, bias in layers:
            payload.extend(bias[bucket].tobytes())
            payload.extend(weight[bucket].tobytes())
    payload.extend(struct.pack("<I", zlib.crc32(payload)))
    return bytes(payload), descriptor(arch, hidden, king_map)


def write_descriptor(path, spec):
    path = Path(str(path) + ".json")
    temporary = path.with_suffix(".json.tmp")
    temporary.write_text(json.dumps(spec, indent=2) + "\n")
    temporary.replace(path)

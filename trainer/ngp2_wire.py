"""NGP2 binary layout, quantization scales and signed accumulator bounds.

Version 4 requires KB16, stack + PSQT8 and signed T50416 after PP_3Wide.
Version 3 inserts 1,488 little-endian int16 PP_3Wide rows of transformer width
after the piece transformer weights and before the optional PSQT. The scale
is 254. The header keeps its v2 fields and flags, and the trailing CRC32
covers the header and whole payload in all three versions.

Pairs are lexicographic (lower square, higher square) in rank-major square
order a1=0, on ranks 2--7 with file distance <= 1. After orienting by the
own king's mirror and flipping ranks for Black, each pair has four consecutive
rows: own-own, opponent-opponent, own-opponent, opponent-own.
"""

from functools import lru_cache
from math import gcd
import struct
import zlib

import numpy as np

from trainer.export import SCALE, quantize, quantize_transformer
from trainer.king_buckets import validate_map
from trainer.paired_wire import (ACTIVATION_Q, BUCKETS, HEAD_Q, HEAD_SHIFT, LIMIT32, OUTPUT_SCALE,
                                 PAIR_DIVISOR, PAIR_Q, SCORE_DENOMINATOR, SCORE_DIVISOR,
                                 TRANSFORMER_Q, layer_scales)
from trainer.pp3wide import PP3WIDE_ROWS
from trainer.t50416 import (KB16_SHA256, T50416_LIMIT, T50416_MARKER, T50416_Q, T50416_ROWS,
                            T50416_SHA256, T50416_VERSION, require_kb16, t50416_keys)

MAGIC, VERSION = b"NGP2", 2
PP3WIDE_VERSION = 3
HEADER = struct.Struct("<4s7I64s")
HEAD_KINDS = ("affine-i16", "stack-dual-skip")
AFFINE, STACK = 1, 2
FLAGS = {AFFINE: 0, STACK: 7}
MAX_KING_BUCKETS = 32
OUTPUT_Q = SCALE * SCORE_DENOMINATOR
SKIP_SHIFT = 12
SCRELU_SHIFT = 19
SCRELU_MAX = (ACTIVATION_Q * HEAD_Q) ** 2 >> SCRELU_SHIFT
DUAL_MAX = np.array([SCRELU_MAX] * 15 + [0] + [ACTIVATION_Q] * 15 + [0], dtype=np.int64)


def widths(kind, hidden):
    if not 64 <= hidden <= 2048 or hidden % 64:
        raise ValueError("NGP2 width must be a multiple of 64 in [64, 2048]")
    if kind == AFFINE:
        return hidden, 1
    if kind == STACK:
        return hidden, 16, 32, 1
    raise ValueError("Unsupported NGP2 head kind")


def scales(kind, layout):
    return ((HEAD_Q, OUTPUT_Q),) if kind == AFFINE else tuple(layer_scales(layout))


def layer_shapes(layout):
    if len(layout) == 2:
        return ((layout[0], 1),)
    return ((layout[0], 16), (32, 32), (32, 1))


def payload_size(hidden, kings, kind, psqt_buckets, *, version=VERSION):
    widths(kind, hidden)
    head_size = 4 + 2 * hidden if kind == AFFINE else 16 * (4 + hidden) + 32 * (4 + 32) + 8 + 32
    if version not in (VERSION, PP3WIDE_VERSION, T50416_VERSION):
        raise ValueError("Unknown NGP2 version")
    if version == T50416_VERSION and (kings, kind, psqt_buckets) != (16, STACK, 8):
        raise ValueError("Expected T50416 KB16 stack PSQT8")
    ft_rows = kings * 768 + 1 + (PP3WIDE_ROWS if version >= PP3WIDE_VERSION else 0)
    t_bytes = hidden * T50416_ROWS if version == T50416_VERSION else 0
    return ft_rows * hidden * 2 + t_bytes + kings * 768 * psqt_buckets * 4 + BUCKETS * head_size


@lru_cache(maxsize=1)
def _ray_groups():
    groups = {}
    for row, (c, a, _, _, s, t) in enumerate(t50416_keys()):
        x, y = t % 8 - s % 8, t // 8 - s // 8
        distance = gcd(x, y)
        source = (6 * c + a) * 64 + s
        groups.setdefault((source, x // distance, y // distance), []).append(row)
    order, starts, sources = [], [], []
    for (source, _, _), rows in sorted(groups.items()):
        sources.append(source)
        starts.append(len(order))
        order.extend(rows)
    return np.asarray(order), np.asarray(starts), np.asarray(sources)


def compact_proof(bias, ps, pp, contacts):
    order, starts, sources = _ray_groups()
    distinct, first = np.unique(sources, return_index=True)
    h = len(bias)
    margins = np.empty((16, h), dtype=np.int64)
    for start in range(0, h, 64):
        lane = slice(start, start + 64)
        rays = contacts[order, lane]
        pieces = ps[:, lane].reshape(16, 12, 64, -1)
        groups = pp[:, lane].reshape(372, 4, -1)
        bounds = []
        for extreme in (np.minimum, np.maximum):
            directions = extreme(extreme.reduceat(rays, starts, axis=0), 0)
            totals = np.zeros((768, 64), dtype=np.int64)
            totals[distinct] = np.add.reduceat(directions, first, axis=0, dtype=np.int64)
            combined = pieces + totals.reshape(12, 64, 64)
            squares = extreme(extreme.reduce(combined, axis=1), 0)
            pawns = extreme(extreme.reduce(groups, axis=1), 0)
            bounds.append(squares.sum(1, dtype=np.int64) + pawns.sum(0, dtype=np.int64) + bias[lane])
        margins[:, lane] = np.minimum(bounds[0] + 32768, 32767 - bounds[1])
    bucket, lane = np.unravel_index(margins.argmin(), margins.shape)
    margin = int(margins[bucket, lane])
    return dict(margins=margins.tolist(), worst_bucket=int(bucket), worst_lane=int(lane), margin=margin,
                dispatch="compact" if margin >= 0 else "wide")


def check_i32(low, high, stage):
    if np.any(low < -LIMIT32) or np.any(high >= LIMIT32):
        raise ValueError(f"NGP2 {stage} would overflow int32")


def affine_bounds(layer, max_input, stage):
    weights, biases = layer
    weights = weights.astype(np.int64)
    # Signed extrema also cover partial sums when accumulating from bias.
    low = biases + (np.minimum(weights, 0) * max_input).sum(axis=-1, dtype=np.int64)
    high = biases + (np.maximum(weights, 0) * max_input).sum(axis=-1, dtype=np.int64)
    check_i32(low, high, stage)
    return low, high


def psqt_bound(weights):
    if weights is None:
        return 0
    # At most one piece per square and 32 occupied squares. Across all
    # king buckets, bound each perspective independently, including partial sums.
    by_square = weights.reshape(-1, 12, 64, BUCKETS)
    low = np.sort(np.minimum(by_square.min(axis=1), 0), axis=1)
    high = np.sort(np.maximum(by_square.max(axis=1), 0), axis=1)
    low = low[:, :32].sum(axis=1, dtype=np.int64).min(axis=0)
    high = high[:, -32:].sum(axis=1, dtype=np.int64).max(axis=0)
    check_i32(low, high, "PSQT accumulator")
    difference = high - low
    check_i32(-difference, difference, "PSQT difference")
    return difference // 2


def check_heads(kind, layers, skip, psqt):
    low, high = affine_bounds(layers[0], int(PAIR_Q), "L1 accumulator")
    if kind == STACK:
        affine_bounds(layers[1], DUAL_MAX, "L2 accumulator")
        skip_a, skip_b = (low[:, 15] * skip) >> SKIP_SHIFT, (high[:, 15] * skip) >> SKIP_SHIFT
        skip_low, skip_high = np.minimum(skip_a, skip_b), np.maximum(skip_a, skip_b)
        check_i32(skip_low, skip_high, "skip term")
        low, high = affine_bounds(layers[2], ACTIVATION_Q, "L3 accumulator")
        low, high = low + skip_low[:, None], high + skip_high[:, None]
        check_i32(low, high, "positional output")
    psqt_limit = psqt_bound(psqt)
    check_i32(low[:, 0] - psqt_limit, high[:, 0] + psqt_limit, "final accumulator")


def pack_chunks(weight):
    outputs, inputs = weight.shape
    return weight.reshape(outputs, inputs // 4, 4).transpose(1, 0, 2).tobytes()


def _numpy(value):
    return value.detach().cpu().numpy() if hasattr(value, "detach") else np.asarray(value)


def _quantize_psqt(state, rows):
    if "psqt" not in state:
        return None
    weights = _numpy(state["psqt"])
    if weights.shape != (rows, BUCKETS):
        raise ValueError("Expected PSQT [KB*768,8]")
    if "psqt_shared" in state:
        shared = _numpy(state["psqt_shared"])
        if (shared.shape != (768, BUCKETS) or weights.dtype != np.float32
                or shared.dtype != np.float32):
            raise ValueError("Expected float32 PSQT and shared PSQT [768,8]")
        weights = (weights.reshape(-1, 768, BUCKETS) + shared).reshape(weights.shape)
    return quantize(weights, OUTPUT_Q, "<i4")


def quantize_t50416(weights, hidden):
    if tuple(weights.shape) != (T50416_ROWS, hidden):
        raise ValueError("Expected T50416 [50416,H]")
    quantized = np.empty((T50416_ROWS, hidden), dtype=np.int8)
    for start in range(0, T50416_ROWS, 1024):
        part = slice(start, start + 1024)
        values = _numpy(weights[part])
        if (values.dtype != np.float32 or not np.isfinite(values).all()
                or (np.abs(values) > np.float32(T50416_LIMIT / T50416_Q)).any()):
            raise ValueError("Invalid FP32 T50416 coefficient")
        codes = quantize(values, T50416_Q, "i1")
        if codes.min() < -T50416_LIMIT or codes.max() > T50416_LIMIT:
            raise ValueError("Forbidden T50416 code")
        quantized[part] = codes
    return quantized


def export_ngp2(state):
    kind = _numpy(state["ngp2_head_kind"])
    if kind.shape or not np.issubdtype(kind.dtype, np.integer):
        raise ValueError("Invalid NGP2 head kind")
    kind = int(kind)
    king_map = validate_map(state["king_map"], MAX_KING_BUCKETS)
    kings = max(king_map) + 1
    ft, ft_bias = quantize_transformer(state, king_map, kings, qa=TRANSFORMER_Q)
    hidden = ft_bias.size
    layout = widths(kind, hidden)
    psqt = _quantize_psqt(state, len(ft))
    psqt_buckets = 0 if psqt is None else BUCKETS
    expected = {"ngp2_head_kind", "king_map", "w1", "b1"}
    pp = None
    if "pp3wide_weights" in state:
        expected.add("pp3wide_weights")
        pp = quantize(state["pp3wide_weights"], TRANSFORMER_Q, "<i2")
        if pp.shape != (PP3WIDE_ROWS, hidden):
            raise ValueError("Expected PP_3Wide [1488,hidden]")
    if psqt is not None:
        expected.add("psqt")
        if "w1_shared" in state:
            expected.add("psqt_shared")
    if kind == STACK:
        expected.add("skip_weight")
        if "sigma_head.weight" in state or "sigma_head.bias" in state:
            # The auxiliary training head has no fields in the NGP2 wire format.
            expected.update(("sigma_head.weight", "sigma_head.bias"))
    expected.update(f"{name}.{i}" for i in range(len(layout) - 1)
                    for name in ("head_weights", "head_biases"))
    t = None
    if "t50416_marker" in state or "t50416_weights" in state:
        require_kb16(king_map)
        marker = _numpy(state.get("t50416_marker"))
        if (marker.dtype != np.uint8 or marker.shape != (len(T50416_MARKER),)
                or marker.tobytes() != T50416_MARKER or "t50416_weights" not in state
                or kind != STACK or pp is None or psqt is None
                or any(k.startswith("sigma_head.") for k in state)):
            raise ValueError("Invalid T50416 state")
        expected.update(("t50416_marker", "t50416_weights"))
        t = quantize_t50416(state["t50416_weights"], hidden)
    if set(state) - {"w1_shared"} != expected:
        raise ValueError("Unexpected NGP2 parameter set")

    layers = []
    for i, ((inputs, outputs), (weight_q, bias_q)) in enumerate(
            zip(layer_shapes(layout), scales(kind, layout))):
        weight = quantize(state[f"head_weights.{i}"], weight_q, "<i2" if kind == AFFINE else "i1")
        bias = quantize(state[f"head_biases.{i}"], bias_q, "<i4")
        if weight.shape != (BUCKETS, outputs, inputs) or bias.shape != (BUCKETS, outputs):
            raise ValueError(f"Invalid NGP2 layer {i + 1} shape")
        layers.append((weight, bias))
    skip = quantize(state["skip_weight"], HEAD_Q, "<i4") if kind == STACK else None
    if skip is not None and skip.shape != (BUCKETS,):
        raise ValueError("Expected one NGP2 skip weight per bucket")
    check_heads(kind, layers, skip, psqt)

    version = PP3WIDE_VERSION if pp is not None else VERSION
    if t is not None:
        version = T50416_VERSION
    data = bytearray(HEADER.pack(MAGIC, version, hidden, kings, kind, psqt_buckets,
                                 FLAGS[kind], 0, bytes(king_map)))
    data.extend(ft_bias.tobytes())
    data.extend(ft.tobytes())
    if pp is not None:
        data.extend(pp.tobytes())
    if t is not None:
        data.extend(t.tobytes())
    if psqt is not None:
        data.extend(psqt.tobytes())
    for b in range(BUCKETS):
        for i, (weight, bias) in enumerate(layers):
            data.extend(bias[b].tobytes())
            if kind == STACK and i == 2:
                data.extend(skip[b:b + 1].tobytes())
            data.extend(pack_chunks(weight[b]) if kind == STACK and i < 2 else weight[b].tobytes())
    data.extend(struct.pack("<I", zlib.crc32(data)))
    descriptor = {
        "version": version, "family": "sf17-layer-stack",
        "features": "relative-768+pp3wide" if pp is not None else "relative-768",
        "king_buckets": kings, "king_bucket_map": list(king_map), "widths": list(layout),
        "activations": ["pairwise"] + (["screlu-crelu-skip", "crelu"] if kind == STACK else []),
        "psqt_buckets": psqt_buckets, "stacks": BUCKETS, "stack_rule": "ngn-piece-count",
        "quantization": [1, TRANSFORMER_Q, PAIR_DIVISOR, HEAD_SHIFT, ACTIVATION_Q, SCORE_DIVISOR, 0],
        "encoding": f"ngn-paired-v{version}", "output_scale": OUTPUT_SCALE,
    }
    if t is not None:
        descriptor.update(features="relative-768+pp3wide+t50416", rows_sha256=T50416_SHA256,
                          kb_sha256=KB16_SHA256, t_rows=T50416_ROWS, t_scale=T50416_Q, t_limit=T50416_LIMIT,
                          proof=compact_proof(ft_bias, ft, pp, t))
    if len(data) != HEADER.size + payload_size(hidden, kings, kind, psqt_buckets, version=version) + 4:
        raise ValueError("Wrong NGP2 export size")
    return bytes(data), descriptor

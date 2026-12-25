"""Evaluate an owned NGP1 weight file with exact integer arithmetic."""

import argparse
from pathlib import Path
import struct
import zlib

import numpy as np

from trainer.king_buckets import feature_indices, validate_map
from trainer.ngnp import decode_record, parse_fen
from trainer.paired_wire import (ACTIVATION_Q, ARCHITECTURES, BUCKETS, HEADER, HEAD_SHIFT, LIMIT32,
                                 MAGIC, PAIR_DIVISOR, PAIR_Q, SCORE_DENOMINATOR, TRANSFORMER_Q,
                                 VERSION, check_affine, stride, widths)
from trainer.refeval import trunc_div


def checked_i32(value, stage):
    if np.any(value < -LIMIT32) or np.any(value >= LIMIT32):
        raise ValueError(f"Paired {stage} overflows int32")
    return value


class PairedNetwork:
    def __init__(self, path):
        with Path(path).open("rb") as stream:
            header = stream.read(HEADER.size)
            if len(header) != HEADER.size:
                raise ValueError("Truncated paired header")
            magic, version, self.hidden, kings, head, mapping = HEADER.unpack(header)
            if (magic, version) != (MAGIC, VERSION) or not 1 <= head <= len(ARCHITECTURES):
                raise ValueError("Unsupported paired magic, version or head")
            self.arch = ARCHITECTURES[head - 1]
            layout = widths(self.arch, self.hidden)
            self.king_map = validate_map(tuple(mapping))
            if kings != max(self.king_map) + 1:
                raise ValueError("Invalid paired king bucket count")
            rows = 768 * kings
            sizes = list(zip(layout, layout[1:]))
            length = (rows + 1) * self.hidden * 2 + BUCKETS * sum(
                outputs * (4 + stride(inputs)) for inputs, outputs in sizes)
            data = stream.read(length + 5)
        if len(data) != length + 4:
            raise ValueError("Wrong paired payload length")
        crc = zlib.crc32(memoryview(data)[:length], zlib.crc32(header))
        if crc != struct.unpack_from("<I", data, length)[0]:
            raise ValueError("Paired CRC mismatch")

        offset = 0

        def read(dtype, shape):
            nonlocal offset
            array = np.frombuffer(data, dtype=dtype, count=int(np.prod(shape)), offset=offset)
            offset += array.nbytes
            return array.reshape(shape)

        self.bias = read("<i2", (self.hidden,))
        self.weights = read("<i2", (rows, self.hidden))
        self.heads = []
        for _ in range(BUCKETS):
            layers = []
            for i, (inputs, outputs) in enumerate(sizes):
                bias = read("<i4", (outputs,))
                packed = read("i1", (outputs, stride(inputs)))
                if np.any(packed[:, inputs:]):
                    raise ValueError("Nonzero paired affine padding")
                weights = packed[:, :inputs]
                check_affine(weights, bias, int(PAIR_Q) if i == 0 else ACTIVATION_Q)
                layers.append((weights, bias))
            self.heads.append(layers)

    def evaluate(self, position):
        squares, pieces = position.squares, position.pieces
        if (position.stm not in (0, 1) or squares.ndim != 1 or squares.shape != pieces.shape
                or not 2 <= len(squares) <= 32 or len(np.unique(squares)) != len(squares)
                or np.any((squares < 0) | (squares >= 64)) or np.any((pieces < 0) | (pieces >= 12))):
            raise ValueError("Invalid paired position")
        pairs = []
        for perspective in (position.stm, 1 - position.stm):
            rows = feature_indices(position, perspective, self.king_map)
            acc = checked_i32(self.weights[rows].sum(axis=0, dtype=np.int64) + self.bias, "transformer")
            first, second = np.split(np.clip(acc, 0, TRANSFORMER_Q), 2)
            pairs.append(checked_i32(first * second, "pair product") // PAIR_DIVISOR)
        x = np.concatenate(pairs)
        bucket = min(BUCKETS - 1, (len(squares) - 2) * BUCKETS // 32)
        *hidden, (weight, bias) = self.heads[bucket]
        for weight_hidden, bias_hidden in hidden:
            affine = checked_i32(weight_hidden @ x + bias_hidden, "hidden affine")
            x = np.clip(affine >> HEAD_SHIFT, 0, ACTIVATION_Q)
        output = int(checked_i32(weight @ x + bias, "output affine")[0])
        score = trunc_div(output, SCORE_DENOMINATOR)
        return min(24999, max(-24999, score))

    def evaluate_fen(self, fen):
        return self.evaluate(parse_fen(fen))

    def evaluate_record(self, record):
        return self.evaluate(decode_record(record))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("network")
    parser.add_argument("fens", nargs="*", help="Quoted FENs, or one per line on stdin")
    args = parser.parse_args()
    network = PairedNetwork(args.network)
    if not args.fens:
        import sys
        args.fens = sys.stdin
    for fen in args.fens:
        if fen.strip():
            print(f"{network.evaluate_fen(fen)}\t{fen.strip()}")


if __name__ == "__main__":
    main()

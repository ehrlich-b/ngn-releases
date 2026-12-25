"""Read an NGP2 network and evaluate FENs using integer-only NumPy arithmetic."""

import argparse
import json
from pathlib import Path
import struct
import sys
import zlib

import numpy as np

from trainer.king_buckets import feature_indices, validate_map
from trainer.ngnp import decode_record, parse_fen
from trainer.ngp2_wire import (ACTIVATION_Q, AFFINE, BUCKETS, FLAGS, HEADER, HEAD_Q, HEAD_SHIFT,
                               MAGIC, MAX_KING_BUCKETS, PP3WIDE_VERSION, SCORE_DENOMINATOR, SCRELU_SHIFT,
                               SKIP_SHIFT, STACK, TRANSFORMER_Q, VERSION, check_heads, layer_shapes,
                               payload_size, widths)
from trainer.pp3wide import PP3WIDE_ROWS, pp3wide_indices
from trainer.refeval import trunc_div
from trainer.t50416 import T50416_LIMIT, T50416_ROWS, T50416_VERSION, require_kb16, t50416_indices
from trainer.ngp2_wire import compact_proof


class NGP2Network:
    def __init__(self, path):
        with Path(path).open("rb") as stream:
            header = stream.read(HEADER.size)
            if len(header) != HEADER.size:
                raise ValueError("Truncated NGP2 header")
            magic, version, self.hidden, kings, self.kind, psqt, flags, reserved, mapping = HEADER.unpack(header)
            self.version = version
            if magic != MAGIC or version not in (VERSION, PP3WIDE_VERSION, T50416_VERSION):
                raise ValueError("Unsupported NGP2 magic or version")
            layout = widths(self.kind, self.hidden)
            if not 1 <= kings <= MAX_KING_BUCKETS:
                raise ValueError("Invalid NGP2 king bucket count")
            self.king_map = validate_map(tuple(mapping), kings)
            if psqt not in (0, BUCKETS) or flags != FLAGS[self.kind] or reserved != 0:
                raise ValueError("Invalid NGP2 PSQT count, flags or reserved field")
            if version == T50416_VERSION:
                require_kb16(self.king_map)
            length = payload_size(self.hidden, kings, self.kind, psqt, version=version)
            data = stream.read(length + 5)
        if len(data) != length + 4:
            raise ValueError("Wrong NGP2 payload length")
        if zlib.crc32(memoryview(data)[:length], zlib.crc32(header)) != struct.unpack_from("<I", data, length)[0]:
            raise ValueError("NGP2 CRC mismatch")
        offset = 0

        def read(dtype, shape):
            nonlocal offset
            array = np.frombuffer(data, dtype=dtype, count=int(np.prod(shape)), offset=offset)
            offset += array.nbytes
            return array.reshape(shape)

        self.ft_bias = read("<i2", (self.hidden,))
        self.ft = read("<i2", (kings * 768, self.hidden))
        self.pp3wide = read("<i2", (PP3WIDE_ROWS, self.hidden)) if version >= PP3WIDE_VERSION else None
        self.contacts = self.proof = None
        if version == T50416_VERSION:
            self.contacts = read("i1", (T50416_ROWS, self.hidden))
            if self.contacts.min() < -T50416_LIMIT or self.contacts.max() > T50416_LIMIT:
                raise ValueError("Forbidden T50416 code")
        self.psqt = read("<i4", (kings * 768, BUCKETS)) if psqt else None
        self.heads = []
        self.skip = np.zeros(BUCKETS, dtype=np.int64)
        for b in range(BUCKETS):
            layers = []
            for i, (inputs, outputs) in enumerate(layer_shapes(layout)):
                bias = read("<i4", (outputs,))
                if self.kind == AFFINE:
                    weight = read("<i2", (outputs, inputs))
                elif i < 2:
                    chunks = read("i1", (inputs // 4, outputs, 4))
                    weight = chunks.transpose(1, 0, 2).reshape(outputs, inputs)
                else:
                    self.skip[b] = read("<i4", (1,))[0]
                    weight = read("i1", (outputs, inputs))
                layers.append((weight, bias))
            self.heads.append(layers)
        if offset != length:
            raise ValueError("NGP2 end offset mismatch")
        by_layer = []
        for layers in zip(*self.heads):
            weights, biases = zip(*layers)
            by_layer.append((np.stack(weights), np.stack(biases)))
        check_heads(self.kind, by_layer, self.skip, self.psqt)

        if self.contacts is not None:
            self.proof = compact_proof(self.ft_bias, self.ft, self.pp3wide, self.contacts)

    def evaluate(self, position, *, trace=None):
        squares, pieces = position.squares, position.pieces
        if (position.stm not in (0, 1) or squares.ndim != 1 or squares.shape != pieces.shape
                or not 2 <= len(squares) <= 32 or len(np.unique(squares)) != len(squares)
                or np.any((squares < 0) | (squares >= 64)) or np.any((pieces < 0) | (pieces >= 12))):
            raise ValueError("Invalid NGP2 position")
        bucket = min(BUCKETS - 1, (len(squares) - 2) * BUCKETS // 32)
        pairs, psqt = [], []
        if trace is not None:
            trace.update(bucket=bucket, A=[], ps=[], pp=[], t=[])
        for side in (0, 1):
            contacts = t50416_indices(position, side) if self.contacts is not None else []
            pawn_pairs = pp3wide_indices(position, side) if self.pp3wide is not None else []
            features = feature_indices(position, side, self.king_map)
            acc = self.ft[features].sum(axis=0, dtype=np.int64) + self.ft_bias
            if self.pp3wide is not None:
                acc += self.pp3wide[pawn_pairs].sum(axis=0, dtype=np.int64)
            if self.contacts is not None:
                acc += self.contacts[contacts].sum(axis=0, dtype=np.int64)
            if trace is not None:
                trace["A"].append(acc.tolist())
                trace["ps"].append(sorted(features.tolist()))
                trace["pp"].append(sorted(pawn_pairs))
                trace["t"].append(sorted(contacts))
            first, second = np.split(np.clip(acc, 0, TRANSFORMER_Q), 2)
            pairs.append((first * second) >> 9)
            if self.psqt is not None:
                psqt.append(int(self.psqt[features, bucket].sum(dtype=np.int64)))
        turn = int(position.stm)
        x = np.concatenate((pairs[turn], pairs[1-turn]))
        l1, *rest = self.heads[bucket]
        raw = l1[0] @ x + l1[1]
        if self.kind == STACK:
            v = np.clip(raw[:15], 0, ACTIVATION_Q * HEAD_Q)
            dual = np.zeros(32, dtype=np.int64)
            dual[:15] = (v * v) >> SCRELU_SHIFT
            dual[16:31] = v >> HEAD_SHIFT
            l2, l3 = rest
            l2_raw = l2[0] @ dual + l2[1]
            shifted = l2_raw >> HEAD_SHIFT
            hidden = np.clip(shifted, 0, ACTIVATION_Q)
            affine = int((l3[0] @ hidden + l3[1])[0])
            skip = (int(raw[15]) * int(self.skip[bucket])) >> SKIP_SHIFT
            output = affine + skip
            if trace is not None:
                trace.update(l1=raw.tolist(), dual=dual.tolist(), l2_raw=l2_raw.tolist(), shifted=shifted.tolist(),
                             l2=hidden.tolist(), l3=affine, skip=skip)
        else:
            output = int(raw[0])
        diff = trunc_div(psqt[turn] - psqt[1-turn], 2) if psqt else 0

        def cp(value):
            return min(24999, max(-24999, trunc_div(value, SCORE_DENOMINATOR)))

        score = cp(output + diff)
        if trace is not None:
            trace.update(S=psqt, pair=[v.tolist() for v in pairs], x=x.tolist(), U=output, D=diff, raw=score,
                         production=cp(trunc_div(110 * output, 100) + trunc_div(85 * diff, 100)))
        return score

    def evaluate_fen(self, fen):
        return self.evaluate(parse_fen(fen))

    def evaluate_record(self, record):
        return self.evaluate(decode_record(record))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--trace", action="store_true", help="Emit one JSON integer trace per FEN")
    parser.add_argument("network")
    parser.add_argument("fens", nargs="*", help="Quoted FENs, or one per line on stdin")
    args = parser.parse_args()
    network = NGP2Network(args.network)
    for case, line in enumerate(args.fens or sys.stdin):
        fen = line.strip()
        if not fen:
            continue
        if args.trace:
            position = parse_fen(fen)
            trace = dict(case=case, fen=fen, stm=position.stm)
            network.evaluate(position, trace=trace)
            print(json.dumps(trace, separators=(",", ":")))
        else:
            print(f"{network.evaluate_fen(fen)}\t{fen}")


if __name__ == "__main__":
    main()

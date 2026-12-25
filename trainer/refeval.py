"""Independent integer reference: int64 accumulators, Go-style signed division."""

import argparse
from pathlib import Path
import struct
import zlib

import numpy as np

from trainer.ngnp import Position, decode_record, feature_indices, parse_fen
from trainer.king_buckets import feature_indices as king_features
from trainer.threats import THREAT_FEATURES, reference_indices
from trainer.ngnn7_wire import BIAS_LIMIT, BIAS_Q, HEAD_Q, HEAD_SHIFT, HEADER7, INPUT_SHIFT, L1, L2


def trunc_div(numerator: int, denominator: int) -> int:
    if denominator <= 0:
        raise ValueError("Divisor must be positive")
    return numerator // denominator if numerator >= 0 else -((-numerator) // denominator)


class Network:
    def __init__(self, path: str | Path):
        data = Path(path).read_bytes()
        if len(data) < 32:
            raise ValueError("Truncated NGN file")
        magic, version, hidden = struct.unpack_from("<4s2I", data)
        king_buckets, self.king_map = 1, None
        if (magic, version) == (b"NGNN", 1):
            offset, buckets = 24, 1
            qa, qb, scale = struct.unpack_from("<3I", data, 12)
        elif (magic, version) == (b"NGN2", 2):
            offset = 28
            buckets, qa, qb, scale = struct.unpack_from("<4I", data, 12)
        elif (magic, version) in ((b"NGN3", 3), (b"NGN5", 5), (b"NGN7", 7)):
            if len(data) < 96:
                raise ValueError("Truncated NGNN3 header")
            offset = 96
            king_buckets, buckets, qa, qb, scale = struct.unpack_from("<5I", data, 12)
            self.king_map = tuple(data[32:96])
            if not 1 <= king_buckets <= 8 or any(b >= king_buckets for b in self.king_map):
                raise ValueError("Invalid NGNN3 king layout")
        else:
            raise ValueError("Unsupported NGNN magic/version")
        if buckets not in (1, 2, 4, 8):
            raise ValueError("Invalid NGNN2 bucket count")
        if not 16 <= hidden <= 2048 or hidden % 16:
            raise ValueError("Invalid NGNN1 hidden size")
        if (qa, qb, scale) != (255, HEAD_Q if version == 7 else 64, 400):
            raise ValueError("Invalid NGNN1 quantization constants")
        self.hidden, self.qa, self.qb, self.scale = hidden, qa, qb, scale
        self.version, self.buckets = version, buckets
        self.king_buckets = king_buckets
        self.threat_weights = {}
        if version == 7:
            self._read_ngnn7(data)
            return
        threat_bytes = 0
        if version == 5:
            if len(data) < 112:
                raise ValueError("Truncated NGNN5 header")
            feature_count, rows, width, reserved = struct.unpack_from("<4I", data, 96)
            if (feature_count != THREAT_FEATURES or width != 1 or reserved != 0
                    or rows > king_buckets * THREAT_FEATURES):
                raise ValueError("Invalid NGNN5 layout")
            offset = 112
            threat_bytes = rows * (4 + hidden)
        features = king_buckets * 768
        count = (features + 1) * hidden + buckets * 2 * hidden
        expected = offset + count * 2 + buckets * 4 + 4 + threat_bytes
        if len(data) != expected:
            raise ValueError("Wrong NGNN1 payload length")
        stored_crc = struct.unpack_from("<I", data, len(data) - 4)[0]
        if zlib.crc32(data[:-4]) != stored_crc:
            raise ValueError("NGNN1 CRC mismatch")
        # Widen before any arithmetic; valid int16 endpoints cannot overflow.
        if version == 5:
            start = offset + features * hidden * 2
            previous = -1
            for _ in range(rows):
                row = struct.unpack_from("<I", data, start)[0]
                values = np.frombuffer(data, dtype="i1", count=hidden, offset=start + 4).astype(np.int64)
                if row <= previous or row >= king_buckets * THREAT_FEATURES or not values.any():
                    raise ValueError("Invalid NGNN5 sparse row")
                self.threat_weights[row] = values
                previous = row
                start += 4 + hidden
            # Remove only the interleaved sparse payload for the ordinary reader.
            data = data[:offset + features * hidden * 2] + data[start:]
        weights = np.frombuffer(data, dtype="<i2", count=count, offset=offset).astype(np.int64)
        self.w1 = weights[:features * hidden].reshape(features, hidden)
        self.b1 = weights[features * hidden:(features + 1) * hidden]
        self.o = weights[(features + 1) * hidden:]
        biases = np.frombuffer(data, dtype="<i4", count=buckets, offset=offset + count * 2).astype(np.int64)
        self.ob = int(biases[0]) if buckets == 1 else biases
        if buckets > 1:
            self.o = self.o.reshape(buckets, 2 * hidden)

    def _read_ngnn7(self, data: bytes) -> None:
        features = self.king_buckets * 768
        head_bytes = 2 * self.hidden * L1 + L1 * L2 + L2 + 4 * (L1 + L2 + 1)
        expected = HEADER7.size + (features + 1) * self.hidden * 2 + self.buckets * head_bytes + 4
        if len(data) != expected:
            raise ValueError("Wrong NGNN7 payload length")
        if struct.unpack_from("<4I", data, 96) != (L1, L2, INPUT_SHIFT, HEAD_SHIFT):
            raise ValueError("Invalid NGNN7 head layout")
        if zlib.crc32(data[:-4]) != struct.unpack_from("<I", data, expected - 4)[0]:
            raise ValueError("NGNN7 CRC mismatch")
        offset = HEADER7.size

        def read(dtype, shape):
            nonlocal offset
            count = int(np.prod(shape))
            array = np.frombuffer(data, dtype=dtype, count=count, offset=offset)
            offset += array.nbytes
            return array.astype(np.int64).reshape(shape)

        self.w1 = read("<i2", (features, self.hidden))
        self.b1 = read("<i2", (self.hidden,))
        self.heads = []
        for _ in range(self.buckets):
            l1, l1b = read("i1", (L1, 2 * self.hidden)), read("<i4", (L1,))
            l2, l2b = read("i1", (L2, L1)), read("<i4", (L2,))
            output, ob = read("i1", (L2,)), int(read("<i4", (1,))[0])
            if any(np.any(np.abs(bias) > BIAS_LIMIT) for bias in (l1b, l2b, ob)):
                raise ValueError("NGNN7 head bias exceeds the accumulator limit")
            self.heads.append((l1, l1b, l2, l2b, output, ob))

    def _evaluate_ngnn7(self, us, them, bucket):
        inputs = np.concatenate((us, them)) >> INPUT_SHIFT
        l1, l1b, l2, l2b, output, ob = self.heads[bucket]
        a1 = np.clip((l1 @ inputs + l1b) >> HEAD_SHIFT, 0, 127)
        a2 = np.clip((l2 @ a1 + l2b) >> HEAD_SHIFT, 0, 127)
        cp = trunc_div((int(output @ a2) + ob) * self.scale, BIAS_Q)
        return max(-24999, min(24999, cp))

    def bucket(self, position: Position) -> int:
        return max(0, min(self.buckets - 1, (len(position.squares) - 2) * self.buckets // 32))

    def evaluate(self, position: Position) -> int:
        indices = [feature_indices(position, p) if self.king_map is None else
                   king_features(position, p, self.king_map) for p in (0, 1)]
        acc = [self.b1 + self.w1[index].sum(axis=0, dtype=np.int64) for index in indices]
        if self.version == 5:
            for p in (0, 1):
                for row in reference_indices(position, p, self.king_map):
                    if row in self.threat_weights:
                        acc[p] += self.threat_weights[row]
        us = np.clip(acc[position.stm], 0, self.qa) ** 2
        them = np.clip(acc[1 - position.stm], 0, self.qa) ** 2
        bucket = self.bucket(position)
        if self.version == 7:
            return self._evaluate_ngnn7(us, them, bucket)
        weights = self.o if self.buckets == 1 else self.o[bucket]
        bias = self.ob if self.buckets == 1 else int(self.ob[bucket])
        total = int(us @ weights[:self.hidden] + them @ weights[self.hidden:])
        value = trunc_div(total, self.qa) + bias
        cp = trunc_div(value * self.scale, self.qa * self.qb)
        # Preserve the legacy reference's unbounded diagnostic scores.
        return max(-24999, min(24999, cp)) if self.version in (3, 5) else cp

    def evaluate_fen(self, fen: str) -> int:
        return self.evaluate(parse_fen(fen))

    def evaluate_record(self, record: np.void) -> int:
        return self.evaluate(decode_record(record))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("network")
    parser.add_argument("fens", nargs="*", help="Quoted FENs")
    parser.add_argument("--fen-file", type=Path, help="One FEN per line")
    args = parser.parse_args()
    fens = args.fens + (args.fen_file.read_text().splitlines() if args.fen_file else [])
    if not fens:
        import sys
        fens = sys.stdin.read().splitlines()
    network = Network(args.network)
    for fen in fens:
        if fen.strip():
            print(f"{network.evaluate_fen(fen)}\t{fen}")


if __name__ == "__main__":
    main()

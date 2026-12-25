"""Compare every row and offset, including the view-major join."""
from contextlib import closing
from itertools import islice
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import numpy as np
import torch

from trainer.king_buckets import load_map, feature_indices
from trainer.model import T50416DecodeCounters, _t50416_tables, decode_gpu
from trainer.ngnp import RECORD_DTYPE, decode_record, encode_record, parse_fen
from trainer.pp3wide import pp3wide_indices
from trainer.t50416 import t50416_indices
from trainer.tests.synthetic import random_records
from trainer.tests.test_archive import archive_fixture
from trainer.train import parse_training_args, prefetched, device_batches

MAP = load_map("kb16", 16)
FIELDS = ("7k/8/8/8/8/1n6/P7/3K4", "8/8/8/8/8/1k6/P7/3K4",
          "7k/8/8/8/8/1n6/P7/4K3", "3k4/8/8/r7/8/8/R7/3K4",
          "3k4/8/8/8/8/1p6/P7/3K4", "3k4/8/8/8/8/1N6/P7/3K4",
          "8/8/n7/8/8/k7/8/R2K4", "4k3/8/n7/8/8/q7/8/R2K4",
          "3k4/8/8/8/8/8/R6r/3K4", "4k3/8/8/8/8/8/R6r/4K3",
          "4k3/8/8/8/8/8/8/4K3", "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR",
          "3r3k/8/8/8/4R3/P7/P2N4/3K4", "3k4/8/3P4/R6n/8/8/8/3K4",
          "2k2n2/8/8/8/8/8/8/5RK1", "3k3Q/7r/6n1/8/8/8/8/3K4")


def decode_t(raw, **kw):
    options = dict(sparse_features=True, pp3wide=True, t50416=True, king_buckets=16,
                   king_map=torch.tensor(MAP))
    return decode_gpu(raw, 8, **{**options, **kw})


def compare_scalar(raw, *, counters=None):
    decoded = decode_t(raw, t50416_counters=counters)
    bags, stm, score, result, bucket = decoded
    records = raw.numpy().reshape(-1).view(RECORD_DTYPE)
    flat = [bag.indices.tolist() for bag in bags]
    offsets = [bag.offsets.tolist() for bag in bags]
    for bag, off, ids, limit in zip(bags, offsets, flat, (12288, 1488, 50416)):
        assert bag.indices.dtype == bag.offsets.dtype == torch.long
        assert len(off) == 2 * len(raw) + 1 and off[0] == 0 and off[-1] == len(ids)
        assert all(0 <= row < limit for row in ids)
    for i, record in enumerate(records):
        pos = decode_record(record)
        sign = 1 - 2 * pos.stm
        assert (int(stm[i]), float(score[i]), float(result[i]), int(bucket[i])) == (
            pos.stm, int(record["score"]) * sign, pos.stm + sign * int(record["result"]) / 2,
            min(7, (len(pos.pieces) - 2) // 4))
        for side in (0, 1):
            index = i + side * len(raw)
            for family, expected in enumerate((feature_indices(pos, side, MAP).tolist(),
                                               pp3wide_indices(pos, side), t50416_indices(pos, side))):
                start, end = offsets[family][index:index + 2]
                got = flat[family][start:end]
                assert got == expected, (record.tobytes().hex(), i, side, family, start, end, got, expected)
    lengths = bags[2].offsets.diff().reshape(2, -1)
    assert torch.equal(lengths[0], lengths[1]) and int(lengths.max()) <= 240
    return decoded


class DecodeTests(unittest.TestCase):
    def test_sizes(self):
        records = random_records(16384, np.random.default_rng(20266208))
        fixtures = [encode_record(parse_fen(field + " " + side + " - - 0 1"), -143, 2)
                    for field in FIELDS for side in ("w", "b")]
        records[:len(fixtures)] = fixtures
        records[1023:1026] = fixtures[:3]
        records[13759] = fixtures[0]
        records[0]["pieces"][2:] = 255
        raw = torch.from_numpy(records.view(np.uint8).reshape(-1, 32))
        for size in (1, 1025, 13760, 16384):
            rows = raw[:size]
            bags, *labels = compare_scalar(rows)
            control, *old = decode_t(rows, t50416=False)
            for a, b in zip((*bags[:2], *labels), (*control, *old)):
                torch.testing.assert_close(a, b, rtol=0, atol=0)
            print("exact PS/PP/T and labels", size)
        empty = compare_scalar(raw[2:3].repeat(1025, 1))[0][2]
        self.assertEqual(empty.indices.numel(), 0)
        self.assertEqual(empty.offsets.count_nonzero().item(), 0)

    def test_decode_counters(self):
        row = encode_record(parse_fen(FIELDS[0] + " w - - 0 1"), 0)
        raw = torch.from_numpy(np.array([row]).view(np.uint8).reshape(1, 32))
        counters = T50416DecodeCounters()
        for size in (1025, 1):
            compare_scalar(raw.repeat(size, 1), counters=counters)
        self.assertEqual(counters, T50416DecodeCounters(decoded_boards=1026, decoded_ids=2052))

        lut, between, mapping = _t50416_tables(raw.device)
        bad = lut.clone()
        bad[bad == 168] = 50416
        with patch("trainer.model._t50416_tables", return_value=(bad, between, mapping)):
            decode_t(raw, t50416_counters=counters)
        self.assertEqual(counters.invalid, 1)

        seen = torch.zeros(1, dtype=torch.bool)
        occupied = torch.tensor([[1, 1]])
        counters.visit(seen, slice(1), occupied, occupied.bool())
        counters.visit(seen, slice(1), occupied, torch.tensor([[True, False]]))
        self.assertEqual((counters.resampled, counters.truncations), (1, 1))
        rows = torch.tensor([-1, 0, 1, 50415])
        selected = rows > 0
        counters.compact(rows, selected, rows[selected])
        self.assertEqual((counters.truncations, counters.invalid), (2, 1))
        counters.compact(rows, rows >= 0, rows[1:-1])
        self.assertEqual((counters.truncations, counters.invalid), (3, 1))

    def test_invalid(self):
        row = encode_record(parse_fen(FIELDS[0] + " w - - 0 1"), 0)
        raw = torch.from_numpy(np.array([row]).view(np.uint8).reshape(1, 32))
        for options in (dict(king_buckets=8), dict(king_map=torch.zeros(64, dtype=torch.long)),
                        dict(pp3wide=False), dict(threats=True), dict(sparse_features=False)):
            with self.assertRaises(ValueError):
                decode_t(raw, **options)
        for field, value in ((26, 3), (27, 2), (8, 12), (8, 0), (8, 85), (slice(8), 255), (slice(8), 0)):
            bad = raw.clone()
            bad[0, field] = value
            with self.assertRaises(ValueError):
                decode_t(bad)

    def test_failing_mixed_close(self):
        with tempfile.TemporaryDirectory() as tmp, patch("trainer.train.require_validated_binpacks"):
            a, b = Path(tmp, "a.bf"), Path(tmp, "b.binpack")
            row = archive_fixture(encode_record(parse_fen(FIELDS[0] + " w - - 0 1"), 0))
            a.write_bytes(row.tobytes() * 2)
            b.touch()
            _, _, mix = parse_training_args(["--data", str(a), "--data-format", "archive", "--out", tmp,
                                             "--positions-per-epoch", "2", "--block-records", "1",
                                             "--binpack-new", str(b), "--binpack-prefix", f"{b}=2"])
            mix.sources[1].options = [sys.executable, "-c",
                                      f"import sys; sys.stdout.buffer.write({row.tobytes()!r}); sys.exit(33)"]
            for source in mix.sources:
                source.holdout_mask = lambda rows: np.zeros(len(rows), dtype=bool)
            with self.assertRaises(subprocess.CalledProcessError) as failure:
                with closing(mix.training_batches(2, 2, 17)) as stream:
                    batches = device_batches(prefetched(islice(stream, 1)), torch.device("cpu"))
                    self.assertEqual(len(list(batches)), 1)
            self.assertEqual(failure.exception.returncode, 33)

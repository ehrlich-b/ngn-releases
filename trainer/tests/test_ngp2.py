"""Focused tests for the NGP2 head, sparse decoder and export contracts."""

from hashlib import sha256
from pathlib import Path
import struct
import tempfile
import unittest
import zlib

import numpy as np
import torch

from trainer.archive import canonical_records
from trainer.export import export_bytes, export_state
from trainer.king_buckets import feature_indices, load_map
from trainer.model import decode_gpu
from trainer.ngnp import Position, decode_record, encode_record, parse_fen
from trainer.ngp2_model import NGP2NNUE
from trainer.ngp2_refeval import NGP2Network
from trainer.ngp2_wire import HEAD_KINDS, HEADER, OUTPUT_Q, TRANSFORMER_Q, export_ngp2, scales
from trainer.pp3wide import PP3WIDE_ROWS, pp3wide_indices
from trainer.t50416 import t50416_bags
from trainer.tests.test_archive import archive_fixture
from trainer.train import parser, with_ft_decay


FEN = "4k3/8/8/8/2Q5/8/8/4K3 w - - 0 1"


def decoded(model, raw, sparse):
    return decode_gpu(torch.from_numpy(raw.view(np.uint8).reshape(-1, 32)), model.buckets,
                      model.king_map, model.king_buckets, sparse_features=sparse,
                      pp3wide=model.pp3wide_weights is not None)


class NGP2Tests(unittest.TestCase):
    def clear_parameters(self, model):
        with torch.no_grad():
            for parameter in model.parameters():
                parameter.zero_()

    def evaluate(self, model, records, expected):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "network"
            export_state(model.state_dict(), path)
            net = NGP2Network(path)
            self.assertEqual([net.evaluate_record(record) for record in records], expected)
        for sparse in (False, True):
            features, stm, _, _, bucket = decoded(model, records, sparse)
            self.assertEqual(model.forward_quantized(features, stm, bucket).tolist(), expected)

    def test_psqt_odd_negative_difference_and_factorizer(self):
        model = NGP2NNUE(HEAD_KINDS[0], 64, load_map("kb16", 32), True, 8)
        material = model.effective_psqt()
        self.assertAlmostEqual(material[4 * 64, 0].item(), 950 / 400)
        record = encode_record(parse_fen(FEN), 0, 1)
        position = decode_record(record)
        own_queen = feature_indices(position, 0, model.king_map.tolist())[position.pieces == 4][0]
        self.clear_parameters(model)
        with torch.no_grad():
            model.psqt[own_queen, 0] = -2 / OUTPUT_Q
            model.psqt_shared[own_queen % 768, 0] = -1 / OUTPUT_Q
            model.head_biases[0][0, 0] = -62 / OUTPUT_Q
        self.evaluate(model, np.asarray([record]), [0])
        with torch.no_grad():
            model.head_biases[0][0, 0] = -63 / OUTPUT_Q
        self.evaluate(model, np.asarray([record]), [-1])

    def test_stack_lanes_and_signed_skip(self):
        model = NGP2NNUE(HEAD_KINDS[1], 64, [0] * 64)
        self.clear_parameters(model)
        (q1, _), (q2, _), (q3, _) = scales(model.kind, model.layout)
        with torch.no_grad():
            model.b1.fill_(1)
            model.head_weights[0][0, 0, 0] = 64 / q1
            model.head_weights[0][0, 15, 0] = -1 / q1
            model.head_weights[1][0, 0, [0, 15]] = 64 / q2
            model.head_weights[1][0, 1, [16, 31]] = 64 / q2
            model.head_weights[2][0, 0, :2] = torch.tensor([64, -64]) / q3
            model.head_biases[2][0, 0] = 66 / OUTPUT_Q
            model.skip_weight[0] = 65 / 64
        # L2 sees [124, ..., 0, 126, ..., 0]. L3 gives -62, and the
        # arithmetic right shift of -126*65 adds -2.
        self.evaluate(model, np.asarray([encode_record(parse_fen(FEN), 0, 1)]), [-1])

    def test_kb32_sparse_archive_gradients_and_decay(self):
        mapping = [min(file, 7 - file) + 4 * rank for rank in range(8) for file in range(8)]
        model = NGP2NNUE(HEAD_KINDS[1], 64, mapping, True, 8, True)
        self.assertEqual(HEADER.unpack_from(export_bytes(model.state_dict()))[3], 32)
        records = canonical_records(np.asarray([archive_fixture(encode_record(parse_fen(FEN), 0, 1))]))
        dense, stm, _, _, bucket = decoded(model, records, False)
        sparse, *_ = decoded(model, records, True)
        torch.testing.assert_close(model(dense, stm, bucket), model(sparse, stm, bucket), rtol=0, atol=0)
        model(sparse, stm, bucket).sum().backward()
        groups = with_ft_decay(model, model.optimizer_groups(.01), .002)
        transformer = (model.w1, model.w1_shared, model.b1, model.psqt, model.psqt_shared)
        self.assertEqual({id(p) for p in groups[0]["params"]}, {id(p) for p in transformer})
        self.assertEqual(groups[0]["weight_decay"], .002)
        self.assertEqual(groups[1]["weight_decay"], .01)
        self.assertEqual({id(p) for p in groups[1]["params"]}, {id(p) for p in (*model.head_weights, model.skip_weight)})
        for parameter in (*transformer, model.skip_weight, *model.head_weights):
            self.assertIsNotNone(parameter.grad)

    def test_export_rejects_signed_bounds(self):
        model = NGP2NNUE(HEAD_KINDS[0], 64, [0] * 64, psqt_buckets=8)
        self.clear_parameters(model)
        with torch.no_grad():
            model.head_weights[0][0, 0, 0] = 32767 / 64
            model.head_biases[0][0, 0] = (2**31 - 256) / OUTPUT_Q
        with self.assertRaisesRegex(ValueError, "L1 accumulator"):
            export_bytes(model.state_dict())
        with torch.no_grad():
            model.head_biases[0].zero_()
        data = bytearray(export_bytes(model.state_dict()))
        l1 = HEADER.size + (768 + 1) * 64 * 2 + 768 * 8 * 4
        struct.pack_into("<i", data, l1, 2**31 - 1)
        struct.pack_into("<I", data, len(data) - 4, zlib.crc32(memoryview(data)[:-4]))
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "overflow.nnue"
            path.write_bytes(data)
            with self.assertRaisesRegex(ValueError, "L1 accumulator"):
                NGP2Network(path)
        with torch.no_grad():
            model.psqt[0, 0] = 1_200_000_000 / OUTPUT_Q
            model.psqt[1, 0] = -1_200_000_000 / OUTPUT_Q
        with self.assertRaisesRegex(ValueError, "PSQT difference"):
            export_bytes(model.state_dict())

    def test_t50416_record_bags(self):
        fields = ("7k/8/8/8/8/1n6/P7/3K4", "8/8/8/8/8/1k6/P7/3K4",
                  "7k/8/8/8/8/1n6/P7/4K3", "3k4/8/8/r7/8/8/R7/3K4",
                  "3k4/8/8/8/8/1p6/P7/3K4")
        mapping = load_map("kb16", 32)
        self.assertEqual(sha256(bytes(mapping)).hexdigest(),
                         "86c900cfb89064fb2ab00b4d893ec7938d339f9121b07b383befa263f66394ac")
        for stm in ("w", "b"):
            positions = [decode_record(encode_record(parse_fen(f"{field} {stm} - - 0 1"), 0))
                         for field in fields]
            self.assertEqual(t50416_bags(positions),
                             ([168, 181, 34785, 25291, 25291, 34915],
                              [0, 1, 1, 2, 3, 3, 4, 4, 5, 6, 6]))
            for side, ps, pp in ((0, [2312, 2627, 2769, 3071], [10]),
                                 (1, [110, 320, 439, 764], [1362])):
                self.assertEqual(sorted(feature_indices(positions[0], side, mapping).tolist()), ps)
                self.assertEqual([pp3wide_indices(pos, side) for pos in positions], [[], [], [], [], pp])

    def test_pp3wide_encoder(self):
        rng = np.random.default_rng(1208)
        records = []
        for i in range(1000):
            pawns = i % 17
            own = int(rng.integers(max(0, pawns - 8), min(8, pawns) + 1))
            squares = rng.choice(np.arange(8, 56), pawns, replace=False)
            position = Position(np.r_[squares, 3 + i % 2, 59 + (i // 2) % 2],
                                np.repeat([0, 6, 5, 11], [own, pawns - own, 1, 1]), i % 2)
            records.append(encode_record(position, 0, 1))

        raw = np.asarray(records)
        model = NGP2NNUE(HEAD_KINDS[0], 64, load_map("kb16", 32), pp3wide=True)
        self.assertEqual(PP3WIDE_ROWS, 1488)
        self.assertEqual(model.pp3wide_weights.shape, (1488, 64))
        self.assertEqual(model.w1.shape, (model.king_buckets * 768, 64))
        (_, (indices, offsets)), *_ = decoded(model, raw, True)
        rows, offsets = indices.tolist(), offsets.tolist()
        self.assertEqual(set(rows), set(range(1488)))
        for i, record in enumerate(raw):
            position = decode_record(record)
            for side in (0, 1):
                j = side * len(raw) + i
                expected = pp3wide_indices(position, side)
                self.assertEqual(rows[offsets[j]:offsets[j + 1]], expected, (i, side))
        self.assertEqual(offsets[0], offsets[1])
        self.assertEqual(offsets[len(raw)], offsets[len(raw) + 1])
        print("1,000 positions, both perspectives: every active row matched; all 1,488 rows covered")

    def test_pp3wide_parameters_and_wire(self):
        cli = parser()
        args = ["--data", "unused", "--out", "unused"]
        self.assertFalse(cli.parse_args(args).pp3wide)
        self.assertTrue(cli.parse_args([*args, "--pp3wide"]).pp3wide)
        model = NGP2NNUE(HEAD_KINDS[0], 64, [0] * 64, pp3wide=True)
        base_state = model.state_dict()
        pp = base_state.pop("pp3wide_weights")
        self.assertEqual(HEADER.unpack_from(export_bytes(base_state))[1], 2)
        groups = with_ft_decay(model, model.optimizer_groups(.01), .002)
        self.assertEqual({id(p) for p in groups[0]["params"]},
                         {id(model.w1), id(model.b1), id(model.pp3wide_weights)})
        self.assertEqual(groups[0]["weight_decay"], .002)
        pp[0, :3] = torch.tensor([-1000.0, 1000.0, 3.0 / TRANSFORMER_Q])
        model.clip_quantized()
        data, descriptor = export_ngp2(model.state_dict())
        self.assertEqual(HEADER.unpack_from(data)[1], 3)
        self.assertEqual(descriptor["version"], 3)
        self.assertEqual(struct.unpack_from("<I", data, len(data) - 4)[0], zlib.crc32(data[:-4]))
        offset = HEADER.size + (1 + 768) * model.hidden * 2
        self.assertEqual(struct.unpack_from("<3h", data, offset), (-32768, 32767, 3))
        with self.assertRaisesRegex(ValueError, "Expected PP_3Wide"):
            export_ngp2({**base_state, "pp3wide_weights": pp[:-1]})
        with self.assertRaisesRegex(ValueError, "Unexpected NGP2 parameter set"):
            export_ngp2({**model.state_dict(), "other_weights": pp})
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "network"
            path.write_bytes(data)
            self.assertEqual(NGP2Network(path).pp3wide.shape, (1488, 64))
            bad = bytearray(data)
            bad[offset] ^= 1
            path.write_bytes(bad)
            with self.assertRaisesRegex(ValueError, "CRC mismatch"):
                NGP2Network(path)
            path.write_bytes(data[:-1])
            with self.assertRaisesRegex(ValueError, "Wrong NGP2 payload length"):
                NGP2Network(path)

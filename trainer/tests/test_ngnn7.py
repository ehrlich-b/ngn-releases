"""Wire, integer reference, and straight-through training checks for NGNN7."""

import hashlib
import json
from pathlib import Path
import struct
import tempfile
import unittest
import zlib

import numpy as np
import torch

from trainer.export import export_bytes
from trainer.king_buckets import DEFAULT_MAP
from trainer.make_random_net import random_state
from trainer.model import QA, decode_gpu
from trainer.ngnn7_model import NGNN7, _TransformerQuantize, _first_layer
from trainer.ngnn7_wire import BIAS_LIMIT
from trainer.ngnp import RECORD_DTYPE, encode_record, parse_fen
from trainer.quantization import fake_quantize
from trainer.refeval import Network

FIXTURES = Path(__file__).resolve().parents[2] / "testdata/ngnn7"
MAX_ERROR_CP = 0


class NGNN7Tests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        torch.set_num_threads(2)

    def test_l1_chunked_accumulators(self):
        for hidden in (16, 32, 768, 2048):
            with self.subTest(hidden=hidden):
                width = 2 * hidden
                inputs = np.full((4, width), 127, dtype=np.int64)
                inputs[0, 0] = 126
                inputs[1, -1] = 125
                inputs[2, ::7] = 0
                inputs[3, :] = 0
                weights = np.full((8, width), -128, dtype=np.int64)
                weights[1::2] = 127
                # Exercise odd large sums and cancellation near both clamps.
                weights[0, 0] = -127
                weights[2, width // 2:] = 127
                weights[3, width // 2:] = -128
                weights[4] = np.where(np.arange(width) % 2, -128, 127)
                bias = np.array([BIAS_LIMIT, -BIAS_LIMIT, 127 * hidden, 0, 127 * hidden + 128,
                                 1, -1, 16256], dtype=np.int64)
                expected = torch.from_numpy(inputs @ weights.T + bias)
                actual = _first_layer(torch.from_numpy(inputs).float(),
                                      torch.from_numpy(weights).float(), torch.from_numpy(bias).double())
                torch.testing.assert_close(actual, expected, rtol=0, atol=0, check_dtype=False)

    def test_transformer_quantization_at_rounding_boundaries(self):
        halfway = ((torch.arange(-32769, 32768, dtype=torch.float64) + 0.5) / QA).float()
        values = torch.cat((halfway, halfway.nextafter(torch.tensor(float("-inf"))),
                            halfway.nextafter(torch.tensor(float("inf")))))
        integer_units = (values.double() * QA).round()
        valid = (integer_units >= -32768) & (integer_units <= 32767)
        inputs = values[valid].requires_grad_()
        reference = fake_quantize(inputs, QA, torch.int16).float()
        actual = _TransformerQuantize.apply(inputs)
        torch.testing.assert_close(actual, reference, rtol=0, atol=0)
        upstream = torch.linspace(-0.1, 0.1, len(inputs))
        expected_grad, = torch.autograd.grad(reference, inputs, upstream)
        actual_grad, = torch.autograd.grad(actual, inputs, upstream)
        torch.testing.assert_close(actual_grad, expected_grad, rtol=0, atol=0)
        for value in (*values[~valid], float("nan"), float("inf"), float("-inf")):
            with self.subTest(value=value), self.assertRaises(ValueError):
                _TransformerQuantize.apply(torch.tensor([value], dtype=torch.float32))

    def test_fixture_export_and_forward(self):
        cases_seen, max_error = 0, 0
        for name in ("random_h16_k8_b1", "random_h32_k8_b8"):
            with self.subTest(name=name):
                path = FIXTURES / f"{name}.nnue"
                payload = json.loads((FIXTURES / f"{name}_evals.json").read_text())
                hidden, buckets, seed = (payload[key] for key in ("hidden", "buckets", "seed"))
                net = Network(path)
                self.assertEqual((net.version, net.hidden, net.buckets), (7, hidden, buckets))
                self.assertEqual(hashlib.sha256(path.read_bytes()).hexdigest(), payload["network_sha256"])
                state = random_state(hidden, seed, buckets, 7, "default")
                self.assertEqual(export_bytes(state), path.read_bytes())
                positions = [parse_fen(case["fen"]) for case in payload["cases"]]
                scores = [net.evaluate(pos) for pos in positions]
                self.assertEqual(scores, [case["eval_cp"] for case in payload["cases"]])
                self.assertLess(min(scores), 0)
                self.assertGreater(max(scores), 0)
                actual_buckets = [net.bucket(pos) for pos in positions]
                self.assertEqual(set(actual_buckets), set(range(buckets)))
                self.assertEqual(actual_buckets, [case["bucket"] for case in payload["cases"]])
                self.assertEqual({pos.stm for pos in positions}, {0, 1})
                model = NGNN7(hidden, buckets, DEFAULT_MAP, king_factorizer=True)
                model.load_state_dict({name: torch.from_numpy(array) for name, array in state.items()})
                records = np.asarray([encode_record(pos, 0) for pos in positions], dtype=RECORD_DTYPE)
                raw = torch.from_numpy(records.view(np.uint8).reshape(-1, 32))
                features, stm, _, _, bucket = decode_gpu(raw, buckets, model.king_map, model.king_buckets)
                self.assertEqual(bucket.tolist(), actual_buckets)
                with torch.no_grad(), torch.autocast("cpu", dtype=torch.bfloat16):
                    fake_cp = model(features, stm, bucket)
                error = (fake_cp - torch.tensor(scores)).abs().max().item()
                self.assertLessEqual(error, MAX_ERROR_CP)
                cases_seen += len(scores)
                max_error = max(max_error, error)
        print(f"NGNN7 export and integer reference: {cases_seen} exact fixture evaluations; "
              f"fake-quantized max error {max_error:g} cp (bound {MAX_ERROR_CP} cp)")

    def test_hand_packed_wire_and_corruption(self):
        # Only the first channel in each perspective has a positive accumulator.
        h = 16
        header = struct.pack("<4s7I64s4I", b"NGN7", 7, h, 1, 1, 255, 128, 400,
                             bytes(64), 8, 32, 9, 7)
        ft = bytes(768 * h * 2) + struct.pack("<16h", 255, *([-1] * 15))
        # (255² >> 9)*64 + 127 = 8255, >>7 = 64.
        l1 = bytes([64]) + bytes(8 * 2 * h - 1) + struct.pack("<8i", 127, *([-1] * 7))
        # 64*127 + 127 = 8255, >>7 = 64; a second unit saturates to 127.
        l2 = bytes([127]) + bytes(7) + bytes([127]) + bytes(32 * 8 - 9)
        l2 += struct.pack("<32i", 127, 16384, *([-1] * 30))
        # (64*(-128) + 127 + 20)*400 / 16384 truncates to -196 cp.
        body = header + ft + l1 + l2 + bytes([128, 1]) + bytes(30) + struct.pack("<i", 20)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "manual.nnue"
            data = body + struct.pack("<I", zlib.crc32(body))
            path.write_bytes(data)
            self.assertEqual(Network(path).evaluate_fen("4k3/8/8/8/8/8/8/4K3 b - - 0 1"), -196)
            for invalid in (data[:-1], data[:-4] + bytes(4)):
                path.write_bytes(invalid)
                with self.assertRaises(ValueError):
                    Network(path)
            for offset, value in ((96, 16), (104, 8), (len(body) - 4, 8388609)):
                invalid = bytearray(body)
                struct.pack_into("<I", invalid, offset, value)
                path.write_bytes(invalid + struct.pack("<I", zlib.crc32(invalid)))
                with self.assertRaises(ValueError):
                    Network(path)

    def test_gradient_update_and_export_limits(self):
        torch.manual_seed(7)
        model = NGNN7(16, 2, DEFAULT_MAP, king_factorizer=True)
        optimizer = torch.optim.AdamW(model.optimizer_groups(0.01))
        records = np.asarray([encode_record(parse_fen(fen), 0) for fen in (
            "4k3/8/8/8/8/8/8/4K3 w - - 0 1",
            "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR b - - 0 1",
        )], dtype=RECORD_DTYPE)
        raw = torch.from_numpy(records.view(np.uint8).reshape(-1, 32))
        features, stm, _, _, bucket = decode_gpu(raw, 2, model.king_map, model.king_buckets)
        model(features, stm, bucket).sum().backward()
        for name, param in model.named_parameters():
            with self.subTest(parameter=name):
                self.assertTrue(torch.isfinite(param.grad).all())
                self.assertTrue(torch.count_nonzero(param.grad).item())
        optimizer.step()
        with torch.no_grad():
            model.l1[0, 0, 0] = 1
            model.ob[1] = 513
        with self.assertRaises(ValueError):
            export_bytes(model.state_dict(), 7)
        model.clip_quantized()
        self.assertEqual(model.l1[0, 0, 0].item(), 127 / 128)
        self.assertEqual(model.ob[1].item(), 512)
        export_bytes(model.state_dict(), 7)
        with self.assertRaises(ValueError):
            export_bytes(model.state_dict(), 3)

"""Focused gradient and integer contract checks for the paired trainer."""

from pathlib import Path
import struct
import tempfile
import unittest
import zlib

import torch

from trainer.export import export_state
from trainer.king_buckets import feature_indices, load_map
from trainer.ngnp import parse_fen
from trainer.paired_model import PairedNNUE, pairwise
from trainer.paired_refeval import PairedNetwork
from trainer.paired_wire import ARCHITECTURES, HEADER, STACK, export_paired, layer_scales, stride


FEN = "4k3/8/8/8/8/8/1PP5/3K4 w - - 0 1"


class PairedChecks(unittest.TestCase):
    def check_gradient(self, objective, parameter, index):
        step, tolerance = 1e-6, 1e-7
        analytic = torch.autograd.grad(objective(), parameter)[0][index].item()
        with torch.no_grad():
            initial = parameter[index].item()
            parameter[index] = initial + step
            above = objective().item()
            parameter[index] = initial - step
            below = objective().item()
            parameter[index] = initial
        self.assertNotEqual(analytic, 0)
        numeric = (above - below) / (2 * step)
        self.max_error = max(self.max_error, abs(analytic - numeric))
        self.assertAlmostEqual(analytic, numeric, delta=tolerance)

    def test_h64_gradients(self):
        self.max_error = 0.
        torch.manual_seed(12)
        stm = torch.tensor([0, 1])
        acc = torch.linspace(.2, .7, 4 * 64, dtype=torch.float64).reshape(4, 64).requires_grad_()
        coefficients = torch.arange(128, dtype=torch.float64).reshape(2, 64) / 128
        actual = pairwise(acc, stm)
        for row, (us, them) in enumerate(((0, 2), (3, 1))):
            expected = torch.cat([acc[p, :32] * acc[p, 32:] for p in (us, them)])
            torch.testing.assert_close(actual[row], expected)
        for index in ((0, 1), (0, 33), (3, 1), (3, 33)):
            self.check_gradient(lambda: (pairwise(acc, stm) * coefficients).sum(), acc, index)

        bucket = torch.tensor([2, 5])
        for arch in ARCHITECTURES:
            with self.subTest(arch=arch):
                model = PairedNNUE(arch, 64, load_map("recipe-v2"), king_factorizer=True).double()
                features = torch.zeros((4, 768 * model.king_buckets), dtype=torch.float64)
                features[0, 1] = features[1, 770] = features[2, 1539] = features[3, 2308] = 1
                with torch.no_grad():
                    model.w1.fill_(0.01)
                    for weight, bias in zip(model.head_weights, model.head_biases):
                        weight.fill_(0.1 / weight.shape[-1])
                        bias.fill_(0.2)

                def objective():
                    return model(features, stm, bucket) @ torch.tensor([1., 2.], dtype=torch.float64)

                for lane in (1, 33):
                    self.check_gradient(objective, model.w1, (1, lane))
                    self.check_gradient(objective, model.w1_shared, (1, lane))
                    self.check_gradient(objective, model.b1, (lane,))
                for weight, bias in zip(model.head_weights, model.head_biases):
                    self.check_gradient(objective, weight, (5, 0, 1))
                    self.check_gradient(objective, bias, (5, 0))

        print(f"H=64 float64 centered finite differences, step 1e-6, tolerance 1e-7, max error {self.max_error:.2e}")

    def test_known_integer_score_and_descriptor(self):
        position = parse_fen(FEN)
        for arch in ARCHITECTURES:
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as directory:
                model = PairedNNUE(arch, 16, [0] * 64)
                state = model.state_dict()
                for key, value in state.items():
                    if key != "king_map":
                        value.zero_()
                position.stm = 0
                white_pawn_rows = feature_indices(position, 0, [0] * 64)[position.pieces == 0]
                # Two int16 maxima exceed int16 before clipping. The white
                # pair is 254*254//512 = 126 and the black pair is zero.
                state["b1"][8] = 1
                state["w1"][white_pawn_rows, 0] = 32767 / 254
                for i, (q, _) in enumerate(layer_scales(model.layout)):
                    state[f"head_weights.{i}"][0, 0, 0] = (64 if i != len(model.layout) - 2 else -64) / q
                path = Path(directory) / "known.nnue"
                export_state(state, path)
                self.assertTrue(Path(str(path) + ".json").is_file())
                network = PairedNetwork(path)
                self.assertEqual(network.evaluate(position), -126)
                position.stm = 1
                self.assertEqual(network.evaluate(position), 0)

    def test_invalid_integer_layout_and_overflow(self):
        model = PairedNNUE(STACK, 64, [0] * 64)
        state = model.state_dict()
        data, _ = export_paired(state)

        def patch(offset, value):
            changed = bytearray(data)
            struct.pack_into("<I", changed, offset, value)
            struct.pack_into("<I", changed, len(changed) - 4, zlib.crc32(changed[:-4]))
            return changed

        first_bias = HEADER.size + (768 + 1) * 64 * 2
        first_weight = first_bias + 16 * 4
        padding = first_weight + 16 * stride(64) + 32 * 4 + 16
        variants = {
            "length": (data[:-1], "length"),
            "trailing": (data + b"x", "length"),
            "CRC": (data[:-1] + bytes([data[-1] ^ 1]), "CRC"),
            "width": (patch(8, 63), "width"),
            "head": (patch(16, 3), "head"),
            "king map": (patch(20, 8), "King map"),
            "padding": (patch(padding, 1), "padding"),
        }
        for layer, offset in enumerate((first_bias,
                                        first_bias + 16 * (4 + stride(64)),
                                        first_bias + 16 * (4 + stride(64)) + 32 * (4 + stride(16)))):
            # Set one weight positive so even a row of otherwise negative
            # coefficients necessarily has an overflowing legal partial sum.
            overflow = patch(offset, 2**31 - 1)
            overflow[offset + model.layout[layer + 1] * 4] = 1
            struct.pack_into("<I", overflow, len(overflow) - 4, zlib.crc32(overflow[:-4]))
            variants[f"layer {layer + 1} overflow"] = overflow, "overflow"
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "bad.nnue"
            for name, (content, message) in variants.items():
                with self.subTest(name=name):
                    path.write_bytes(content)
                    with self.assertRaisesRegex(ValueError, message):
                        PairedNetwork(path)
        state["w1"][0, 0] = float("inf")
        with self.assertRaisesRegex(ValueError, "represented"):
            export_paired(state)
        state["w1"][0, 0] = 0
        state["head_biases.2"][0, 0] = 84000
        with self.assertRaisesRegex(ValueError, "represented"):
            export_paired(state)


if __name__ == "__main__":
    torch.set_num_threads(2)
    unittest.main(verbosity=2)

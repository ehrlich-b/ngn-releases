"""Per-position parameter gradient norms for sparse CPU NGP2 stack training."""

import unittest

import numpy as np
import torch

from trainer.king_buckets import DEFAULT_MAP
from trainer.model import SCALE, blended_loss
from trainer.ngp2_model import NGP2NNUE
from trainer.ngp2_wire import ACTIVATION_Q, HEAD_Q, SCORE_DENOMINATOR, SKIP_SHIFT
from trainer.sparse_features import SparseFeatures


def squared_norm(x):
    rows = x.detach().numpy()
    return np.einsum("ij,ij->i", rows, rows, dtype=np.float64)


def bag_counts(features, width):
    """Binary feature counts and intersection sizes for paired perspectives."""
    offsets = features.offsets.numpy()
    counts = np.diff(offsets)
    n = len(counts) // 2
    rows = np.repeat(np.arange(2 * n), counts)
    columns = features.indices.numpy() % width
    # A piece or pawn pair occurs at most once per perspective, including
    # when dropping the king bucket for the shared tables.
    split = offsets[n]
    white = np.zeros((n, width), dtype=bool)
    white[rows[:split], columns[:split]] = True
    black_rows = rows[split:] - n
    overlap = white[black_rows, columns[split:]]
    return counts[:n], counts[n:], np.bincount(black_rows[overlap], minlength=n)


class GradientProbe(NGP2NNUE):
    """Read row norms after one backward on a mean of independent losses."""

    def forward_float(self, features, stm, bucket, **kwargs):
        if torch.is_grad_enabled():
            pieces, pairs = features
            self.piece_counts = np.add(bag_counts(pieces, len(self.w1)), bag_counts(pieces, 768))
            self.counts = self.piece_counts + bag_counts(pairs, len(self.pp3wide_weights))
            self.squares = {}
        output = super().forward_float(features, stm, bucket, **kwargs)
        if output.requires_grad:
            output.register_hook(self._output_gradient)
        return output

    def _activation(self, accumulator, *args):
        if accumulator.requires_grad:
            accumulator.register_hook(self._transformer_gradient)
        return super()._activation(accumulator, *args)

    def _transformer_gradient(self, gradient):
        # Each shared index receives the sum of both perspective gradients.
        # Count b1 as one more index always shared by both perspectives.
        white, black = gradient.chunk(2)
        nw, nb, overlap = self.counts
        self.squares["transformer"] = ((nw - overlap) * squared_norm(white)
                                       + (nb - overlap) * squared_norm(black)
                                       + (overlap + 1) * squared_norm(white + black))

    def _affine(self, x, weight, bias, rows, bucket):
        y = super()._affine(x, weight, bias, rows, bucket)
        if y.requires_grad:
            layer = next(i for i, w in enumerate(self.head_weights) if weight is w)
            if layer == 0:
                self.skip_input = y[:, 15].detach().numpy().copy()
            # The selected bucket receives an outer product plus its bias.
            factor = squared_norm(x) + 1

            def record(g):
                self.squares[layer] = factor * squared_norm(g)

            y.register_hook(record)
        return y

    def _output_gradient(self, gradient):
        g = gradient.double().numpy()
        nw, nb, overlap = self.piece_counts
        # PSQT subtracts the perspectives, cancelling common indices.
        self.squares["psqt"] = (nw + nb - 2 * overlap) * (g * SCALE / 2) ** 2
        scale = ACTIVATION_Q * HEAD_Q**2 / (2**SKIP_SHIFT * SCORE_DENOMINATOR)
        self.squares["skip"] = (g * scale * self.skip_input) ** 2

    def row_norms(self):
        assert set(self.squares) == {0, 1, 2, "transformer", "psqt", "skip"}
        norms = np.sqrt(sum(self.squares.values()))
        return norms * len(norms)  # undo mean reduction, including a short last batch


class GradientMassTests(unittest.TestCase):
    def test_matches_individual_parameter_gradients(self):
        torch.manual_seed(42)
        model = GradientProbe("stack-dual-skip", 64, DEFAULT_MAP, True, 8, pp3wide=True)
        # Include both full and shared-only collisions and an empty pawn bag.
        pieces = SparseFeatures(torch.tensor([1, 2, 1, 3, 1, 4, 769, 771]),
                                torch.tensor([0, 2, 4, 6, 8]))
        pairs = SparseFeatures(torch.tensor([2, 3, 2]), torch.tensor([0, 2, 2, 3, 3]))
        for power in (2, 3):
            evaluation = model((pieces, pairs), torch.tensor([0, 1]), torch.tensor([2, 5]))
            losses = blended_loss(evaluation, torch.tensor([50., -125.]), torch.tensor([1., 0.]),
                                  loss_power=power, reduction="none")
            expected = []
            for loss in losses:
                gradients = torch.autograd.grad(loss, tuple(model.parameters()), retain_graph=True)
                expected.append(sum(g.double().square().sum().item() for g in gradients)**0.5)
            model.zero_grad()
            losses.mean().backward()
            np.testing.assert_allclose(model.row_norms(), expected, rtol=1e-6)

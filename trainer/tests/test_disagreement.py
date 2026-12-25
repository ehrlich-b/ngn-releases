"""Controls for disagreement weighting, independent of training data."""

from contextlib import redirect_stderr
import io
import sys
import unittest
from unittest.mock import patch

import torch
from torch.nn.functional import smooth_l1_loss

from trainer.disagreement import EpochWeightMetrics, batch_weights, disagreement, raw_weights
from trainer.model import blended_loss
from trainer.train import main, parser, sigma_target, training_loss


CLI = ["--data", "unused", "--out", "unused", "--device", "cpu", "--threads", "2"]


def args_for(mode="target"):
    return parser().parse_args([*CLI, "--disagree-mode", mode, "--disagree-alpha", "4"])


def inputs(distances, k, prediction_probability=0.15):
    probabilities = torch.full_like(distances, prediction_probability)
    evaluation = (probabilities.logit() * k).requires_grad_()
    return evaluation, (probabilities + distances).logit() * k


class DisagreementTests(unittest.TestCase):
    def test_cli_defaults_and_ranges(self):
        args = parser().parse_args(CLI)
        self.assertEqual((args.disagree_mode, args.disagree_alpha, args.disagree_cap, args.disagree_noise_ceil),
                         ("off", 0.0, 0.25, 0.60))
        self.assertEqual(args.k, 400)
        invalid = (
            ("--disagree-mode", "shuffle"), ("--disagree-alpha", "-0.1"), ("--disagree-alpha", "inf"),
            ("--disagree-alpha", "nan"), ("--disagree-cap", "0"), ("--disagree-cap", "1.1"),
            ("--disagree-cap", "nan"), ("--disagree-noise-ceil", "0.24"),
            ("--disagree-noise-ceil", "1.1"), ("--disagree-noise-ceil", "nan"),
        )
        for flag, value in invalid:
            with self.subTest(flag=flag, value=value), patch.object(sys, "argv", ["train", *CLI, flag, value]):
                stderr = io.StringIO()
                with redirect_stderr(stderr), self.assertRaises(SystemExit) as error:
                    main()
                self.assertEqual(error.exception.code, 2)
                self.assertIn(flag, stderr.getvalue().splitlines()[-1])

    def test_formula_detach_and_unweighted_sigma(self):
        args = args_for()
        args.k = 350
        distances = torch.tensor([0.0, 0.15, 0.25, 0.40, 0.70], dtype=torch.float64)
        evaluation, score = inputs(distances, args.k)
        weights, _, distance = batch_weights(evaluation, score, args, 1, 4)
        torch.testing.assert_close(distance, distances, rtol=0, atol=1e-15)
        raw = raw_weights(distance, args.disagree_alpha, args.disagree_cap, args.disagree_noise_ceil)
        expected = torch.tensor([1.0, 1.6, 2.0, 2.0, 1.0], dtype=raw.dtype)
        torch.testing.assert_close(raw, expected, rtol=0, atol=1e-15)
        torch.testing.assert_close(weights, expected / expected.mean(), rtol=0, atol=1e-15)
        self.assertAlmostEqual(weights.mean().item(), 1.0, places=6)
        self.assertTrue(torch.isfinite(weights).all())
        self.assertFalse(weights.requires_grad)
        boundary = torch.tensor([0.60, 0.60 + 1e-10], dtype=torch.float64)
        self.assertEqual(raw_weights(boundary, 4.0, 0.25, 0.60).tolist(), [2.0, 1.0])

        result = torch.tensor([0.0, 0.5, 1.0, 0.0, 1.0], dtype=raw.dtype)
        args.wdl = 0.75
        sigma = torch.zeros_like(evaluation, requires_grad=True)
        sigma_term = args.sigma_loss_weight * smooth_l1_loss(sigma, sigma_target(score, evaluation))
        losses = blended_loss(evaluation, score, result, args.wdl, args.k, reduction="none")
        actual = training_loss(evaluation, score, result, args, EpochWeightMetrics("cpu"), 1, 4, sigma=sigma)
        reference = (losses * weights).mean() + sigma_term
        torch.testing.assert_close(actual, reference, rtol=0, atol=0)
        for observed, wanted in zip(torch.autograd.grad(actual, (evaluation, sigma), retain_graph=True),
                                    torch.autograd.grad(reference, (evaluation, sigma), retain_graph=True)):
            torch.testing.assert_close(observed, wanted, rtol=0, atol=0)

        args.disagree_noise_ceil = 1.0
        _, _, distance = batch_weights(evaluation, score, args, 1, 4)
        relaxed = raw_weights(distance, args.disagree_alpha, args.disagree_cap, args.disagree_noise_ceil)
        self.assertEqual(relaxed[-1].item(), 2.0)
        attached_distance = (torch.sigmoid(score / args.k) - torch.sigmoid(evaluation / args.k)).abs()
        attached = raw_weights(attached_distance, args.disagree_alpha, args.disagree_cap, 0.60)
        attached_loss = (losses * (attached / attached.mean())).mean()
        self.assertFalse(torch.allclose(torch.autograd.grad(attached_loss, evaluation, retain_graph=True)[0],
                                        torch.autograd.grad(reference, evaluation)[0], rtol=0, atol=1e-12))
        print(f"raw weights={raw.tolist()}, relaxed ceiling raw weights={relaxed.tolist()}; "
              "attached gradient differs, detached gradient and sigma match reference")

    def test_large_finite_slope_stays_normalized(self):
        args = args_for()
        args.disagree_alpha = sys.float_info.max
        evaluation, score = inputs(torch.tensor([0.0, 0.10, 0.20, 0.50]), args.k)
        weights, _, _ = batch_weights(evaluation, score, args, 1, 4)
        self.assertTrue(torch.isfinite(weights).all())
        self.assertTrue((weights > 0).all())
        self.assertAlmostEqual(weights.mean().item(), 1.0, places=6)

    def test_matched_placebo(self):
        args = args_for()
        evaluation, score = inputs(torch.linspace(0, args.disagree_cap, 8192, dtype=torch.float64), args.k)
        target, _, distance = batch_weights(evaluation, score, args, 2, 5)
        args.disagree_mode = "placebo"
        rng = torch.get_rng_state()
        placebo, canonical, _ = batch_weights(evaluation, score, args, 2, 5)
        self.assertTrue(torch.equal(torch.get_rng_state(), rng))
        self.assertTrue(torch.equal(target, canonical))
        ordered = target.sort().values
        shuffled = placebo.sort().values
        self.assertTrue(torch.equal(ordered, shuffled))
        ess_target = ordered.sum().square() / ordered.square().sum() / ordered.numel()
        ess_placebo = shuffled.sum().square() / shuffled.square().sum() / shuffled.numel()
        self.assertEqual(ess_target.item(), ess_placebo.item())
        torch.testing.assert_close(placebo.sum().square() / placebo.square().sum() / placebo.numel(),
                                   ess_target, rtol=0, atol=1e-15)
        target_corr = torch.corrcoef(torch.stack((distance, target)))[0, 1].item()
        placebo_corr = torch.corrcoef(torch.stack((distance, placebo)))[0, 1].item()
        self.assertAlmostEqual(target_corr, 1.0, places=12)
        self.assertLess(abs(placebo_corr), 0.05)
        self.assertTrue(torch.equal(placebo, batch_weights(evaluation, score, args, 2, 5)[0]))
        self.assertFalse(torch.equal(placebo, batch_weights(evaluation, score, args, 3, 5)[0]))
        self.assertFalse(torch.equal(placebo, batch_weights(evaluation, score, args, 2, 6)[0]))
        args.seed += 1
        self.assertFalse(torch.equal(placebo, batch_weights(evaluation, score, args, 2, 5)[0]))
        print(f"target corr={target_corr:.12f}, placebo corr={placebo_corr:.12f}, ESS ratio={ess_target:.12f}")

    def test_disagreement_saturates_at_decided_scores(self):
        score = torch.tensor([400.0, 12000.0, -12000.0])
        evaluation = torch.tensor([0.0, 11600.0, -11600.0])
        distances = disagreement(evaluation, score, 400)
        self.assertTrue(torch.all((0 <= distances) & (distances <= 1)))
        self.assertGreater(distances[0].item(), 0.20)
        self.assertLess(distances[1:].max().item(), 1e-10)


if __name__ == "__main__":
    unittest.main()

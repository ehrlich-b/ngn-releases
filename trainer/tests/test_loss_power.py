"""Training probability error, its derivatives, and checkpoint compatibility."""

from contextlib import redirect_stderr
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import torch

from trainer.disagreement import EpochWeightMetrics, batch_weights
from trainer.model import blended_loss
from trainer.tests.synthetic import generate
from trainer.train import parse_training_args, training_loss


class LossPowerTests(unittest.TestCase):
    def test_cubic_gradient(self):
        evaluation = torch.tensor([-220., 0., 350.], requires_grad=True)
        score = torch.tensor([120., 0., -90.])
        result = torch.tensor([1., .5, 0.])
        k = 350
        p = torch.sigmoid(evaluation / k)
        r = p - (.75 * torch.sigmoid(score / k) + .25 * result)
        self.assertEqual(r.sign().tolist(), [-1, 0, 1])
        gradients = {}
        for power in (2., 3., 2.4):
            losses = blended_loss(evaluation, score, result, k=k, reduction="none", loss_power=power)
            torch.testing.assert_close(losses, r.abs().pow(power))
            gradients[power], = torch.autograd.grad(losses.sum(), evaluation)
        expected = 3 * r.abs() * r * p * (1 - p) / k
        torch.testing.assert_close(gradients[3], expected, atol=1e-10, rtol=1e-6)
        nz = r != 0
        torch.testing.assert_close(gradients[3][nz] / gradients[2][nz], 1.5 * r[nz].abs(),
                                   atol=1e-7, rtol=1e-6)
        self.assertEqual(gradients[3][1].item(), 0)

    def test_fp32_and_weighted_training(self):
        e, s, y = (torch.tensor(values, dtype=torch.bfloat16)
                   for values in ([32, -144], [45, 321], [.5, 1]))
        q = torch.tensor([True, False])
        with torch.autocast("cpu", dtype=torch.bfloat16):
            actual = blended_loss(e, s, y, q_scores=q, loss_power=3)
        teacher = torch.where(q, (1 + s.float() / 32000) / 2, torch.sigmoid(s.float() / 400))
        residual = torch.sigmoid(e.float() / 400) - (.75 * teacher + .25 * y.float())
        torch.testing.assert_close(actual, residual.abs().pow(3).mean(), rtol=0, atol=0)
        _, args, _ = parse_training_args(["--data", "unused", "--out", "unused", "--wdl", ".75",
                                          "--loss-power", "2.4", "--disagree-mode", "target",
                                          "--disagree-alpha", "4"])
        weights, _, _ = batch_weights(e.float(), s.float(), args, 0, 0, q_scores=q)
        actual = training_loss(e.float(), s.float(), y.float(), args, EpochWeightMetrics("cpu"),
                               0, 0, q_scores=q)
        torch.testing.assert_close(actual, (weights * residual.abs().pow(2.4)).mean())

    def test_cubic_scale_only_applies_to_probability_loss(self):
        _, args, _ = parse_training_args(["--data", "unused", "--out", "unused", "--wdl", ".75",
                                          "--loss-power", "3"])
        evaluation = torch.tensor([100., -200.])
        score = torch.tensor([120., -210.])
        result = torch.tensor([1., 0.])
        cubic = blended_loss(evaluation, score, result, loss_power=3)
        sigma = torch.tensor([19., 9.])
        loss = training_loss(evaluation, score, result, args, None, 0, 0, sigma=sigma)
        torch.testing.assert_close(loss, 10 * cubic + .5 * args.sigma_loss_weight)

    def test_invalid_powers(self):
        for power in ("-2", "0", "1", "inf", "nan"):
            with self.subTest(power=power), redirect_stderr(io.StringIO()) as errors, self.assertRaises(SystemExit):
                parse_training_args(["--data", "unused", "--out", "unused", "--loss-power", power])
            self.assertIn("--loss-power", errors.getvalue().splitlines()[-1])

    def test_resume_and_validation(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            data, valid = root / "train.ngnp", root / "valid.ngnp"
            generate(data, 16, 100)
            generate(valid, 16, 101)

            def run(out, *extra, reject=False):
                cmd = [sys.executable, "-m", "trainer.train", "--data", str(data), "--validation-data",
                       str(valid), "--out", str(out), "--hidden", "16", "--batch", "16", "--lr", "0",
                       "--epochs", "1", "--decay", "none", "--device", "cpu", "--threads", "2", *extra]
                proc = subprocess.run(cmd, capture_output=True, text=True, timeout=90)
                if reject:
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("Resume options differ: loss_power", proc.stderr)
                else:
                    self.assertEqual(proc.returncode, 0, proc.stderr)

            old, cubic = root / "old", root / "cubic"
            run(old)
            run(cubic, "--loss-power", "3")
            self.assertNotIn("loss_power", json.loads((old / "config.json").read_text()))
            self.assertEqual(json.loads((cubic / "config.json").read_text())["loss_power"], 3)
            a, b = [json.loads((p / "history.json").read_text())[0] for p in (old, cubic)]
            self.assertNotEqual(b["loss"], a["loss"])
            self.assertEqual(a["validation_loss"], b["validation_loss"])
            for key in a:
                if key.startswith("validation_"):
                    self.assertEqual(a[key], b[key])
            resume = ["--resume", str(old / "epoch-0001.pt"), "--epochs", "2"]
            run(old, *resume, "--loss-power", "2")
            self.assertTrue((old / "epoch-0002.pt").exists())
            run(old, *resume, "--loss-power", "3", reject=True)
            run(cubic, "--resume", str(cubic / "epoch-0001.pt"), reject=True)

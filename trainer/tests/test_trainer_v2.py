import unittest

import numpy as np
import torch
from torch.nn.functional import smooth_l1_loss

from trainer.export import export_bytes
from trainer.model import blended_loss, decode_gpu
from trainer.ngp2_model import NGP2NNUE
from trainer.tests.synthetic import random_records
from trainer.train import initialize_weights, parser, sigma_metrics, sigma_target, with_ft_decay


def make_model(**options):
    torch.manual_seed(23)
    return NGP2NNUE("stack-dual-skip", 64, [0] * 64, **options)


class TrainerV2Tests(unittest.TestCase):
    def test_skip_options(self):
        for flags, value, decay in (([], 1.0, 0.01),
                                    (["--skip-init", "150", "--skip-no-wd"], 150.0, 0.0)):
            args = parser().parse_args(["--data", "train", "--out", "run", *flags])
            model = make_model(skip_init=args.skip_init, skip_no_wd=args.skip_no_wd)
            torch.testing.assert_close(model.skip_weight, torch.full((8,), value))
            groups = with_ft_decay(model, model.optimizer_groups(args.weight_decay), 0.001)
            optimizer = torch.optim.AdamW(groups)
            actual = [g["weight_decay"] for g in optimizer.param_groups
                      for p in g["params"] if p is model.skip_weight]
            self.assertEqual(actual, [decay])

    def test_init_from_strict_shared_tensors(self):
        original = make_model().state_dict()
        target = make_model(sigma_head=True)
        fresh_sigma = target.sigma_head.weight.detach().clone()
        state = {**original, "skip_weight": torch.full((8,), 15.0)}
        initialize_weights(target, {"model": state})
        for key, value in state.items():
            torch.testing.assert_close(target.state_dict()[key], value)
        torch.testing.assert_close(target.sigma_head.weight, fresh_sigma)

        with torch.no_grad():
            target.sigma_head.bias.fill_(3.0)
        restored = make_model(sigma_head=True)
        initialize_weights(restored, {"model": target.state_dict()})
        torch.testing.assert_close(restored.sigma_head.bias, torch.tensor([3.0]))
        for invalid in (dict(state, extra=torch.zeros(1)), dict(state, skip_weight=torch.zeros(1)),
                        dict(state, **{"sigma_head.weight": fresh_sigma}),
                        {key: value for key, value in state.items() if key != "b1"}):
            with self.assertRaises(RuntimeError):
                initialize_weights(target, {"model": invalid})
        with self.assertRaises(RuntimeError):
            initialize_weights(make_model(), {"model": target.state_dict()})

    def test_sigma_gradients_and_export(self):
        raw = torch.from_numpy(random_records(16, np.random.default_rng(31)).view(np.uint8).reshape(-1, 32))
        args = parser().parse_args(["--data", "train", "--out", "run", "--sigma-head"])
        self.assertTrue(args.sigma_detach_l2)
        self.assertEqual(args.sigma_loss_weight, 0.05)
        for quantized in (False, True):
            with self.subTest(fake_quantize=quantized):
                control = make_model(fake_quantization=quantized)
                features, stm, score, result, bucket = decode_gpu(raw, 8, control.king_map, 1)
                original_eval = control(features, stm, bucket)
                blended_loss(original_eval, score, result, 0.90).backward()
                for detach in (True, False):
                    model = make_model(fake_quantization=quantized, sigma_head=True, sigma_detach_l2=detach)
                    evaluation, sigma = model(features, stm, bucket, return_sigma=True)
                    self.assertTrue(torch.equal(evaluation, original_eval))
                    self.assertTrue((sigma > 0).all())
                    target = sigma_target(score, evaluation)
                    self.assertFalse(target.requires_grad)
                    loss = blended_loss(evaluation, score, result, 0.90) + 0.05 * smooth_l1_loss(sigma, target)
                    loss.backward()
                    self.assertGreater(model.sigma_head.weight.grad.norm().item(), 0)
                    self.assertEqual(export_bytes(model.state_dict()), export_bytes(control.state_dict()))
                    if detach:
                        for name, param in control.named_parameters():
                            self.assertTrue(torch.equal(param.grad, model.get_parameter(name).grad), name)
                    else:
                        self.assertFalse(torch.equal(control.head_weights[1].grad, model.head_weights[1].grad))
                        self.assertTrue(torch.equal(control.head_weights[2].grad, model.head_weights[2].grad))

    def test_sigma_metrics(self):
        prediction = torch.tensor([1., 2., 3.], dtype=torch.float64)
        target = torch.tensor([2., 4., 6.], dtype=torch.float64)
        totals = torch.stack(((prediction - target).abs().sum(), prediction.sum(), target.sum(),
                              prediction.square().sum(), target.square().sum(), (prediction * target).sum()))
        self.assertEqual(sigma_metrics(totals, 3), {"val_sigma_mae": 2.0, "val_sigma_corr": 1.0})
        self.assertEqual(sigma_metrics(torch.tensor([3., 3., 6., 3., 12., 6.]), 3)["val_sigma_corr"], 0.0)

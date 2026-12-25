"""The owned paired transformer with material-bucketed affine or stack heads."""

import torch
from torch import nn
from torch.nn import functional as F

from trainer.model import FeatureTransformer, SCALE
from trainer.paired_wire import (BUCKETS, HEAD_Q, LIMIT32, TRANSFORMER_Q, layer_scales, widths)
from trainer.sparse_features import sum_features


def pairwise(acc, stm):
    first, second = acc.chunk(2, dim=1)
    white, black = (first * second).chunk(2, dim=0)
    white_to_move = (stm == 0)[:, None]
    return torch.cat((torch.where(white_to_move, white, black),
                      torch.where(white_to_move, black, white)), dim=1)


def layer_shapes(layout):
    return zip(layout, layout[1:])


class PairedNNUE(FeatureTransformer):
    threat_weights = None
    head_layout = staticmethod(widths)
    head_layers = staticmethod(layer_shapes)

    def __init__(self, arch, hidden, king_map, king_factorizer=False):
        if king_map is None:
            raise ValueError("Paired heads require a king map")
        self.layout = self.head_layout(arch, hidden)
        super().__init__(hidden, BUCKETS, king_map, king_factorizer)
        self.head_weights = nn.ParameterList()
        self.head_biases = nn.ParameterList()
        for inputs, outputs in self.head_layers(self.layout):
            weight = torch.empty(BUCKETS, outputs, inputs)
            nn.init.normal_(weight, std=(0.2 if outputs == 1 else 0.8) / inputs ** 0.5)
            self.head_weights.append(nn.Parameter(weight))
            self.head_biases.append(nn.Parameter(torch.full((BUCKETS, outputs), 0. if outputs == 1 else .1)))
        self.telemetry = {}

    def forward(self, features, stm, bucket, *, collect_telemetry=False):
        acc = (sum_features(features, self.effective_w1()) + self.b1).clamp(0, 1)
        x = pairwise(acc, stm)
        if collect_telemetry:
            first, second = acc.detach().chunk(2, dim=1)
            self.telemetry = {"dead_pairs": ((first == 0) | (second == 0)).float().mean()}
            for name, factor in (("first_factor", first), ("second_factor", second)):
                self.telemetry[f"{name}_saturated"] = (factor == 1).float().mean()
        rows = torch.arange(len(x), device=x.device)
        for i, (weight, bias) in enumerate(zip(self.head_weights, self.head_biases), 1):
            outputs, inputs = weight.shape[1:]
            # One shared GEMM avoids materializing one full weight tensor per board.
            x = F.linear(x, weight.reshape(-1, inputs)).reshape(-1, BUCKETS, outputs)
            x = x[rows, bucket] + bias[bucket]
            if outputs != 1:
                x = x.clamp(0, 1)
                if collect_telemetry:
                    self.telemetry[f"head_{i}_dead"] = (x.detach() == 0).float().mean()
                    self.telemetry[f"head_{i}_saturated"] = (x.detach() == 1).float().mean()
        return x.squeeze(1) * SCALE

    def optimizer_groups(self, decay):
        weights = [self.w1, *self.head_weights]
        if self.w1_shared is not None:
            weights.append(self.w1_shared)
        return [{"params": weights, "weight_decay": decay},
                {"params": [self.b1, *self.head_biases], "weight_decay": 0.0}]

    @torch.no_grad()
    def clip_quantized(self):
        super().clip_quantized(qa=TRANSFORMER_Q)
        for i, (weight_q, bias_q) in enumerate(layer_scales(self.layout)):
            self.head_weights[i].clamp_(-128 / weight_q, 127 / weight_q)
            # Reserve enough space for every int8 term, rounding offset,
            # and float32 rounding at the int32 endpoints.
            bound = (LIMIT32 - self.layout[i] * 127 * 128 - HEAD_Q - 256) / bias_q
            self.head_biases[i].clamp_(-bound, bound)

    @torch.no_grad()
    def gradient_telemetry(self):
        for name in ("w1", "w1_shared", "b1"):
            parameter = getattr(self, name)
            if parameter is not None:
                first, second = parameter.grad.detach().chunk(2, dim=-1)
                self.telemetry[f"{name}_first_grad_norm"] = first.norm()
                self.telemetry[f"{name}_second_grad_norm"] = second.norm()
        for i, (weight, bias) in enumerate(zip(self.head_weights, self.head_biases), 1):
            self.telemetry[f"head_{i}_weight_grad_norm"] = weight.grad.norm()
            self.telemetry[f"head_{i}_bias_grad_norm"] = bias.grad.norm()
        return dict(zip(self.telemetry, torch.stack(list(self.telemetry.values())).tolist()))

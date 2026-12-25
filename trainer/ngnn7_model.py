"""NGNN7's bucketed hidden head with export-exact fake quantization."""

from contextlib import contextmanager

import torch
from torch import nn

from trainer.model import QA, SCALE, FeatureTransformer
from trainer.ngnn7_wire import BIAS_LIMIT, BIAS_Q, HEAD_Q, INPUT_SHIFT, L1, L2
from trainer.quantization import fake_quantize, trunc_div

_L1_CHUNK = 1024


@contextmanager
def _ieee_matmul():
    previous = torch.get_float32_matmul_precision()
    if previous == "highest":
        yield
        return
    torch.set_float32_matmul_precision("highest")
    try:
        yield
    finally:
        torch.set_float32_matmul_precision(previous)


class _TransformerMatmul(torch.autograd.Function):
    @staticmethod
    def forward(ctx, features, weights):
        ctx.save_for_backward(features, weights)
        with _ieee_matmul():
            return features @ weights

    @staticmethod
    def backward(ctx, gradient):
        features, weights = ctx.saved_tensors
        with torch.autocast(device_type=gradient.device.type, enabled=False), _ieee_matmul():
            feature_grad = gradient @ weights.T if ctx.needs_input_grad[0] else None
            weight_grad = features.T @ gradient if ctx.needs_input_grad[1] else None
        return feature_grad, weight_grad


class _TransformerQuantize(torch.autograd.Function):
    @staticmethod
    def forward(ctx, value):
        if value.dtype != torch.float32:
            raise ValueError("Fake quantization requires float32 parameters")
        # Reuse one widened buffer for the export rounding. A paired
        # reduction validates it without building full-sized boolean masks.
        units = value.double().mul_(QA).round_()
        lowest, highest = torch.aminmax(units)
        if not ((lowest >= -32768) & (highest <= 32767)):
            raise ValueError("Parameter cannot be represented after quantization")
        return units.float()

    @staticmethod
    def backward(ctx, gradient):
        return gradient * QA


def _first_layer(inputs, weights, bias):
    # Each FP32 dot and every partial sum is bounded by 1024 * 127 * 128
    # < 2**24, even at the int8 endpoints. Combine the narrow results and
    # bias in float64 to preserve cancellations and sums beyond 2**24.
    acc = bias
    for group, chunk_weights in zip(inputs.split(_L1_CHUNK, dim=1),
                                    weights.split(_L1_CHUNK, dim=1), strict=True):
        acc = acc + _TransformerMatmul.apply(group, chunk_weights.T).double()
    return acc


class NGNN7(FeatureTransformer):
    threat_weights = None

    def __init__(self, hidden: int, buckets: int, king_map, king_factorizer: bool = False):
        if king_map is None:
            raise ValueError("NGNN7 requires a king map")
        super().__init__(hidden, buckets, king_map, king_factorizer)
        self.l1 = nn.Parameter(torch.empty(buckets, L1, 2 * hidden))
        self.l1b = nn.Parameter(torch.full((buckets, L1), 0.125))
        self.l2 = nn.Parameter(torch.empty(buckets, L2, L1))
        self.l2b = nn.Parameter(torch.full((buckets, L2), 0.125))
        self.o = nn.Parameter(torch.empty(buckets, L2))
        self.ob = nn.Parameter(torch.zeros(buckets))
        for weights in (self.l1, self.l2, self.o):
            nn.init.normal_(weights, std=0.25 / weights.shape[-1] ** 0.5)

    def forward(self, features: torch.Tensor, stm: torch.Tensor,
                bucket: torch.Tensor | None = None) -> torch.Tensor:
        if self.buckets > 1:
            if bucket is None:
                raise ValueError("Material bucket indices are required")
            if bucket.shape != stm.shape or torch.any((bucket < 0) | (bucket >= self.buckets)):
                raise ValueError("Invalid material bucket indices")
        with torch.autocast(device_type=features.device.type, enabled=False), _ieee_matmul():
            w1 = _TransformerQuantize.apply(self.effective_w1())
            b1 = _TransformerQuantize.apply(self.b1)
            # Both decoders allow at most 32 active pieces per perspective.
            # Quantization bounds the merged factorizer rows and bias to int16,
            # so every partial sum is within (32 + 1) * 32768 < 2**24.
            acc = _TransformerMatmul.apply(features.float(), w1) + b1
            # Squaring the clipped integer stays below 2**16, and the
            # power-of-two division is exact in float32 before truncation.
            activation = trunc_div(acc.clamp(0, QA).square(), 1 << INPUT_SHIFT)
            white, black = activation.chunk(2, dim=0)
            white_to_move = (stm == 0)[:, None]
            inputs = torch.cat((torch.where(white_to_move, white, black),
                                torch.where(white_to_move, black, white)), dim=1)
            l1, l2, output = (fake_quantize(w, HEAD_Q, torch.int8).float()
                              for w in (self.l1, self.l2, self.o))
            biases = torch.cat((self.l1b, self.l2b, self.ob[:, None]), dim=1)
            biases = fake_quantize(biases, BIAS_Q, torch.int32)
            if torch.any(biases.abs() > BIAS_LIMIT):
                raise ValueError("NGNN7 head bias exceeds the accumulator limit")
            l1b, l2b, ob = biases.split((L1, L2, 1), dim=1)
            l2b, ob = l2b.float(), ob.float()

            def evaluate_group(group, index):
                z1 = _first_layer(group, l1[index], l1b[index]).clamp_min(0)
                a1 = trunc_div(z1, HEAD_Q).clamp_max(127).float()
                # The shorter layers plus bias fit in float32: even the
                # output's 32 * 127 * 128 + BIAS_LIMIT is below 2**24.
                z2 = (_TransformerMatmul.apply(a1, l2[index].T) + l2b[index]).clamp_min(0)
                a2 = trunc_div(z2, HEAD_Q).clamp_max(127)
                return _TransformerMatmul.apply(a2, output[index, :, None]).squeeze(1) + ob[index, 0]

            if self.buckets == 1:
                total = evaluate_group(inputs, 0)
            else:
                # Group positions once in bucket order, so backward scatters
                # one input gradient rather than a full tensor per bucket.
                matches = bucket == torch.arange(self.buckets, device=bucket.device)[:, None]
                sizes = matches.sum(dim=1).tolist()
                rows = matches.nonzero(as_tuple=True)[1]
                grouped = inputs.index_select(0, rows).split(sizes)
                scores = torch.cat([evaluate_group(group, i) for i, group in enumerate(grouped)])
                total = inputs.new_zeros(len(stm)).index_copy_(0, rows, scores)
            # The scaling product can exceed 2**24. Widen the scalar per
            # position before multiplying so signed truncation matches export.
            return trunc_div(total.double() * SCALE, BIAS_Q).clamp(-24999, 24999).float()

    @torch.no_grad()
    def clip_quantized(self) -> None:
        super().clip_quantized()
        for weights in (self.l1, self.l2, self.o):
            weights.clamp_(-128 / HEAD_Q, 127 / HEAD_Q)
        for bias in (self.l1b, self.l2b, self.ob):
            bias.clamp_(-BIAS_LIMIT / BIAS_Q, BIAS_LIMIT / BIAS_Q)

    def optimizer_groups(self, weight_decay):
        weights = [self.w1, self.l1, self.l2, self.o]
        if self.w1_shared is not None:
            weights.append(self.w1_shared)
        return [
            {"params": weights, "weight_decay": weight_decay},
            {"params": [self.b1, self.l1b, self.l2b, self.ob], "weight_decay": 0.0},
        ]

"""Train NGP2 in float or with the exact exported forward and STE gradients."""

import torch
from torch import nn
from torch.nn.functional import linear, softplus

from trainer.model import FeatureTransformer, SCALE
from trainer.ngp2_wire import (ACTIVATION_Q, AFFINE, BUCKETS, HEAD_KINDS, HEAD_Q, LIMIT32,
                               MAX_KING_BUCKETS, OUTPUT_Q, PAIR_DIVISOR, PAIR_Q, SCRELU_SHIFT,
                               SCORE_DENOMINATOR, SKIP_SHIFT, STACK, TRANSFORMER_Q, layer_shapes,
                               scales, widths)
from trainer.paired_model import PairedNNUE, pairwise
from trainer.pp3wide import PP3WIDE_ROWS
from trainer.quantization import fake_quantize, fake_t50416, trunc_div
from trainer.sparse_features import SparseFeatures, sum_features
from trainer.t50416 import (T50416_LIMIT, T50416_MARKER, T50416_ROWS, require_kb16, t50416_keys)


DEFAULT_SKIP_INIT = 1.0


class _Floor(torch.autograd.Function):
    @staticmethod
    def forward(ctx, value):
        return value.floor()

    @staticmethod
    def backward(ctx, gradient):
        return gradient


def piece_values():
    own = torch.tensor([100, 310, 330, 500, 950, 0], dtype=torch.float32) / SCALE
    return torch.cat((own, -own)).repeat_interleave(64)[:, None].repeat(1, BUCKETS)


class NGP2NNUE(PairedNNUE):
    max_king_buckets = MAX_KING_BUCKETS
    head_layout = staticmethod(widths)
    head_layers = staticmethod(layer_shapes)

    def __init__(self, head_kind, hidden, king_map, king_factorizer=False, psqt_buckets=0,
                 fake_quantization=False, *, skip_init=DEFAULT_SKIP_INIT, skip_no_wd=False,
                 sigma_head=False, sigma_detach_l2=True, pp3wide=False, t50416=False, sparse_features=False):
        if t50416:
            require_kb16(king_map)
            if head_kind != "stack-dual-skip" or psqt_buckets != BUCKETS or not pp3wide or not sparse_features or sigma_head:
                raise ValueError("T50416 requires sparse PS, PP_3Wide, stack, PSQT8 and no sigma")
        self.sparse_features = sparse_features
        self.step_trace = None
        if head_kind not in HEAD_KINDS:
            raise ValueError("Unsupported NGP2 head kind")
        if psqt_buckets not in (0, BUCKETS):
            raise ValueError("NGP2 PSQT requires zero or eight buckets")
        kind = HEAD_KINDS.index(head_kind) + 1
        if kind != STACK and (skip_init != DEFAULT_SKIP_INIT or skip_no_wd or sigma_head):
            raise ValueError("Skip and sigma options require the NGP2 stack-dual-skip head")
        super().__init__(kind, hidden, king_map, king_factorizer)
        self.kind = kind
        self.register_buffer("ngp2_head_kind", torch.tensor(kind))
        self.fake_quantize = fake_quantization
        self.register_parameter("pp3wide_weights", nn.Parameter(torch.zeros(PP3WIDE_ROWS, hidden))
                                if pp3wide else None)
        self.register_parameter("skip_weight", nn.Parameter(torch.full((BUCKETS,), skip_init,
                                                                       dtype=self.w1.dtype))
                                if kind == STACK else None)
        self.skip_no_wd = skip_no_wd
        self.sigma_head = nn.Linear(self.head_weights[2].shape[-1], 1) if sigma_head else None
        self.sigma_detach_l2 = sigma_detach_l2
        if kind == AFFINE:
            # Affine coefficients are cp per integer pair activation unit.
            with torch.no_grad():
                self.head_weights[0].mul_(SCALE / PAIR_Q)
        self.register_parameter("psqt", None)
        self.register_parameter("psqt_shared", None)
        if psqt_buckets:
            initial = piece_values()
            if king_factorizer:
                self.psqt_shared = nn.Parameter(initial)
                initial = torch.zeros_like(initial)
            self.psqt = nn.Parameter(initial.repeat(self.king_buckets, 1))

        self.register_parameter("t50416_weights", nn.Parameter(torch.zeros(T50416_ROWS, hidden, dtype=torch.float32))
                                if t50416 else None)
        if t50416:
            self.register_buffer("t50416_marker", torch.tensor(list(T50416_MARKER), dtype=torch.uint8))
            self.register_buffer("t_visits", torch.zeros(T50416_ROWS, dtype=torch.long), persistent=False)
            self.register_buffer("t_bad", torch.tensor(False), persistent=False)
            self.register_buffer("t_sources", torch.tensor([k[0] * 6 + k[1] for k in t50416_keys()]),
                                 persistent=False)

    def _inputs(self, features):
        if self.t50416_weights is not None:
            if len(features) != 3 or not all(isinstance(b, SparseFeatures) for b in features):
                raise ValueError("Expected three T50416 sparse bags")
            return features
        if self.pp3wide_weights is not None:
            ps, pp = features
            return ps, pp, None
        return features, None, None

    @torch.no_grad()
    def _observe_t(self, contacts, values, collect):
        if self.training:
            self.t_visits.scatter_add_(0, contacts.indices, torch.ones_like(contacts.indices))
        if collect:
            self.telemetry.update(t_sum_min=values.min().float(), t_sum_max=values.max().float())

    @torch.no_grad()
    def t_norms(self, values):
        squared = values.norm(dim=1).square()
        norms = squared.new_zeros(12).index_add_(0, self.t_sources, squared).sqrt()
        return {piece: value for piece, value in zip("PNBRQKpnbrqk", norms.tolist()) if piece.lower() != "k"}

    @torch.no_grad()
    def gradient_telemetry(self):
        result = super().gradient_telemetry()
        if self.t50416_weights is not None:
            grad = self.t50416_weights.grad
            result.update(t_grad_norm=grad.norm().item(), t_grad_by_source=self.t_norms(grad),
                          t_gradient_rows=grad.ne(0).any(1).sum().item())
        return result

    @torch.no_grad()
    def t_coverage(self):
        w = self.t50416_weights
        q = (w.double() * TRANSFORMER_Q).round().abs()
        columns = torch.stack((self.t_visits, self.t_visits.ne(0).long(),
                               *(q.eq(i).sum(1) for i in (0, 125, 126))), 1)
        sums = columns.new_zeros((12, 5)).index_add_(0, self.t_sources, columns)
        self.t_visits.zero_()
        return {piece: dict(zip(("visits", "visited_rows", "zero", "near_limit", "at_limit"), row))
                for piece, row in zip("PNBRQKpnbrqk", sums.tolist()) if piece.lower() != "k"}

    def effective_psqt(self):
        if self.psqt_shared is None:
            return self.psqt
        return (self.psqt.reshape(-1, 768, BUCKETS) + self.psqt_shared).reshape_as(self.psqt)

    def optimizer_groups(self, decay):
        groups = super().optimizer_groups(decay)
        groups[0]["params"].extend(param for param in (self.psqt, self.psqt_shared, self.pp3wide_weights,
                                                       self.t50416_weights)
                                   if param is not None)
        if self.skip_weight is not None:
            groups[int(self.skip_no_wd)]["params"].append(self.skip_weight)
        if self.sigma_head is not None:
            groups[0]["params"].append(self.sigma_head.weight)
            groups[1]["params"].append(self.sigma_head.bias)
        return groups

    def forward(self, features, stm, bucket, *, collect_telemetry=False, return_sigma=False):
        if return_sigma and self.sigma_head is None:
            raise ValueError("Sigma output requires a sigma head")
        if self.fake_quantize:
            return self.forward_quantized(features, stm, bucket, collect_telemetry=collect_telemetry,
                                          return_sigma=return_sigma)
        return self.forward_float(features, stm, bucket, collect_telemetry=collect_telemetry,
                                  return_sigma=return_sigma)

    def _sigma(self, l2, scale=1):
        if self.sigma_detach_l2:
            l2 = l2.detach()
        # The fake-quantized eval head reads integer activations. Give sigma the
        # same clipped activations in the float head's [0, 1] units.
        return softplus(self.sigma_head(l2.float() / scale).squeeze(-1).float()) * SCALE

    def _activation(self, accumulator, stm, limit, collect):
        acc = accumulator.clamp(0, limit)
        if collect:
            first, second = acc.detach().chunk(2, dim=1)
            self.telemetry = {"dead_pairs": ((first == 0) | (second == 0)).float().mean()}
            for name, factor in (("first_factor", first), ("second_factor", second)):
                self.telemetry[f"{name}_saturated"] = (factor == limit).float().mean()
        return pairwise(acc, stm)

    @staticmethod
    def _affine(x, weight, bias, rows, bucket):
        outputs, inputs = weight.shape[1:]
        return linear(x, weight.reshape(-1, inputs)).reshape(-1, BUCKETS, outputs)[rows, bucket] + bias[bucket]

    @staticmethod
    def _dual(square, linear_lane):
        zeros = torch.zeros_like(linear_lane[:, :1])
        return torch.cat((square, zeros, linear_lane, zeros), dim=1)

    @staticmethod
    def _psqt_difference(features, weights, stm, rows, bucket):
        white, black = sum_features(features, weights).chunk(2, dim=0)
        difference = (white - black)[rows, bucket]
        return torch.where(stm == 0, difference, -difference)

    def forward_float(self, features, stm, bucket, *, collect_telemetry=False, return_sigma=False):
        rows = torch.arange(len(stm), device=stm.device)
        features, pawn_pairs, contacts = self._inputs(features)
        acc = sum_features(features, self.effective_w1()) + self.b1
        if self.pp3wide_weights is not None:
            acc = acc + sum_features(pawn_pairs, self.pp3wide_weights)
        if contacts is not None:
            t_sum = sum_features(contacts, self.t50416_weights)
            acc = acc + t_sum
        x = self._activation(acc, stm, 1, collect_telemetry)
        if contacts is not None:
            self._observe_t(contacts, t_sum, collect_telemetry)
        if self.step_trace:
            self.step_trace.mark("FT")
        l1 = self._affine(x * PAIR_Q if self.kind == AFFINE else x, self.head_weights[0],
                          self.head_biases[0] * SCALE if self.kind == AFFINE else self.head_biases[0],
                          rows, bucket)
        if self.kind == STACK:
            visible = l1[:, :15].clamp(0, 1)
            l2 = self._affine(self._dual(visible.square(), visible), self.head_weights[1],
                              self.head_biases[1], rows, bucket)
            l2 = l2.clamp(0, 1)
            l3 = self._affine(l2, self.head_weights[2], self.head_biases[2], rows, bucket)
            skip_scale = ACTIVATION_Q * HEAD_Q**2 / (2**SKIP_SHIFT * SCORE_DENOMINATOR)
            output = l3[:, 0] * SCALE + l1[:, 15] * self.skip_weight[bucket] * skip_scale
        else:
            output = l1[:, 0]
        if self.psqt is not None:
            output = output + self._psqt_difference(features, self.effective_psqt(), stm, rows, bucket) * (SCALE / 2)
        if return_sigma:
            return output, self._sigma(l2)
        return output

    def forward_quantized(self, features, stm, bucket, *, collect_telemetry=False, return_sigma=False, trace=None):
        rows = torch.arange(len(stm), device=stm.device)
        with torch.autocast(device_type=stm.device.type, enabled=False):
            features, pawn_pairs, contacts = self._inputs(features)
            w1 = fake_quantize(self.effective_w1(), TRANSFORMER_Q, torch.int16)
            b1 = fake_quantize(self.b1, TRANSFORMER_Q, torch.int16)
            acc = sum_features(features, w1) + b1
            if self.pp3wide_weights is not None:
                pp = fake_quantize(self.pp3wide_weights, TRANSFORMER_Q, torch.int16)
                acc = acc + sum_features(pawn_pairs, pp)
            if contacts is not None:
                t_sum = sum_features(contacts, fake_t50416(self.t50416_weights))
                acc = acc + t_sum
            pair = self._activation(acc, stm, TRANSFORMER_Q, collect_telemetry)
            if contacts is not None:
                self._observe_t(contacts, t_sum / TRANSFORMER_Q, collect_telemetry)
            x = _Floor.apply(pair / PAIR_DIVISOR)
            if self.step_trace:
                self.step_trace.mark("FT")
            weight_type = torch.int16 if self.kind == AFFINE else torch.int8
            layers = [(fake_quantize(weight, wq, weight_type), fake_quantize(bias, bq, torch.int32))
                      for weight, bias, (wq, bq) in zip(self.head_weights, self.head_biases,
                                                       scales(self.kind, self.layout))]
            l1 = self._affine(x, *layers[0], rows, bucket)
            if self.kind == STACK:
                visible = l1[:, :15].clamp(0, ACTIVATION_Q * HEAD_Q)
                dual = self._dual(_Floor.apply(visible.square() / 2**SCRELU_SHIFT),
                                  _Floor.apply(visible / HEAD_Q))
                l2 = self._affine(dual, *layers[1], rows, bucket)
                l2_raw = l2
                shifted = _Floor.apply(l2 / HEAD_Q)
                l2 = shifted.clamp(0, ACTIVATION_Q)
                l3 = self._affine(l2, *layers[2], rows, bucket)
                skip_weight = fake_quantize(self.skip_weight, HEAD_Q, torch.int32)
                # Valid exports bound the shifted result to int32, so the
                # unshifted product fits exactly in the float64 STE path.
                skip = _Floor.apply(l1[:, 15] * skip_weight[bucket] / 2**SKIP_SHIFT)
                output = l3[:, 0] + skip
            else:
                output = l1[:, 0]
            if self.psqt is not None:
                weights = fake_quantize(self.effective_psqt(), OUTPUT_Q, torch.int32)
                diff = trunc_div(self._psqt_difference(features, weights, stm, rows, bucket), 2)
                if trace is not None and self.kind == STACK:
                    psqt = sum_features(features, weights).reshape(2, len(stm), BUCKETS)
                    trace.update(A=acc.reshape(2, len(stm), -1).transpose(0, 1),
                                 S=psqt[:, rows, bucket].T, x=x, l1=l1, dual=dual, l2_raw=l2_raw,
                                 shifted=shifted, l2=l2, l3=l3[:, 0], skip=skip, U=output, D=diff)
                output = output + diff
            evaluation = trunc_div(output, SCORE_DENOMINATOR).clamp(-24999, 24999).float()
            if return_sigma:
                return evaluation, self._sigma(l2, ACTIVATION_Q)
            return evaluation

    @torch.no_grad()
    def clip_quantized(self):
        if self.t50416_weights is not None:
            self.t_bad.logical_or_(~torch.stack([torch.isfinite(p).all() for p in self.parameters()]).all())
            self.t50416_weights.clamp_(-T50416_LIMIT / TRANSFORMER_Q, T50416_LIMIT / TRANSFORMER_Q)
        # NGP1's int8-only head clipping does not apply to NGP2.
        FeatureTransformer.clip_quantized(self, qa=TRANSFORMER_Q)
        if self.pp3wide_weights is not None:
            self.pp3wide_weights.clamp_(-32768 / TRANSFORMER_Q, 32767 / TRANSFORMER_Q)
        low, high = (-32768, 32767) if self.kind == AFFINE else (-128, 127)
        for weight, bias, (wq, bq) in zip(self.head_weights, self.head_biases,
                                        scales(self.kind, self.layout)):
            weight.clamp_(low / wq, high / wq)
            bias.clamp_(-(LIMIT32 - 256) / bq, (LIMIT32 - 256) / bq)
        if self.skip_weight is not None:
            self.skip_weight.clamp_(-(LIMIT32 - 256) / HEAD_Q, (LIMIT32 - 256) / HEAD_Q)
        if self.psqt is not None:
            limit = (LIMIT32 - 256) / OUTPUT_Q
            if self.psqt_shared is None:
                self.psqt.clamp_(-limit, limit)
            else:
                self.psqt_shared.clamp_(-limit, limit)
                self.psqt.reshape(-1, 768, BUCKETS).clamp_(-limit - self.psqt_shared, limit - self.psqt_shared)

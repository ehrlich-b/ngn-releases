"""NGN float model and GPU NGNP1 decoding, derived from the shared spec."""

from dataclasses import dataclass
from functools import lru_cache

import torch
from torch import nn

from trainer.king_buckets import validate_map
from trainer.quantization import quantized_forward
from trainer.sparse_features import SparseFeatures, sum_features
from trainer.threats import THREAT_FEATURES, decode_threats

QA, QB, SCALE = 255, 64, 400


def validate_hidden(hidden: int) -> None:
    if not 16 <= hidden <= 2048 or hidden % 16:
        raise ValueError("Hidden size must be a multiple of 16 in [16, 2048]")


def validate_buckets(buckets: int) -> None:
    if buckets not in (1, 2, 4, 8):
        raise ValueError("Buckets must be one of 1, 2, 4, 8")


@lru_cache(maxsize=8)
def _pp3wide_pairs(device):
    lower, higher = torch.triu_indices(48, 48, offset=1, device=device) + 8
    eligible = ((lower % 8) - (higher % 8)).abs() <= 1
    return lower[eligible], higher[eligible]


def _decode_pp3wide(board, occupied, squares, white_mirror, black_mirror):
    lower, higher = _pp3wide_pairs(board.device)
    transform = torch.cat((white_mirror, black_mirror ^ 56))[:, None]
    # Express pawns as 1 (own), 2 (opponent) or 0 (no pawn) in each perspective.
    white = ((board == 0) & occupied.bool()).to(torch.int8)
    black = (board == 6).to(torch.int8)
    pawns = torch.cat((white + 2 * black, black + 2 * white)).gather(1, squares ^ transform)
    first, second = pawns[:, lower], pawns[:, higher]
    active = (first != 0) & (second != 0)
    bags, pairs = torch.where(active)
    low_color, high_color = first[bags, pairs], second[bags, pairs]
    colors = torch.where(low_color == high_color, low_color - 1, low_color + 1)
    counts = active.sum(dim=1)
    offsets = torch.cat((counts.new_zeros(1), counts.cumsum(dim=0)))
    return SparseFeatures(4 * pairs + colors, offsets)


@lru_cache(maxsize=8)
def _t50416_tables(device):
    from trainer.t50416 import t50416_keys, require_kb16
    from trainer.king_buckets import load_map
    mapping = load_map("kb16", 16)
    require_kb16(mapping)
    keys = torch.tensor([tuple(k) for k in t50416_keys()], dtype=torch.long)
    c, a, d, b, s, t = keys.unbind(1)
    lut = torch.full((12, 64, 12, 64), -1, dtype=torch.int32)
    lut[c * 6 + a, s, d * 6 + b, t] = torch.arange(len(keys), dtype=torch.int32)
    between = [[0] * 64 for _ in range(64)]
    for source in range(64):
        for target in range(64):
            x, y = target % 8 - source % 8, target // 8 - source // 8
            if source != target and (x * y == 0 or abs(x) == abs(y)):
                step = (target - source) // max(abs(x), abs(y))
                between[source][target] = sum(1 << i for i in range(source + step, target, step))
    return (lut.to(device), torch.tensor(between, device=device, dtype=torch.long),
            torch.tensor(mapping, device=device, dtype=torch.long))


def _check_t50416(raw, codes, nibble, occupied, king_map):
    mapping = _t50416_tables(raw.device)[2]
    counts = occupied.sum(1, keepdim=True)
    active = nibble < counts
    valid = ((counts >= 2).all() & (counts <= 32).all() & (king_map == mapping).all()
             & ((codes < 12) | ~active).all() & (raw[:, 26] <= 2).all() & (raw[:, 27] <= 1).all()
             & (((codes == 5) & active).sum(1) == 1).all()
             & (((codes == 11) & active).sum(1) == 1).all())
    if raw.is_cuda:
        torch._assert_async(valid, "Invalid T50416 record or KB16 map")
    elif not valid:
        raise ValueError("Invalid T50416 record or KB16 map")


@dataclass
class T50416DecodeCounters:
    """Opt-in receipt counters. Slot identity is local to an input batch."""
    decoded_boards: int = 0
    decoded_ids: int = 0
    truncations: int = 0
    resampled: int = 0
    invalid: int = 0

    def visit(self, seen, tile, occupied, present):
        self.decoded_boards += len(present)
        self.resampled += int(seen[tile].sum())
        seen[tile] = True
        self.truncations += int((occupied.sum(1) > present.sum(1)).sum())

    def compact(self, rows, selected, indices):
        from trainer.t50416 import T50416_ROWS
        self.decoded_ids += indices.numel()
        self.truncations += int(((rows >= 0) & ~selected).sum())
        self.truncations += max(0, int(selected.sum()) - indices.numel())
        self.invalid += int((rows < -1).sum()) + int(((indices < 0) | (indices >= T50416_ROWS)).sum())


@torch.no_grad()
def _decode_t50416(board, occupied, occupancy, squares, white_mirror, black_mirror, trace, counters):
    lut, between, _ = _t50416_tables(board.device)
    rows = torch.empty((2, len(board), 32, 32), dtype=torch.int32, device=board.device)
    if counters is not None:
        seen = torch.zeros(len(board), dtype=torch.bool, device=board.device)
    for start in range(0, len(board), 1024):
        tile = slice(start, start + 1024)
        ranked = torch.where(occupied[tile].bool(), squares, 64).sort(1).values[:, :32]
        present = ranked < 64
        if counters is not None:
            counters.visit(seen, tile, occupied[tile], present)
        sq = ranked.clamp_max(63)
        code = board[tile].gather(1, sq)
        src, dst = sq[:, :, None], sq[:, None, :]
        visible = present[:, :, None] & present[:, None, :] & (src != dst)
        visible &= (between[src, dst] & occupancy[tile, :, None]) == 0
        for side, mirror in enumerate((white_mirror, black_mirror)):
            oriented = sq ^ mirror[tile, None] ^ (56 * side)
            relative = (code + 6 * side) % 12
            ids = lut[relative[:, :, None], oriented[:, :, None],
                      relative[:, None, :], oriented[:, None, :]]
            rows[side, tile] = ids.masked_fill_(~visible, -1)
    if trace:
        trace.mark("T_lookup")
    valid = rows >= 0
    counts = valid.sum((2, 3)).flatten()
    offsets = torch.cat((counts.new_zeros(1), counts.cumsum(0)))
    indices = rows[valid].long()
    if counters is not None:
        if not seen.all():
            raise ValueError("Skipped T50416 input slot")
        counters.compact(rows, valid, indices)
    return SparseFeatures(indices, offsets)


def decode_gpu(raw: torch.Tensor, buckets: int | None = None,
               king_map: torch.Tensor | None = None, king_buckets: int = 8, threats: bool = False,
               *, sparse_features: bool = False, pp3wide: bool = False, t50416: bool = False,
               trace=None, t50416_counters=None) -> tuple:
    """Return dense white/black perspectives and STM-relative labels on device.

    Input is contiguous uint8 [B,32]. Signed shifts still extract bit 63 exactly.
    Shards validates record values once, before this hot path is called.
    With threats=True, features is (dense pieces, (packed rows, bag offsets)).
    With sparse_features=True, piece features are packed rows and bag offsets.
    With pp3wide=True, features is (piece features, packed pawn-pair features).
    With t50416=True, add a third view-major bag of occupied contacts.
    If requested, also return material bucket indices computed on device:
    min(NB-1, (popcount(occupancy)-2)*NB//32). Empty records map to zero.
    """
    if t50416:
        if (threats or not sparse_features or not pp3wide or king_map is None or king_buckets != 16
                or king_map.shape != (64,) or king_map.device != raw.device or king_map.dtype != torch.long):
            raise ValueError("T50416 requires sparse PS, PP_3Wide and KB16 without NGNN5")
        if raw.ndim != 2 or raw.shape[1] != 32 or raw.dtype != torch.uint8 or not raw.is_contiguous():
            raise ValueError("Expected contiguous uint8[B,32]")
    batch = raw.shape[0]
    occupancy = raw[:, :8].view(torch.int64).reshape(batch, 1)
    squares = torch.arange(64, device=raw.device, dtype=torch.int64).reshape(1, 64)
    occupied = ((occupancy >> squares) & 1)
    order = (occupied.cumsum(dim=1) - 1).clamp_min(0)
    nibble = torch.arange(32, device=raw.device).reshape(1, 32)
    codes = (raw[:, 8:24][:, nibble[0] // 2].to(torch.int64) >> ((nibble % 2) * 4)) & 15
    if t50416:
        _check_t50416(raw, codes, nibble, occupied, king_map)
    board = torch.where(occupied.bool(), codes.gather(1, order), 0)
    white = (board // 6) * 384 + (board % 6) * 64 + squares
    black = (1 - board // 6) * 384 + (board % 6) * 64 + (squares ^ 56)
    if king_map is not None:
        white_king = ((board == 5) & occupied.bool()).to(torch.int64).argmax(dim=1)
        black_king = ((board == 11) & occupied.bool()).to(torch.int64).argmax(dim=1) ^ 56
        white_mirror = torch.where((white_king & 7) >= 4, 7, 0)
        black_mirror = torch.where((black_king & 7) >= 4, 7, 0)
        white = (white ^ white_mirror[:, None]) + king_map[white_king ^ white_mirror][:, None] * 768
        black = (black ^ black_mirror[:, None]) + king_map[black_king ^ black_mirror][:, None] * 768
    indices = torch.cat((white, black), dim=0)
    counts = occupied.sum(dim=1) if sparse_features or buckets is not None else None
    if sparse_features:
        offsets = torch.cat((counts.new_zeros(1), counts.repeat(2).cumsum(dim=0)))
        features = SparseFeatures(indices.masked_select(occupied.bool().repeat(2, 1)), offsets)
    else:
        features = torch.zeros((2 * batch, 768 * (king_buckets if king_map is not None else 1)),
                               device=raw.device, dtype=torch.float32)
        features.scatter_add_(1, indices, occupied.float().repeat(2, 1))
    stm = raw[:, 27].to(torch.int64)
    score = raw[:, 24:26].view(torch.int16).reshape(batch).float() * (1 - 2 * stm)
    result = raw[:, 26].float() * 0.5
    result = torch.where(stm == 0, result, 1 - result)
    if threats:
        if king_map is None:
            raise ValueError("NGNN5 requires a king map")
        features = (features, decode_threats(board, occupied, occupancy, king_map))
    if pp3wide:
        if king_map is None or threats:
            raise ValueError("PP_3Wide requires king inputs without threats")
        features = (features, _decode_pp3wide(board, occupied, squares, white_mirror, black_mirror))
    if trace:
        trace.mark("PS_PP")
    if t50416:
        contacts = _decode_t50416(board, occupied, occupancy, squares, white_mirror, black_mirror,
                                  trace, t50416_counters)
        features = (*features, contacts)
        if trace:
            trace.mark("T_compact")
    decoded = features, stm, score, result
    if buckets is None:
        return decoded
    validate_buckets(buckets)
    bucket = ((counts - 2) * buckets // 32).clamp(0, buckets - 1)
    return (*decoded, bucket)


class FeatureTransformer(nn.Module):
    max_king_buckets = 8

    def __init__(self, hidden: int, buckets: int, king_map, king_factorizer: bool):
        super().__init__()
        validate_hidden(hidden)
        validate_buckets(buckets)
        self.hidden, self.buckets = hidden, buckets
        self.king_buckets = 1
        self.king_map = None
        if king_map is not None:
            mapping = validate_map(king_map, self.max_king_buckets)
            self.king_buckets = max(mapping) + 1
            del self.king_map
            self.register_buffer("king_map", torch.tensor(mapping, dtype=torch.int64))
        if king_factorizer and (king_map is None or self.king_buckets < 2):
            raise ValueError("King factorizer requires at least two king buckets")
        self.w1 = nn.Parameter(torch.empty(768 * self.king_buckets, hidden))
        self.b1 = nn.Parameter(torch.full((hidden,), 0.25))
        nn.init.normal_(self.w1, mean=0, std=0.02)
        # Each bucket learns a residual over the shared rows. Starting at zero
        # preserves both the effective weights and the RNG stream.
        self.register_parameter("w1_shared", nn.Parameter(torch.zeros(768, hidden))
                                if king_factorizer else None)

    def effective_w1(self) -> torch.Tensor:
        if self.w1_shared is None:
            return self.w1
        return (self.w1.reshape(self.king_buckets, 768, self.hidden)
                + self.w1_shared).reshape(-1, self.hidden)

    @torch.no_grad()
    def clip_quantized(self, qa=QA) -> None:
        if self.w1_shared is None:
            self.w1.clamp_(-32768 / qa, 32767 / qa)
        else:
            self.w1_shared.clamp_(-32768 / qa, 32767 / qa)
            # Bound the sum that is used by forward and export; independently
            # clipping each component would allow an overflowing merged row.
            self.w1.reshape(self.king_buckets, 768, self.hidden).clamp_(
                -32768 / qa - self.w1_shared, 32767 / qa - self.w1_shared)
        self.b1.clamp_(-32768 / qa, 32767 / qa)


class NGNN(FeatureTransformer):
    def __init__(self, hidden: int = 256, buckets: int = 1, king_map=None,
                 king_factorizer: bool = False, threats: bool = False, fake_quantize: bool = False):
        super().__init__(hidden, buckets, king_map, king_factorizer)
        if fake_quantize and king_map is None:
            raise ValueError("Fake quantization requires NGNN3 king inputs")
        self.fake_quantize = fake_quantize
        if threats and king_map is None:
            raise ValueError("NGNN5 requires a king map")
        self.register_parameter("threat_weights", nn.Parameter(torch.zeros(
            self.king_buckets * THREAT_FEATURES, hidden)) if threats else None)
        # Keep single-bucket checkpoint shapes and floating arithmetic unchanged.
        self.o = nn.Parameter(torch.empty(2 * hidden if buckets == 1 else (buckets, 2 * hidden)))
        self.ob = nn.Parameter(torch.zeros(() if buckets == 1 else (buckets,)))
        nn.init.normal_(self.o, mean=0, std=0.05 / hidden ** 0.5)

    def forward(self, features: torch.Tensor | tuple, stm: torch.Tensor,
                bucket: torch.Tensor | None = None) -> torch.Tensor:
        if self.fake_quantize:
            return quantized_forward(self, features, stm, bucket)
        return self.forward_float(features, stm, bucket)

    def forward_float(self, features: torch.Tensor, stm: torch.Tensor,
                      bucket: torch.Tensor | None = None) -> torch.Tensor:
        """Original float reference, also available when fake quantization is on."""
        if self.threat_weights is not None:
            features, (indices, offsets) = features
            threat_acc = torch.nn.functional.embedding_bag(
                indices, self.threat_weights, offsets, mode="sum", include_last_offset=True)
        acc = sum_features(features, self.effective_w1()) + self.b1
        if self.threat_weights is not None:
            acc = acc + threat_acc
        activation = acc.clamp(0, 1).square()
        # Compute both STM orderings without materializing a gathered [B,2H].
        white, black = activation.chunk(2, dim=0)
        if self.buckets > 1:
            if bucket is None:
                raise ValueError("Material bucket indices are required")
            weights = self.o[bucket]
            us = torch.where((stm == 0)[:, None], white, black)
            them = torch.where((stm == 0)[:, None], black, white)
            output = (us * weights[:, :self.hidden] + them * weights[:, self.hidden:]).sum(dim=1)
            return (output.float() + self.ob[bucket]) * SCALE
        white_cp = white @ self.o[:self.hidden] + black @ self.o[self.hidden:]
        black_cp = black @ self.o[:self.hidden] + white @ self.o[self.hidden:]
        return (torch.where(stm == 0, white_cp, black_cp).float() + self.ob) * SCALE

    @torch.no_grad()
    def clip_quantized(self) -> None:
        super().clip_quantized()
        if self.threat_weights is not None:
            self.threat_weights.clamp_(-128 / QA, 127 / QA)
        self.o.clamp_(-1.98, 1.98)
        # Leave a representable float32 margin below int32's positive boundary.
        self.ob.clamp_(-2147483520 / (QA * QB), 2147483520 / (QA * QB))


def teacher_probability(score, k, q_scores=None):
    probability = torch.sigmoid(score / k)
    if q_scores is not None:
        probability = torch.where(q_scores, (score / 32000 + 1) * 0.5, probability)
    return probability


def blended_loss(evaluation: torch.Tensor, score: torch.Tensor, result: torch.Tensor,
                 lam: float = 0.75, k: float = 400, *, reduction: str = "mean", q_scores=None,
                 loss_power: float = 2.0) -> torch.Tensor:
    # Keep the probability residual in FP32 under autocast.
    target = lam * teacher_probability(score.float(), k, q_scores) + (1 - lam) * result.float()
    residual = torch.sigmoid(evaluation.float() / k) - target
    losses = residual.square() if loss_power == 2.0 else residual.abs().pow(loss_power)
    if reduction == "none":
        return losses
    if reduction == "mean":
        return losses.mean()
    raise ValueError(f"Unsupported blended loss reduction: {reduction}")


def warm_start_ngnn3(model, checkpoint):
    """Load coefficients only; a new objective gets a fresh optimizer/schedule."""
    config, state = checkpoint["config"], checkpoint["model"]
    if config.get("format") != 3 or model.threat_weights is None:
        raise ValueError("Warm start requires an NGNN3 checkpoint and NGNN5 model")
    if (config.get("hidden") != model.hidden or config.get("buckets", 1) != model.buckets
            or "king_map" not in state or not torch.equal(state["king_map"], model.king_map)
            or ("w1_shared" in state) != (model.w1_shared is not None)):
        raise ValueError("Warm start architecture or king map differs")
    expected = set(model.state_dict()) - {"threat_weights"}
    if set(state) != expected:
        raise ValueError("Warm start parameter set differs")
    model.load_state_dict({**state, "threat_weights": torch.zeros_like(model.threat_weights)})

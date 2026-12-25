"""Training-only disagreement weights and their matched placebo."""

import hashlib

import torch

from trainer.model import teacher_probability


DEFAULTS = (("disagree_mode", "off"), ("disagree_alpha", 0.0),
            ("disagree_cap", 0.25), ("disagree_noise_ceil", 0.60))


def disagreement(evaluation, score, k, q_scores=None):
    return (teacher_probability(score, k, q_scores) - torch.sigmoid(evaluation.detach() / k)).abs()


def raw_weights(distance, alpha, cap, noise_ceil):
    excess = distance.clamp(max=cap).masked_fill(distance > noise_ceil, 0)
    return 1.0 + alpha * excess


@torch.no_grad()
def batch_weights(evaluation, score, args, epoch, step, *, q_scores=None):
    distance = disagreement(evaluation, score, args.k, q_scores)
    alpha = args.disagree_alpha
    large_alpha = alpha >= torch.finfo(distance.dtype).max / distance.numel()
    raw = raw_weights(distance.double() if large_alpha else distance, alpha,
                      args.disagree_cap, args.disagree_noise_ceil)
    if large_alpha:
        # Cancel this scale in normalization to avoid overflowing the batch sum.
        raw = raw / raw.max()
    target = (raw / raw.mean()).detach()
    if args.disagree_mode == "placebo":
        key = f"{args.seed}:{epoch}:{step}".encode("ascii")
        seed = int.from_bytes(hashlib.blake2b(key, digest_size=8).digest(), "little")
        generator = torch.Generator(device=target.device).manual_seed(seed)
        order = torch.randperm(target.numel(), generator=generator, device=target.device)
        return target[order], target, distance
    return target, target, distance


class EpochWeightMetrics:
    """Aggregate weight extrema and position-weighted batch metrics online."""

    def __init__(self, device):
        self.minimum = torch.full((), float("inf"), device=device)
        self.maximum = torch.zeros((), device=device)
        self.totals = torch.zeros(3, dtype=torch.float64, device=device)

    @torch.no_grad()
    def update(self, weights, distance, noise_ceil):
        count = weights.numel()
        self.minimum = torch.minimum(self.minimum, weights.min())
        self.maximum = torch.maximum(self.maximum, weights.max())
        ess = weights.sum().square() / weights.square().sum()
        self.totals += torch.stack((torch.quantile(weights, 0.95).double() * count, ess.double(),
                                    (distance > noise_ceil).sum()))

    def metrics(self, count):
        p95, ess_ratio, noise_frac = (self.totals / count).tolist()
        return {"train_w_min": self.minimum.item(), "train_w_p95": p95,
                "train_w_max": self.maximum.item(), "train_ess_ratio": ess_ratio,
                "train_noise_frac": noise_frac}

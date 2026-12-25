"""Train NGN single and paired networks on NGNP1 shards, archives, or binpacks."""

import argparse
import hashlib
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
from fractions import Fraction
import json
from itertools import islice
import math
from pathlib import Path
import time

import numpy as np
import torch
from torch.nn.functional import smooth_l1_loss

from trainer.disagreement import DEFAULTS as DISAGREEMENT_DEFAULTS, EpochWeightMetrics, batch_weights
from trainer.export import export_state
from trainer import t50416_checkpoint as t_checkpoint
from trainer.feeder import BatchFeeder
from trainer.model import NGNN, SCALE, blended_loss, decode_gpu, validate_buckets, validate_hidden, warm_start_ngnn3
from trainer.ngnn7_model import NGNN7
from trainer.ngp2_model import DEFAULT_SKIP_INIT, NGP2NNUE
from trainer.ngp2_wire import HEAD_KINDS, MAX_KING_BUCKETS, widths as ngp2_widths
from trainer.ngnp import Shards
from trainer.ngnp_split import ContentShards, MatchedContentShards
from trainer.archive import Archive
from trainer.archive_binpack import ArchiveBinpack
from trainer.binpack_stream import Binpack, file_options, require_validated_binpacks
from trainer.king_buckets import load_map
from trainer.matched_corpus import MatchedArchive
from trainer.mixed import MixedBatches
from trainer.paired_model import PairedNNUE
from trainer.paired_wire import ARCHITECTURES, BUCKETS as PAIRED_BUCKETS


BINPACK_DEFAULTS = {
    "binpack_command": "binpack-stream",
    "binpack_keep": 1.0,
    "binpack_shuffle_records": 65536,
    "binpack_workers": 2,
    "binpack_scale": [],
    "binpack_post_factor": [],
    "binpack_legacy": [],
    "binpack_new": [],
    "binpack_manifest": None,
    "binpack_prefix": [],
    "binpack_january": [],
    "binpack_conflicts": None,
    "binpack_validation_records": 16384,
}

CUBIC_LOSS_SCALE = 10.0
DEFAULT_SIGMA_LOSS_WEIGHT = 0.05
NGP2_TRAINING_DEFAULTS = (("skip_init", DEFAULT_SKIP_INIT), ("skip_no_wd", False),
                         ("sigma_head", False), ("sigma_loss_weight", DEFAULT_SIGMA_LOSS_WEIGHT),
                         ("sigma_detach_l2", True))


def epoch_batches(shards: Shards, batch: int, positions: int, seed: int, *, feeder=None):
    """Superbatches can span multiple shard passes; never discard the final tail."""
    seen, cycle = 0, 0
    while seen < positions:
        batches = (shards.batches(batch, seed + cycle) if feeder is None else
                   shards.batches(batch, seed + cycle, feeder=feeder))
        for raw in batches:
            take = min(len(raw), positions - seen)
            if isinstance(shards, (Archive, MatchedArchive)):
                shards.record_exposure(take)
            yield raw[:take]
            seen += take
            if seen == positions:
                return
        cycle += 1


def prefetched(batches):
    """Overlap one CPU batch with GPU execution, with bounded memory/one thread."""
    iterator = iter(batches)
    with ThreadPoolExecutor(max_workers=1) as pool:
        future = pool.submit(next, iterator, None)
        while (raw := future.result()) is not None:
            future = pool.submit(next, iterator, None)
            yield raw


def training_raw_batches(shards, batch, positions, seed, device, *, feeder=None, mixer=None, ngnp=None, trace=None):
    batches = (epoch_batches(shards, batch, positions, seed, feeder=feeder) if mixer is None else
               mixer.batches(shards, ngnp, positions, seed, feeder=feeder))
    yield from device_batches(prefetched(batches) if feeder is None else batches, device, trace=trace)


def device_batches(batches, device, *, trace=None):
    iterator = iter(batches)
    while True:
        if trace:
            trace.mark("start")
        raw_numpy = next(iterator, None)
        if raw_numpy is None:
            return
        if trace:
            trace.raw(raw_numpy)
        # Transfer 32 bytes/position, without sending dense features over PCIe.
        raw = torch.from_numpy(np.ascontiguousarray(raw_numpy))
        raw = raw.pin_memory() if device.type == "cuda" else raw
        if trace:
            trace.mark("pin")
        yield raw


def validation_raw_batches(shards, batch, *, feeder=None):
    batches = (shards.batches(batch, 0, shuffle=False) if feeder is None else
               shards.batches(batch, 0, shuffle=False, feeder=feeder))
    for raw_numpy in batches:
        yield torch.from_numpy(np.ascontiguousarray(raw_numpy))


def sigma_target(score, evaluation):
    return (score - evaluation.detach()).abs()


def training_loss(evaluation, score, result, args, weight_metrics, epoch, step, *, sigma=None, q_scores=None):
    if weight_metrics is None:
        loss = blended_loss(evaluation, score, result, args.wdl, args.k,
                            q_scores=q_scores, loss_power=args.loss_power)
    else:
        weights, target, distance = batch_weights(evaluation, score, args, epoch, step, q_scores=q_scores)
        weight_metrics.update(target, distance, args.disagree_noise_ceil)
        losses = blended_loss(evaluation, score, result, args.wdl, args.k, reduction="none",
                              q_scores=q_scores, loss_power=args.loss_power)
        loss = (losses * weights).mean()
    if args.loss_power == 3.0:
        # At |residual| ~ .06 the cubic gradient is ~ .09 of the squared
        # gradient. Keep sparse updates above AdamW epsilon where possible.
        loss = loss * CUBIC_LOSS_SCALE
    if sigma is not None:
        loss = loss + args.sigma_loss_weight * smooth_l1_loss(sigma, sigma_target(score, evaluation))
    return loss


def sigma_metrics(totals, count):
    error, x, y, xx, yy, xy = totals.tolist()
    mae = error / count
    variance_x = xx - x * x / count
    variance_y = yy - y * y / count
    if not all(map(math.isfinite, (mae, variance_x, variance_y, xy))):
        raise RuntimeError("Non-finite sigma validation metrics; checkpoint not written")
    corr = (xy - x * y / count) / math.sqrt(variance_x * variance_y) if min(variance_x, variance_y) > 0 else 0.0
    return {"val_sigma_mae": mae, "val_sigma_corr": max(-1.0, min(1.0, corr))}


@torch.no_grad()
def validation_metrics(model, shards, batch, device, lam, k, *, combined_sigma_totals=None, feeder=None,
                       export_panels=None, source="validation"):
    """Visit every held-out record, including the tail, without updating weights."""
    model.eval()
    lambdas = (lam, 0.75, 0.0)
    total = torch.zeros(3, device=device, dtype=torch.float64)
    sigma_totals = (torch.zeros(6, device=device, dtype=torch.float64)
                    if getattr(model, "sigma_head", None) is not None else None)
    with_t = getattr(model, "t50416_weights", None) is not None
    if with_t:
        counts = torch.zeros(32, dtype=torch.long, device=device)
        errors = torch.zeros(32, dtype=torch.float64, device=device)
        validation_sha = hashlib.sha256()
    seen = 0
    for raw_cpu in validation_raw_batches(shards, batch, feeder=feeder):
        raw = raw_cpu.to(device)
        features, stm, score, result, bucket = decode_gpu(
            raw, model.buckets, model.king_map, model.king_buckets, model.threat_weights is not None,
            sparse_features=getattr(model, "sparse_features", False),
            pp3wide=getattr(model, "pp3wide_weights", None) is not None, t50416=with_t)
        if sigma_totals is None:
            evaluation = model(features, stm, bucket)
        else:
            evaluation, sigma = model(features, stm, bucket, return_sigma=True)
            target = sigma_target(score, evaluation).double()
            sigma = sigma.double()
            sigma_totals += torch.stack(((sigma - target).abs().sum(), sigma.sum(), target.sum(),
                                         sigma.square().sum(), target.square().sum(), (sigma * target).sum()))
        q_scores = raw[:, 31] == 1 if getattr(shards, "has_q_scores", False) else None
        if with_t:
            validation_sha.update(len(raw_cpu).to_bytes(4, "little") + raw_cpu.numpy().tobytes())
            lengths = features[2].offsets.diff()[:len(raw)]
            groups = 4 * bucket + (lengths > 0).long() + (lengths > 10).long() + (lengths > 24).long()
            loss = blended_loss(evaluation, score, result, lam, k, q_scores=q_scores, reduction="none")
            counts.scatter_add_(0, groups, torch.ones_like(groups))
            errors.scatter_add_(0, groups, loss.double())
            if not seen:
                panel = raw[:64].contiguous()
                bags, turn, _, _, material = decode_gpu(panel, 8, model.king_map, 16,
                                                         sparse_features=True, pp3wide=True, t50416=True)
                ref = model.forward_quantized(bags, turn, material)
                residual = model.forward_float(bags, turn, material) - ref
                panel_bytes = panel.cpu().numpy().tobytes()
                if export_panels is not None:
                    export_panels[source] = (panel_bytes, ref.tolist())
                diagnostics = dict(n=len(panel), sha256=hashlib.sha256(panel_bytes).hexdigest(),
                                   mean_abs_cp=residual.abs().mean().item(), max_abs_cp=residual.abs().max().item())
        for i, objective_lambda in enumerate(lambdas):
            loss = blended_loss(evaluation, score, result, objective_lambda, k, q_scores=q_scores)
            total[i] += loss.double() * len(raw_cpu)
        seen += len(raw_cpu)
    model.train()
    losses = (total / seen).tolist()
    if not all(math.isfinite(loss) for loss in losses):
        raise RuntimeError("Non-finite validation loss; checkpoint not written")
    metrics = dict(zip(("validation_loss", "validation_loss_lambda_075", "validation_loss_result"), losses))
    if with_t:
        metrics.update(validation_sha256=validation_sha.hexdigest(), validation_n=seen,
                       raw_integer_residuals=diagnostics,
                       t_material_bands=[dict(bucket=i // 4, band=("0", "1-10", "11-24", "25+")[i % 4],
                                              n=n, mse=value / n if n else None)
                                         for i, (n, value) in enumerate(zip(counts.tolist(), errors.tolist()))])
    if sigma_totals is not None:
        if combined_sigma_totals is not None:
            combined_sigma_totals.add_(sigma_totals)
        metrics.update(sigma_metrics(sigma_totals, seen))
    return metrics


def validation_loss(model, shards, batch, device, lam, k):
    return validation_metrics(model, shards, batch, device, lam, k)["validation_loss"]


def mixed_validation_metrics(model, archive, ngnp, batch, device, lam, k, *, feeder=None, export_panels=None):
    sigma_totals = (torch.zeros(6, device=device, dtype=torch.float64)
                    if getattr(model, "sigma_head", None) is not None else None)
    archive_losses = validation_metrics(model, archive, batch, device, lam, k,
                                        combined_sigma_totals=sigma_totals, feeder=feeder,
                                        export_panels=export_panels, source="archive")
    if ngnp.count:
        ngnp_losses = validation_metrics(model, ngnp, batch, device, lam, k,
                                         combined_sigma_totals=sigma_totals, feeder=feeder,
                                         export_panels=export_panels, source="ngnp")
        # Keep diagnostics and source identities intact in validation_by_source.
        combined = {
            key: (loss * archive.count + ngnp_losses[key] * ngnp.count) / (archive.count + ngnp.count)
            for key, loss in archive_losses.items()
            if key != "validation_n" and isinstance(loss, (int, float))
            and isinstance(ngnp_losses.get(key), (int, float))
        }
        if "validation_n" in archive_losses:
            combined["validation_n"] = archive_losses["validation_n"] + ngnp_losses["validation_n"]
        if "validation_sha256" in archive_losses:
            identity = [["archive", archive.count, archive_losses["validation_sha256"]],
                        ["ngnp", ngnp.count, ngnp_losses["validation_sha256"]]]
            framed = json.dumps(identity, separators=(",", ":")).encode()
            combined["validation_sha256"] = hashlib.sha256(framed).hexdigest()
        if sigma_totals is not None:
            combined.update(sigma_metrics(sigma_totals, archive.count + ngnp.count))
    else:
        ngnp_losses = dict.fromkeys(archive_losses)
        combined = archive_losses
    return dict(combined, validation_by_source={
        "archive": dict(archive_losses, validation_records=archive.count),
        "ngnp": dict(ngnp_losses, validation_records=ngnp.count),
    })


def learning_rate(args, step: int, total: int) -> float:
    if args.decay == "step":
        return args.lr * args.gamma ** (step // args.decay_steps)
    if args.decay == "cosine":
        fraction = min(step / max(total - 1, 1), 1)
        return args.lr * (args.min_lr_ratio + (1 - args.min_lr_ratio) * 0.5 * (1 + math.cos(math.pi * fraction)))
    return args.lr


def write_json(path, data):
    temporary = path.with_suffix(".json.tmp")
    temporary.write_text(json.dumps(data, indent=2, allow_nan=False) + "\n")
    temporary.replace(path)


def parser() -> argparse.ArgumentParser:
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--data", nargs="+", required=True, help="One or more quoted shard globs")
    cli.add_argument("--data-format", choices=("ngnp", "archive", "binpack"), default="ngnp")
    cli.add_argument("--matched-half-corpus", action="store_true",
                     help="Draw the same number of archive/binpack positions from a fixed half of training boards")
    cli.add_argument("--binpack-command", default=argparse.SUPPRESS,
                     help="Path to the binpack-stream executable (default: binpack-stream on PATH)")
    cli.add_argument("--binpack-keep", type=float, default=argparse.SUPPRESS,
                     help="Probability of keeping an eligible position (default: 1)")
    cli.add_argument("--binpack-shuffle-records", type=int, default=argparse.SUPPRESS,
                     help="Streaming shuffle buffer size (default: 65536, zero preserves input order)")
    cli.add_argument("--binpack-workers", type=int, default=argparse.SUPPRESS,
                     help="Parallel BINP chunk decoders (default: 2)")
    cli.add_argument("--binpack-scale", action="append", default=argparse.SUPPRESS,
                     help="Repeatable FILE=FACTOR raw score multiplier (default: 1 per file)")
    cli.add_argument("--binpack-post-factor", action="append", default=argparse.SUPPRESS,
                     metavar="FILE=FACTOR", help="Multiply rounded eligible K4 scores (repeatable, default: 1 per file)")
    cli.add_argument("--binpack-legacy", "--binpack-source-sha256", action="append", default=argparse.SUPPRESS,
                     help="Declare a legacy K4 FILE=SHA256 using the original uncompressed source SHA-256")
    cli.add_argument("--binpack-new", action="append", default=argparse.SUPPRESS, metavar="FILE",
                     help="Declare a new input file using the board-hash holdout")
    cli.add_argument("--binpack-manifest", default=argparse.SUPPRESS, metavar="FILE",
                     help="JSON Lines from binpack-stream validate, required for new inputs")
    cli.add_argument("--binpack-prefix", action="append", default=argparse.SUPPRESS, metavar="FILE=RECORDS",
                     help="Mix a new binpack prefix of eligible rows with --data-format archive")
    cli.add_argument("--binpack-january", action="append", default=argparse.SUPPRESS, metavar="FILE",
                     help="Use linear January producer Q targets for this mixed binpack prefix")
    cli.add_argument("--binpack-conflicts", default=argparse.SUPPRESS,
                     help="K4 conflicts.bin exclusion ledger used by ngnk4archive scatter")
    cli.add_argument("--binpack-validation-records", type=int, default=argparse.SUPPRESS,
                     help="Maximum fixed binpack holdout sample size (default: 16384)")
    cli.add_argument("--ngnp-data", nargs="+",
                     help="NGNP shard globs to mix with --data-format archive")
    cli.add_argument("--ngnp-fraction",
                     help="NGNP fraction per mixed batch, rounded to nearest row with ties rounded up")
    cli.add_argument("--archive-holdout-modulus", type=int, default=1024,
                     help="Archive board-content hash holdout fraction 1/N; N is a power of two")
    cli.add_argument("--archive-split-seed", type=int,
                     help="Archive content partition seed; default is --seed")
    cli.add_argument("--ngnp-holdout-modulus", type=int, default=0,
                     help="NGNP board holdout fraction 1/N; 0 keeps shard validation for NGNP-only runs; mixed uses the archive modulus")
    cli.add_argument("--ngnp-split-seed", type=int,
                     help="NGNP content partition seed; default is --seed for NGNP-only runs; mixed uses the archive split seed")
    cli.add_argument("--validation-data", nargs="+", help="Disjoint held-out shard globs; never optimized")
    cli.add_argument("--record-counts", type=Path,
                     help="JSON mapping of every training shard path to its frozen prefix record count")
    cli.add_argument("--out", type=Path, required=True)
    cli.add_argument("--hidden", type=int, help="Transformer width (single 256, paired 1024)")
    cli.add_argument("--buckets", type=int, choices=(1, 2, 4, 8), help="Output buckets (single 1, paired 8)")
    cli.add_argument("--arch", choices=("single", *ARCHITECTURES), default="single")
    cli.add_argument("--head-kind", choices=HEAD_KINDS, help="Select an NGP2 paired head")
    cli.add_argument("--trace-steps", type=int, default=0, help="Time the first N updates per epoch")
    cli.add_argument("--audit-batches", action="store_true", help="Hash all ordered canonical batches")
    cli.add_argument("--t50416", action="store_true", help="Use NGP2 v4 occupied-contact rows")
    cli.add_argument("--pp3wide", action="store_true", help="Train NGP2 with PP_3Wide pawn pairs")
    cli.add_argument("--psqt-buckets", type=int, choices=(0, 8), default=0, help="NGP2 PSQT buckets")
    cli.add_argument("--skip-init", type=float, default=DEFAULT_SKIP_INIT,
                     help="Initial NGP2 stack skip weight (default: %(default)s)")
    cli.add_argument("--skip-no-wd", action="store_true", help="Disable weight decay for the NGP2 stack skip weight")
    cli.add_argument("--sigma-head", action="store_true", help="Train the NGP2 stack to predict absolute eval error")
    cli.add_argument("--sigma-loss-weight", type=float, default=DEFAULT_SIGMA_LOSS_WEIGHT,
                     help="Weight of the sigma Smooth L1 loss (default: %(default)s)")
    cli.add_argument("--sigma-detach-l2", action=argparse.BooleanOptionalAction, default=True,
                     help="Keep sigma gradients out of L2 (default: on)")
    cli.add_argument("--telemetry-every", type=int, help="Paired gradient and activation reporting interval (default 1000, 0 disables)")
    cli.add_argument("--format", type=int, choices=(1, 2, 3, 5, 6, 7), help="Default: 1 for NB=1, otherwise 2")
    cli.add_argument("--residual-source", type=Path,
                     help="NGNN6: owned NGNN3 KB8/B8 zero-lift source (required)")
    cli.add_argument("--kb-map", help="King input map: default, recipe-v2, kb16, kb32 (NGP2) or JSON with 64 bucket IDs")
    cli.add_argument("--king-factorizer", action="store_true",
                     help="Learn shared feature rows plus king-bucket residuals; fold at export")
    cli.add_argument("--sparse-features", action="store_true", help="Sum packed piece feature rows")
    cli.add_argument("--fake-quantize", action="store_true",
                     help="NGNN3/NGP2: enable export-exact forward with straight-through gradients (always on for NGNN7)")
    cli.add_argument("--batch", type=int, default=16384)
    cli.add_argument("--feeder-workers", type=int, default=0,
                     help="CPU batch worker processes (default 0 keeps the original loader)")
    cli.add_argument("--lr", type=float, default=0.001)
    cli.add_argument("--epochs", "--superbatches", dest="epochs", type=int, default=10)
    cli.add_argument("--positions-per-epoch", "--positions-per-superbatch", type=int, default=0,
                     help="0 uses the filtered row count (archive count for mixed runs); sources cycle as needed")
    cli.add_argument("--decay", choices=("cosine", "step", "none"), default="cosine")
    cli.add_argument("--decay-steps", type=int, default=1000)
    cli.add_argument("--gamma", type=float, default=0.5)
    cli.add_argument("--min-lr-ratio", type=float, default=0.1)
    cli.add_argument("--loss-power", type=float, default=2.0,
                     help="Exponent > 1 for absolute probability error (training only, default 2, cubic scaled by 10)")
    cli.add_argument("--wdl", type=float, help="Score sigmoid blend lambda (single .75, paired .90)")
    cli.add_argument("--k", type=float, default=400)
    cli.add_argument("--disagree-mode", choices=("off", "target", "placebo"),
                     help="Training-only disagreement weighting (default: %(default)s)")
    cli.add_argument("--disagree-alpha", type=float,
                     help="Nonnegative disagreement weight slope (default: %(default)s)")
    cli.add_argument("--disagree-cap", type=float,
                     help="Disagreement clamp in (0, 1] (default: %(default)s)")
    cli.add_argument("--disagree-noise-ceil", type=float,
                     help="Skip upweighting above this disagreement (default: %(default)s)")
    cli.set_defaults(**dict(DISAGREEMENT_DEFAULTS))
    cli.add_argument("--weight-decay", type=float, default=0.01)
    cli.add_argument("--ft-weight-decay", type=float,
                     help="Separate transformer and PSQT decay (NGP2 default: 0; otherwise use legacy groups)")
    cli.add_argument("--drop-flags", type=lambda s: int(s, 0), default=0x0F)
    cli.add_argument("--min-ply", type=int, default=0)
    cli.add_argument("--block-records", type=int, default=262144)
    cli.add_argument("--seed", type=int, default=20261005)
    cli.add_argument("--device", default="cuda")
    cli.add_argument("--threads", type=int, default=4)
    cli.add_argument("--precision", choices=("fp32", "bf16"), default="bf16")
    restart = cli.add_mutually_exclusive_group()
    restart.add_argument("--resume", type=Path)
    restart.add_argument("--init-from", type=Path, help="Load model weights and start a new optimizer and schedule")
    restart.add_argument("--warm-start", type=Path, help="Initialize NGNN5 from NGNN3; reset optimizer and schedule")
    cli.add_argument("--keep-best-only", action="store_true",
                     help="Retain latest and best checkpoints/exports instead of every epoch")
    return cli


def with_ft_decay(model, groups, ft_decay):
    if ft_decay is None:
        return groups
    names = ("w1", "w1_shared", "pp3wide_weights", "t50416_weights", "psqt", "psqt_shared", "b1")
    transformer_ids = {id(getattr(model, name, None)) for name in names}
    head_groups, transformer = [], []
    for group in groups:
        remaining = []
        for parameter in group["params"]:
            (transformer if id(parameter) in transformer_ids else remaining).append(parameter)
        if remaining:
            head_groups.append({**group, "params": remaining})
    return [{"params": transformer, "weight_decay": ft_decay}, *head_groups]


def initialize_weights(model, checkpoint):
    """Load every shared tensor strictly, allowing only a newly added sigma head."""
    state = checkpoint["model"]
    t_checkpoint.check_state(state, checkpoint.get("config"))
    current = model.state_dict()
    if ("t50416_marker" in state) != ("t50416_marker" in current):
        raise ValueError("Cannot initialize across T50416 layouts")
    if "king_map" in state and "king_map" in current and not torch.equal(state["king_map"], current["king_map"]):
        raise ValueError("Init-from king map differs")
    sigma = {key: value for key, value in current.items() if key.startswith("sigma_head.")}
    if sigma and sigma.keys().isdisjoint(state):
        state = {**state, **sigma}
    model.load_state_dict(state, strict=True)


def save_checkpoint(out, stem, checkpoint, model, format, export_panels):
    if checkpoint["config"].get("t50416"):
        if model.t_bad.item():
            raise RuntimeError("Non-finite T50416 update")
        return t_checkpoint.publish(out, stem, checkpoint, export_state, export_panels)
    destination = out / f"{stem}.pt"
    temporary = destination.with_suffix(".pt.tmp")
    torch.save(checkpoint, temporary)
    temporary.replace(destination)
    export_state(checkpoint["model"], out / f"{stem}.nnue", format)
    if getattr(model, "sigma_head", None) is not None:
        write_json(out / f"{stem}.sigma.json", {
            "version": 1, "units": "cp", "activation": "softplus", "scale_cp": SCALE,
            "weight": model.sigma_head.weight.detach().squeeze(0).tolist(),
            "bias": model.sigma_head.bias.detach().item(),
        })


def parse_training_args(argv=None):
    cli = parser()
    args = cli.parse_args(argv)
    if args.trace_steps < 0:
        cli.error("--trace-steps must be nonnegative")
    if args.t50416:
        from trainer.t50416 import require_kb16
        if (args.head_kind != "stack-dual-skip" or not args.pp3wide or not args.sparse_features
                or args.psqt_buckets != 8 or args.buckets not in (None, 8) or args.sigma_head
                or args.format is not None or args.warm_start or args.residual_source):
            cli.error("--t50416 requires sparse stack-dual-skip with PP_3Wide, eight buckets, PSQT8 and no sigma")
        require_kb16(load_map(args.kb_map or "kb16", MAX_KING_BUCKETS))
        ngp2_widths(2, args.hidden if args.hidden is not None else 1024)
    if not math.isfinite(args.loss_power) or args.loss_power <= 1:
        cli.error("--loss-power must be finite and greater than 1")
    if args.matched_half_corpus and args.data_format == "ngnp":
        cli.error("--matched-half-corpus requires archive or binpack data")
    if args.feeder_workers < 0:
        cli.error("--feeder-workers must be nonnegative")
    archive_binpack = args.data_format == "archive" and hasattr(args, "binpack_prefix")
    if args.data_format != "binpack" and not archive_binpack:
        if any(hasattr(args, name) for name in BINPACK_DEFAULTS):
            cli.error("--binpack-* options require binpack data or archive data with --binpack-prefix")
        return cli, args, None

    for name, default in BINPACK_DEFAULTS.items():
        if not hasattr(args, name):
            setattr(args, name, default)
    args.archive_split_seed = args.seed if args.archive_split_seed is None else args.archive_split_seed
    if args.feeder_workers:
        cli.error("--feeder-workers is unsupported with binpack data")
    if args.binpack_january and not archive_binpack:
        cli.error("--binpack-january requires archive data with --binpack-prefix")
    try:
        require_validated_binpacks(args.binpack_new, args.binpack_manifest)
    except (OSError, ValueError) as error:
        cli.error(str(error))
    if archive_binpack:
        if args.binpack_january and args.sigma_head:
            cli.error("--sigma-head requires centipawn targets")
        if args.binpack_legacy or args.binpack_conflicts or args.binpack_keep != 1:
            cli.error("Mixed binpack prefixes require new data with no conflicts ledger or probability skip")
        if (args.ngnp_data is not None or args.ngnp_fraction is not None or args.validation_data
                or args.record_counts or args.ngnp_holdout_modulus or args.ngnp_split_seed is not None
                or args.min_ply or args.drop_flags != 0x0F):
            cli.error("Mixed binpack prefixes use the archive board holdout and cannot mix NGNP")
        modulus = args.archive_holdout_modulus
        if not 2 <= modulus <= 1 << 64 or modulus & (modulus - 1):
            cli.error("Archive holdout modulus must be a power of two in [2, 2**64]")
        if args.block_records < 1 or args.binpack_validation_records < 1 or args.positions_per_epoch < 1:
            cli.error("Mixed binpack prefixes require positive block, validation and epoch sizes")
        try:
            return cli, args, ArchiveBinpack(args)
        except (OSError, ValueError) as error:
            cli.error(str(error))
    if args.binpack_prefix:
        cli.error("--binpack-prefix requires --data-format archive")
    try:
        source = Binpack(args.data, args.binpack_command, args.binpack_keep, args.binpack_shuffle_records,
                         args.binpack_workers, args.binpack_scale, args.binpack_legacy, args.binpack_new,
                         args.binpack_conflicts, args.archive_split_seed, args.archive_holdout_modulus,
                         args.block_records, matched_half=args.matched_half_corpus,
                         post_factors=args.binpack_post_factor)
    except ValueError as error:
        cli.error(str(error))
    return cli, args, source


def nonunit_post_factors(values, paths):
    factors = file_options(values, paths, "--binpack-post-factor", float)
    return {path: factor for path, factor in factors.items() if factor != 1}


def main() -> None:
    cli, args, binpack_source = parse_training_args()
    with ExitStack() as resources:
        feeder = resources.enter_context(BatchFeeder(args.feeder_workers)) if args.feeder_workers else None
        train(cli, args, feeder, resources, binpack_source)


def train(cli, args, feeder, resources, binpack_source):
    if not math.isfinite(args.disagree_alpha) or args.disagree_alpha < 0:
        cli.error("--disagree-alpha must be finite and nonnegative")
    if not 0 < args.disagree_cap <= 1:
        cli.error("--disagree-cap must be in (0, 1]")
    if not args.disagree_cap <= args.disagree_noise_ceil <= 1:
        cli.error("--disagree-noise-ceil must be in [--disagree-cap, 1]")
    ngp2 = args.head_kind is not None
    if args.head_kind != "stack-dual-skip" and any(
            getattr(args, key) != default for key, default in NGP2_TRAINING_DEFAULTS):
        raise ValueError("Skip and sigma options require --head-kind stack-dual-skip")
    if (not math.isfinite(args.skip_init) or not math.isfinite(args.sigma_loss_weight)
            or args.sigma_loss_weight < 0):
        raise ValueError("Invalid skip initialization or sigma loss weight")
    if ngp2:
        legacy_arch = "paired-affine" if args.head_kind == "affine-i16" else "paired-stack"
        if args.arch not in ("single", legacy_arch):
            raise ValueError("--arch conflicts with --head-kind")
        args.arch = legacy_arch
        if args.ft_weight_decay is None:
            args.ft_weight_decay = 0.0
    elif args.psqt_buckets:
        raise ValueError("--psqt-buckets requires an NGP2 --head-kind")
    if args.pp3wide and not ngp2:
        raise ValueError("--pp3wide requires an NGP2 --head-kind")
    paired = args.arch in ARCHITECTURES
    if args.hidden is None:
        args.hidden = 1024 if paired else 256
    if args.buckets is None:
        args.buckets = PAIRED_BUCKETS if paired else 1
    if args.wdl is None:
        args.wdl = .90 if paired else .75
    if args.kb_map is None:
        args.kb_map = "kb16" if ngp2 else "recipe-v2" if paired else "default"
    if paired:
        if (args.format is not None or args.buckets != PAIRED_BUCKETS or (args.fake_quantize and not ngp2)
                or args.warm_start or args.residual_source):
            raise ValueError("Paired heads require eight buckets and no format, warm-start or residual-source override; "
                             "paired fake quantization requires NGP2")
        if ngp2:
            ngp2_widths(HEAD_KINDS.index(args.head_kind) + 1, args.hidden)
        if args.telemetry_every is None:
            args.telemetry_every = 1000
        if args.telemetry_every < 0:
            raise ValueError("Telemetry interval must be nonnegative")
    elif args.telemetry_every is not None:
        raise ValueError("Telemetry requires a paired head")
    validate_hidden(args.hidden)
    validate_buckets(args.buckets)
    if not paired:
        args.format = args.format or (2 if args.buckets > 1 else 1)
    if args.format == 1 and args.buckets != 1:
        raise ValueError("NGNN1 requires --buckets 1")
    if not paired and args.format not in (3, 5, 6, 7) and args.kb_map != "default":
        raise ValueError("--kb-map requires --format 3, 5 or 7")
    if args.sparse_features and args.format in (5, 6, 7):
        raise ValueError("--sparse-features requires a paired head or --format 1, 2 or 3")
    residual_model = None
    if args.format == 6:
        from trainer.residual_model import ResidualNGNN
        if (args.residual_source is None or args.king_factorizer or args.kb_map != "default"
                or args.buckets != 8 or args.precision != "fp32"):
            raise ValueError("NGNN6 requires --residual-source, --buckets 8, --precision fp32 and no map/factorizer override")
        source = args.residual_source.read_bytes()
        residual_model = ResidualNGNN.from_ngnn3(source)
        if args.hidden != residual_model.hidden:
            raise ValueError("NGNN6 hidden width differs from its source")
        args.residual_source_sha256 = hashlib.sha256(source).hexdigest()
    elif args.residual_source is not None:
        raise ValueError("--residual-source requires --format 6")
    king_map = (residual_model.king_map.tolist() if residual_model is not None else
                load_map(args.kb_map, MAX_KING_BUCKETS if ngp2 else 8)
                if paired or args.format in (3, 5, 6, 7) else None)
    king_inputs = paired or args.format in (3, 5, 6, 7)
    if args.king_factorizer and (king_map is None or max(king_map) < 1):
        raise ValueError("King factorizer requires at least two king buckets")
    if args.fake_quantize and not ngp2 and args.format not in (3, 7):
        raise ValueError("Fake quantization requires NGP2 or --format 3 or 7")
    args.fake_quantize = args.fake_quantize or args.format == 7
    if (args.batch < 1 or args.epochs < 1 or args.threads < 1 or args.lr < 0 or args.k <= 0
            or not 0 <= args.wdl <= 1 or args.positions_per_epoch < 0 or args.weight_decay < 0
            or (args.ft_weight_decay is not None
                and (not math.isfinite(args.ft_weight_decay) or args.ft_weight_decay < 0))
            or args.decay_steps < 1 or not 0 < args.gamma <= 1 or not 0 <= args.min_lr_ratio <= 1):
        raise ValueError("Invalid training options")
    mixer = None
    if args.ngnp_data is not None or args.ngnp_fraction is not None:
        if args.data_format != "archive" or args.ngnp_data is None or args.ngnp_fraction is None:
            raise ValueError("Mixed training requires --data-format archive, --ngnp-data and --ngnp-fraction")
        if args.validation_data:
            raise ValueError("Mixed training uses content holdouts and cannot use --validation-data")
        try:
            fraction = Fraction(args.ngnp_fraction)
        except (ValueError, ZeroDivisionError) as error:
            raise ValueError("--ngnp-fraction must be a number between 0 and 1") from error
        mixer = MixedBatches(args.batch, fraction)
        args.ngnp_fraction = str(fraction)
    torch.set_num_threads(args.threads)
    torch.set_num_interop_threads(1)
    torch.set_float32_matmul_precision("high")
    # Checkpoint continuation must preserve floating point updates exactly.
    if torch.device(args.device).type == "cpu":
        torch.use_deterministic_algorithms(True)
    torch.manual_seed(args.seed)
    device = torch.device(args.device)
    if device.type == "cuda" and not torch.cuda.is_available():
        raise RuntimeError("CUDA is unavailable; use --device cpu explicitly for tests")
    use_amp = args.precision == "bf16" and device.type == "cuda"
    binpack = binpack_source is not None
    record_counts = json.loads(args.record_counts.read_text()) if args.record_counts else None
    ngnp = ngnp_validation = None
    archive_binpack = isinstance(binpack_source, ArchiveBinpack)
    has_q_scores = archive_binpack and binpack_source.has_q_scores
    if binpack:
        if (args.record_counts or args.validation_data or args.min_ply or args.drop_flags != 0x0F
                or args.ngnp_holdout_modulus or args.ngnp_split_seed is not None):
            raise ValueError("Binpack uses its own filters and archive board holdout")
        if not args.positions_per_epoch:
            raise ValueError("Binpack requires a positive --positions-per-epoch")
        shards = binpack_source
        validation = shards.validation(args.seed, args.positions_per_epoch, args.binpack_validation_records)
    elif args.data_format == "archive":
        if mixer is None and (args.record_counts or args.validation_data or args.min_ply or args.drop_flags != 0x0F
                              or args.ngnp_holdout_modulus or args.ngnp_split_seed is not None):
            raise ValueError("Archive uses its own content holdout and lacks NGNP flags/ply; "
                             "--record-counts, --validation-data, NGNP split options and custom filters are unsupported")
        args.archive_split_seed = args.seed if args.archive_split_seed is None else args.archive_split_seed
        if mixer is not None:
            if (args.ngnp_holdout_modulus not in (0, args.archive_holdout_modulus)
                    or args.ngnp_split_seed not in (None, args.archive_split_seed)):
                raise ValueError("Mixed training requires the same holdout seed and modulus for archive and NGNP")
            args.ngnp_holdout_modulus = args.archive_holdout_modulus
            args.ngnp_split_seed = args.archive_split_seed
        shards = Archive(args.data, args.block_records, args.archive_split_seed, args.archive_holdout_modulus)
        validation = shards.holdout()
        if mixer is not None:
            ngnp = ContentShards(args.ngnp_data, args.drop_flags, args.min_ply, args.block_records,
                                 king_inputs, record_counts,
                                 args.ngnp_holdout_modulus, args.ngnp_split_seed,
                                 archive_normalized=True, mirror_files=king_map is not None)
            ngnp_validation = ngnp.holdout()
    else:
        if args.ngnp_holdout_modulus:
            if args.validation_data:
                raise ValueError("NGNP content holdout cannot be combined with --validation-data")
            args.ngnp_split_seed = args.seed if args.ngnp_split_seed is None else args.ngnp_split_seed
            shards = ContentShards(args.data, args.drop_flags, args.min_ply, args.block_records,
                                   king_inputs, record_counts,
                                   args.ngnp_holdout_modulus, args.ngnp_split_seed)
            validation = shards.holdout()
        else:
            if args.ngnp_split_seed is not None:
                raise ValueError("--ngnp-split-seed requires --ngnp-holdout-modulus")
            shards = Shards(args.data, args.drop_flags, args.min_ply, args.block_records, king_inputs, record_counts)
            validation = (Shards(args.validation_data, args.drop_flags, args.min_ply, args.block_records, king_inputs)
                          if args.validation_data else None)
    if record_counts is not None:
        record_counts = {str(Path(p).resolve()): n for p, n in record_counts.items()}
    if args.data_format == "ngnp" and not args.ngnp_holdout_modulus and validation and set(map(lambda p: Path(p).resolve(), shards.paths)) & set(
            map(lambda p: Path(p).resolve(), validation.paths)):
        raise ValueError("Training and validation shards overlap")
    positions = args.positions_per_epoch or shards.count
    raw_records, filtered_records = (None, None) if binpack else (shards.raw_count, shards.count)
    if archive_binpack:
        raw_records = shards.raw_count
    validation_records = validation.count if validation else 0
    if args.sigma_head and not validation_records:
        raise ValueError("--sigma-head requires held-out validation records")
    if mixer is not None:
        raw_records += ngnp.raw_count
        filtered_records += ngnp.count
        validation_records += ngnp_validation.count
        steps_per_epoch = math.ceil(positions / args.batch)
    elif binpack:
        steps_per_epoch = math.ceil(positions / args.batch)
    else:
        # Single-source batches may have partial batches at pass boundaries.
        steps_per_pass = math.ceil(shards.count / args.batch)
        passes, remainder = divmod(positions, shards.count)
        steps_per_epoch = passes * steps_per_pass + math.ceil(remainder / args.batch)
    total_steps = args.epochs * steps_per_epoch
    if ngp2:
        model = NGP2NNUE(args.head_kind, args.hidden, king_map, args.king_factorizer,
                        args.psqt_buckets, args.fake_quantize, skip_init=args.skip_init,
                        skip_no_wd=args.skip_no_wd, sigma_head=args.sigma_head,
                        sigma_detach_l2=args.sigma_detach_l2, pp3wide=args.pp3wide,
                        t50416=args.t50416, sparse_features=args.sparse_features)
    elif paired:
        model = PairedNNUE(args.arch, args.hidden, king_map, args.king_factorizer)
    elif args.format == 7:
        model = NGNN7(args.hidden, args.buckets, king_map, args.king_factorizer)
    else:
        model = residual_model or NGNN(args.hidden, args.buckets, king_map, args.king_factorizer,
                                      threats=args.format == 5, fake_quantize=args.fake_quantize)
    if args.init_from:
        initialize_weights(model, t_checkpoint.load_checkpoint(args.init_from, "cpu"))
    model = model.to(device)
    model.sparse_features = args.sparse_features
    if args.warm_start:
        warm_start_ngnn3(model, torch.load(args.warm_start, map_location=device, weights_only=True))
    if paired or args.format in (6, 7):
        groups = model.optimizer_groups(args.weight_decay)
    else:
        decayed = [model.w1, model.o]
        if model.threat_weights is not None:
            decayed.append(model.threat_weights)
        if model.w1_shared is not None:
            decayed.append(model.w1_shared)
        groups = [
            {"params": decayed, "weight_decay": args.weight_decay},
            {"params": [model.b1, model.ob], "weight_decay": 0.0},
        ]
    optimizer = torch.optim.AdamW(with_ft_decay(model, groups, args.ft_weight_decay),
                                  lr=args.lr, fused=device.type == "cuda")
    if args.t50416:
        args.t50416_layout = t_checkpoint.layout(model.hidden, args.king_factorizer)
        args.input_sha256 = t_checkpoint.input_hashes(args, shards, validation, ngnp, ngnp_validation)
        args.optimizer_names = t_checkpoint.optimizer_names(model, optimizer)
    first_epoch, step, history = 0, 0, []
    if args.resume:
        checkpoint = t_checkpoint.load_checkpoint(args.resume, device)
        saved = checkpoint["config"]
        # Restoring with changed objective, data, batching, or schedule is not a continuation.
        same = ("hidden", "batch", "lr", "decay", "decay_steps", "gamma", "min_lr_ratio", "wdl", "k",
                "weight_decay", "drop_flags", "min_ply", "block_records", "positions_per_epoch",
                "seed", "precision", "data")
        differences = [key for key in same if saved[key] != getattr(args, key)]
        for key, default in (("matched_half_corpus", False), ("buckets", 1), ("format", None if paired else 1), ("king_factorizer", False),
                             ("fake_quantize", False), ("arch", "single"), ("head_kind", None),
                             ("psqt_buckets", 0), ("ft_weight_decay", None), ("sparse_features", False),
                             ("pp3wide", False), ("t50416", False), ("loss_power", 2.0),
                             *NGP2_TRAINING_DEFAULTS):
            if saved.get(key, default) != getattr(args, key):
                differences.append(key)
        for key, default in DISAGREEMENT_DEFAULTS:
            if (key == "disagree_mode" or args.disagree_mode != "off") and saved.get(key, default) != getattr(args, key):
                differences.append(key)
        if saved.get("data_format", "ngnp") != args.data_format:
            differences.append("data_format")
        for key in ("ngnp_data", "ngnp_fraction"):
            if saved.get(key) != getattr(args, key):
                differences.append(key)
        if args.data_format == "archive" and not archive_binpack:
            for key in ("archive_holdout_modulus", "archive_split_seed"):
                if saved.get(key) != getattr(args, key):
                    differences.append(key)
            if saved.get("archive_split") != shards.split_receipt:
                differences.append("archive_split")
        if binpack:
            for key in (*BINPACK_DEFAULTS, "archive_holdout_modulus", "archive_split_seed"):
                if key in ("binpack_manifest", "binpack_post_factor"):
                    continue
                if saved.get(key, BINPACK_DEFAULTS.get(key)) != getattr(args, key):
                    differences.append(key)
            previous = nonunit_post_factors(saved.get("binpack_post_factor", []), shards.paths)
            if previous != nonunit_post_factors(args.binpack_post_factor, shards.paths):
                differences.append("binpack_post_factor")
            if saved.get("binpack_split") != shards.split_receipt:
                differences.append("binpack_split")
        if args.data_format == "ngnp" or mixer is not None:
            for key, default in (("ngnp_holdout_modulus", 0), ("ngnp_split_seed", None)):
                if saved.get(key, default) != getattr(args, key):
                    differences.append(key)
            ngnp_source = ngnp if mixer is not None else shards
            if args.ngnp_holdout_modulus and saved.get("ngnp_split") != ngnp_source.split_receipt:
                differences.append("ngnp_split")
        if args.format == 6 and saved.get("residual_source_sha256") != args.residual_source_sha256:
            differences.append("residual_source_sha256")
        if king_inputs and saved.get("king_map") != list(king_map):
            differences.append("king_map")
        if saved.get("validation_data") != args.validation_data:
            differences.append("validation_data")
        if saved.get("shard_record_counts") != record_counts:
            differences.append("shard_record_counts")
        if differences:
            raise ValueError("Resume options differ: " + ", ".join(differences))
        if checkpoint["filtered_records"] != filtered_records or checkpoint["raw_records"] != raw_records:
            raise ValueError("Resume data record counts differ")
        if saved["epochs"] != args.epochs and args.decay == "cosine":
            raise ValueError("Cosine resume requires the original total --epochs")
        if args.t50416:
            t_checkpoint.validate_resume(checkpoint, model, optimizer, args, steps_per_epoch)
        else:
            t_checkpoint.check_state(checkpoint["model"], saved)
        model.load_state_dict(checkpoint["model"])
        optimizer.load_state_dict(checkpoint["optimizer"])
        torch.set_rng_state(checkpoint["torch_rng"].cpu())
        if device.type == "cuda" and checkpoint["cuda_rng"]:
            torch.cuda.set_rng_state_all([state.cpu() for state in checkpoint["cuda_rng"]])
        first_epoch, step, history = checkpoint["epoch"], checkpoint["step"], checkpoint["history"]
        if isinstance(shards, Archive) and mixer is None and history:
            previous_exposure = history[-1].get("source_presentations_cumulative", {})
            shards.exposure_counts = [previous_exposure.get(path, 0) for path in shards.source_paths]
    config = vars(args).copy()
    del config["trace_steps"], config["audit_batches"]
    for key, default in (("matched_half_corpus", False), ("head_kind", None), ("psqt_buckets", 0), ("ft_weight_decay", None),
                         ("sparse_features", False), ("pp3wide", False), ("t50416", False), ("init_from", None),
                         ("feeder_workers", 0), ("loss_power", 2.0), *NGP2_TRAINING_DEFAULTS,
                         *DISAGREEMENT_DEFAULTS):
        if config[key] == default:
            del config[key]
    if not paired:
        del config["arch"], config["telemetry_every"]
    if mixer is None:
        del config["ngnp_data"], config["ngnp_fraction"]
    if king_map is not None:
        config["king_map"] = list(king_map)
    config["out"], config["resume"] = str(args.out), str(args.resume) if args.resume else None
    if args.init_from:
        config["init_from"] = str(args.init_from)
    config["residual_source"] = str(args.residual_source) if args.residual_source else None
    config["warm_start"] = str(args.warm_start) if args.warm_start else None
    config["record_counts"] = str(args.record_counts) if args.record_counts else None
    config["shard_record_counts"] = record_counts
    if args.data_format == "archive" and not archive_binpack:
        config["archive_split"] = shards.split_receipt
    if binpack:
        config["binpack_split"] = shards.split_receipt
        values = config.pop("binpack_post_factor")
        if values:
            # Bind relative file names to the inputs used for this checkpoint.
            factors = file_options(values, shards.paths, "--binpack-post-factor", str)
            config["binpack_post_factor"] = [f"{path}={value}" for path, value in factors.items()]
    if mixer is not None:
        config["ngnp_split"] = ngnp.split_receipt
    elif args.data_format == "ngnp" and args.ngnp_holdout_modulus:
        config["ngnp_split"] = shards.split_receipt
    args.out.mkdir(parents=True, exist_ok=True)
    (args.out / "config.json").write_text(json.dumps(config, indent=2) + "\n")
    # A crash can leave the final atomic checkpoint ahead of its history file.
    # Restore this metadata even when resume has no further epochs to execute.
    write_json(args.out / "history.json", history)

    def objective(raw, collect_telemetry, weight_metrics, epoch, step):
        features, stm, score, result, bucket = decode_gpu(
            raw, args.buckets, model.king_map, model.king_buckets, model.threat_weights is not None,
            sparse_features=args.sparse_features, pp3wide=args.pp3wide,
            t50416=getattr(model, "t50416_weights", None) is not None, trace=trace)
        sigma = None
        if args.sigma_head:
            evaluation, sigma = model(features, stm, bucket, collect_telemetry=collect_telemetry, return_sigma=True)
        else:
            evaluation = (model(features, stm, bucket, collect_telemetry=True) if collect_telemetry
                          else model(features, stm, bucket))
        if trace:
            trace.mark("head")
        q_scores = raw[:, 31] == 1 if has_q_scores else None
        return training_loss(evaluation, score, result, args, weight_metrics, epoch, step,
                             sigma=sigma, q_scores=q_scores)

    print(json.dumps({"device": str(device), "torch": torch.__version__, "raw_records": raw_records,
                      "filtered_records": filtered_records, "positions_per_epoch": positions,
                      "validation_records": validation_records,
                      "steps_per_epoch": steps_per_epoch, "config": config}), flush=True)
    model.train()
    if binpack:
        continuous_batches = resources.enter_context(closing(shards.training_batches(
            args.batch, positions, args.seed, completed_epochs=first_epoch)))
    training_shards = MatchedArchive(shards) if args.matched_half_corpus and isinstance(shards, Archive) else shards
    training_ngnp = MatchedContentShards(ngnp) if args.matched_half_corpus and ngnp is not None else ngnp
    for epoch in range(first_epoch, args.epochs):
        if device.type == "cuda":
            torch.cuda.synchronize()
        started = time.perf_counter()
        trace = None
        if args.trace_steps or args.audit_batches:
            from trainer.t50416_timing import StepTrace
            trace = StepTrace(device, args.trace_steps, args.audit_batches)
            model.step_trace = trace
        losses = torch.zeros((), device=device)
        weight_metrics = EpochWeightMetrics(device) if args.disagree_mode != "off" else None
        seen, updates = 0, 0
        warmup_positions, steady_started = 0, None
        epoch_seed = args.seed + epoch * 1000003
        if binpack:
            batches = device_batches(prefetched(islice(continuous_batches, steps_per_epoch)), device, trace=trace)
        else:
            batches = training_raw_batches(training_shards, args.batch, positions, epoch_seed, device,
                                           feeder=feeder, mixer=mixer, ngnp=training_ngnp, trace=trace)
        batch_sha = {}
        for raw in batches:
            if args.t50416 and (updates < 2 or updates >= steps_per_epoch - 2):
                batch_sha[str(updates)] = hashlib.sha256(len(raw).to_bytes(4, "little") + raw.numpy().tobytes()).hexdigest()
            raw = raw.to(device, non_blocking=True)
            if trace:
                trace.mark("H2D")
            lr = learning_rate(args, step, total_steps)
            for group in optimizer.param_groups:
                group["lr"] = lr
            optimizer.zero_grad(set_to_none=True)
            collect_telemetry = bool(args.telemetry_every and (step + 1) % args.telemetry_every == 0)
            with torch.autocast(device_type=device.type, dtype=torch.bfloat16, enabled=use_amp):
                loss = objective(raw, collect_telemetry, weight_metrics, epoch, step)
            if trace:
                trace.mark("loss")
            loss.backward()
            if trace:
                trace.mark("backward")
            if args.t50416:
                good = torch.stack([torch.isfinite(p.grad).all() for p in model.parameters() if p.grad is not None])
                model.t_bad.logical_or_(~(good.all() & torch.isfinite(loss.detach())))
                if collect_telemetry:
                    before_t = model.t50416_weights.detach().clone()
            if collect_telemetry:
                row = {"step": step + 1, "arch": args.arch, "loss": loss.item(),
                       **model.gradient_telemetry()}
            if trace:
                trace.mark("pre_step_checks")
            optimizer.step()
            if trace:
                trace.mark("step")
            model.clip_quantized()
            if trace:
                trace.mark("clip")
                trace.index += 1
            if collect_telemetry:
                if args.t50416:
                    before_t.sub_(model.t50416_weights.detach())
                    row["t_change_norm"] = before_t.norm().item()
                    row["t_change_by_source"] = model.t_norms(before_t)
                    del before_t
                print(json.dumps({"telemetry": row}, allow_nan=False), flush=True)
            losses += loss.detach() * len(raw)
            seen += len(raw)
            step, updates = step + 1, updates + 1
            if updates == 10:
                if device.type == "cuda":
                    torch.cuda.synchronize()
                steady_started = time.perf_counter()
                warmup_positions = seen
        if binpack and epoch + 1 == args.epochs:
            # Surface a stream's final status before publishing the final epoch.
            continuous_batches.close()
        if device.type == "cuda":
            torch.cuda.synchronize()
        finished = time.perf_counter()
        mean_loss = losses.item() / seen
        if not math.isfinite(mean_loss):
            raise RuntimeError("Non-finite training loss; checkpoint not written")
        row = {"epoch": epoch + 1, "step": step, "positions": seen, "updates": updates,
               "loss": mean_loss, "lr": lr, "seconds": finished - started,
               "positions_per_second": seen / (finished - started),
               "steady_positions_per_second": ((seen - warmup_positions) / (finished - steady_started)
                                               if steady_started and seen > warmup_positions else None)}
        if args.t50416:
            if model.t_bad.item():
                raise RuntimeError("Non-finite T50416 loss, gradient or preclip update")
            row.update(t_coverage=model.t_coverage(), canonical_batches=batch_sha)
        if weight_metrics is not None:
            row.update(weight_metrics.metrics(seen))
        if isinstance(shards, Archive) and mixer is None:
            row["source_presentations_cumulative"] = dict(zip(shards.source_paths, shards.exposure_counts))
        if archive_binpack:
            row["source_presentations_cumulative"] = shards.exposure_counts
        validation_start = time.perf_counter()
        export_panels = {}
        if trace:
            model.step_trace = None
        if mixer is not None:
            row["mixed_exposure"] = mixer.exposure
            row.update(mixed_validation_metrics(model, validation, ngnp_validation, args.batch,
                                                device, args.wdl, args.k, feeder=feeder,
                                                export_panels=export_panels))
        elif validation:
            row.update(validation_metrics(model, validation, args.batch, device, args.wdl, args.k,
                                          feeder=feeder, export_panels=export_panels))
        validation_seconds = time.perf_counter() - validation_start
        selection_key = "validation_loss" if validation else "loss"
        improved = not history or row[selection_key] < min(previous[selection_key] for previous in history)
        history.append(row)
        print(json.dumps(row), flush=True)
        checkpoint = {"format": "NGN-trainer-1", "model": model.state_dict(), "optimizer": optimizer.state_dict(),
                      "epoch": epoch + 1, "step": step, "history": history, "config": config,
                      "raw_records": raw_records, "filtered_records": filtered_records,
                      "torch_rng": torch.get_rng_state(),
                      "cuda_rng": torch.cuda.get_rng_state_all() if device.type == "cuda" else []}
        stems = ("latest",) if args.keep_best_only else (f"epoch-{epoch + 1:04d}",)
        save_start = time.perf_counter()
        if args.keep_best_only and improved:
            # V4 resume skips every epoch committed to latest. Legacy files publish latest first.
            stems = ("best", "latest") if args.t50416 else ("latest", "best")
        for stem in stems:
            save_checkpoint(args.out, stem, checkpoint, model, args.format, export_panels)
        write_json(args.out / "history.json", history)
        if trace:
            trace.flush(args.out / "timing.jsonl", epoch + 1, validation_seconds, time.perf_counter() - save_start)


if __name__ == "__main__":
    main()

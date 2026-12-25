"""Audit uniformly sampled local ChessBoard archives without training."""

import argparse
from hashlib import sha256
import json
import os
from pathlib import Path
import sys

import numpy as np

from trainer.archive import ARCHIVE_DTYPE, canonical_records, piece_counts


# Start of each signed score bin after the first. The tail excludes +/-2000.
SCORE_EDGES = [-2000, -1200, -800, -400, -100, 0, 1, 101, 401, 801, 1201, 2001]
SCORE_BANDS = [
    "<-2000", "-2000..-1201", "-1200..-801", "-800..-401", "-400..-101",
    "-100..-1", "0", "1..100", "101..400", "401..800", "801..1200",
    "1201..2000", ">2000",
]
QUANTILES = (0, 1, 5, 25, 50, 75, 95, 99, 99.9, 100)
PHASE_WEIGHTS = (0, 2, 2, 3, 5)  # Match engine/evaluation_core.go.
MATERIAL_WEIGHTS = (1, 3, 3, 5, 9)
BOARD_DTYPE = np.dtype("V24")  # Canonical occupancy and occupied piece nibbles.
NIBBLE_LOW_BITS = np.uint64(0x1111111111111111)


def sample_blocks(source, indexes, block_records):
    """Read forward in larger blocks to avoid random I/O on the input disk."""
    offset = 0
    while offset < len(indexes):
        start = int(indexes[offset]) // block_records * block_records
        end = indexes.searchsorted(start + block_records)
        source.seek(start * ARCHIVE_DTYPE.itemsize)
        block = np.fromfile(source, dtype=ARCHIVE_DTYPE, count=int(indexes[end - 1]) - start + 1)
        yield block[indexes[offset:end] - start]
        offset = end


def material_columns(records):
    # Count codes in the canonical packed words, four bits per piece. The
    # all-zero padding shares the white pawn code; infer it from occupancy.
    words = records["pieces"].copy().view("<u8").reshape(-1, 2)
    occupancy_count = piece_counts(records["occupancy"]).astype(np.int16)
    counts = np.empty((len(records), 2, 5), dtype=np.int16)
    for color in range(2):
        for piece in range(5):
            code = color * 6 + piece
            if code == 0:
                continue
            differing = words ^ (np.uint64(code) * NIBBLE_LOW_BITS)
            differing |= differing >> np.uint64(2)
            matching = ~(differing | (differing >> np.uint64(1))) & NIBBLE_LOW_BITS
            counts[:, color, piece] = piece_counts(matching).sum(axis=1)
    counts[:, 0, 0] = occupancy_count - 2 - counts[:, 0, 1:].sum(axis=1) - counts[:, 1].sum(axis=1)
    total_counts = counts.sum(axis=1)
    phase = total_counts @ PHASE_WEIGHTS
    material = counts @ MATERIAL_WEIGHTS
    return counts, (occupancy_count, phase, material.sum(axis=1), material[:, 0] - material[:, 1])


def quantiles(histogram, minimum=0):
    ranks = np.floor((histogram.sum() - 1) * np.array(QUANTILES) / 100).astype(np.int64)
    values = np.searchsorted(histogram.cumsum(), ranks, side="right") + minimum
    return {str(q): int(value) for q, value in zip(QUANTILES, values)}


def distribution(histogram, minimum=0):
    return {
        "quantiles": quantiles(histogram, minimum),
        "histogram": {str(i + minimum): int(n) for i, n in enumerate(histogram) if n},
    }


def score_summary(scores, k):
    values = np.arange(-32768, 32768)
    counts = scores.sum(axis=1)
    abs_counts = np.bincount(np.abs(values), weights=counts).astype(np.int64)
    bands = np.searchsorted(SCORE_EDGES, values, side="right")
    low_probability = 1 / (1 + np.exp(np.minimum(np.abs(values) / k, 700)))
    probability = np.where(values < 0, low_probability, 1 - low_probability)
    result_points = scores[:, 1] + 2 * scores[:, 2]
    band_summary = {}
    for i, label in enumerate(SCORE_BANDS):
        included = bands == i
        outcomes = scores[included].sum(axis=0)
        n = outcomes.sum()
        band_summary[label] = {
            "loss_draw_win": outcomes.tolist(),
            "mean_score_probability": round(float(counts[included] @ probability[included] / n), 8) if n else None,
            "mean_result_points": round(float(result_points[included].sum() / (2 * n)), 8) if n else None,
        }
    mean = counts @ values / counts.sum()
    variance = counts @ (values ** 2) / counts.sum() - mean ** 2
    return {
        "mean": round(float(mean), 8),
        "stddev": round(float(np.sqrt(variance)), 8),
        "quantiles": quantiles(counts, -32768),
        "absolute_quantiles": quantiles(abs_counts),
        "by_signed_score_band": band_summary,
        "loss_draw_win": scores.sum(axis=0).tolist(),
        "abs_score_above_2000": int(counts[np.abs(values) > 2000].sum()),
        "opposite_sign_decisive": int(scores[values > 0, 0].sum() + scores[values < 0, 2].sum()),
        "opposite_sign_decisive_abs_above_2000": int(scores[values > 2000, 0].sum() + scores[values < -2000, 2].sum()),
        "zero_score_decisive": int(scores[values == 0, :][:, [0, 2]].sum()),
        "draw_abs_at_least_k": int(scores[np.abs(values) >= k, 1].sum()),
    }


def board_runs(keys):
    """Group exact board bytes; labels and archive padding are excluded."""
    keys.sort()
    starts = np.r_[0, np.flatnonzero(keys[1:] != keys[:-1]) + 1]
    counts = np.diff(starts, append=len(keys))
    repeated = counts > 1
    return keys[starts], counts, {
        "distinct_boards": len(starts),
        "extra_rows": len(keys) - len(starts),
        "repeated_boards": int(repeated.sum()),
        "rows_on_repeated_boards": int(counts[repeated].sum()),
        "max_multiplicity": int(counts.max()),
    }


def shared_boards(first, second):
    first_keys, first_counts = first
    second_keys, second_counts = second
    indexes = second_keys.searchsorted(first_keys)
    valid = np.flatnonzero(indexes < len(second_keys))
    matches = valid[first_keys[valid] == second_keys[indexes[valid]]]
    return {
        "shared_distinct_boards": len(matches),
        "rows_by_source": [int(first_counts[matches].sum()), int(second_counts[indexes[matches]].sum())],
    }


def audit(path, sample_size, seed, stream, block_records, k):
    with path.open("rb") as source:
        initial_stat = os.fstat(source.fileno())
        count, trailing = divmod(initial_stat.st_size, ARCHIVE_DTYPE.itemsize)
        if trailing or count < sample_size:
            raise ValueError(f"{path}: need {sample_size} complete archive records, found {count} (+{trailing} bytes)")
        rng = np.random.Generator(np.random.PCG64(np.random.SeedSequence([seed, stream])))
        indexes = rng.choice(count, size=sample_size, replace=False, shuffle=False)
        indexes.sort()
        sample_hash = sha256()
        keys = np.empty(sample_size, dtype=BOARD_DTYPE)
        scores = np.zeros((65536, 3), dtype=np.int64)
        total_pieces, phase, total_material, material_delta = histograms = [
            np.zeros(size, dtype=np.int64) for size in (33, 151, 271, 541)
        ]
        piece_totals = np.zeros((2, 5), dtype=np.int64)
        offset = 0
        for rows in sample_blocks(source, indexes, block_records):
            sample_hash.update(rows)
            records = canonical_records(rows)
            end = offset + len(records)
            keys[offset:end] = records.view(np.uint8).reshape(-1, 32)[:, :24].copy().view(BOARD_DTYPE).ravel()
            offset = end
            score_result = (records["score"].astype(np.int32) + 32768) * 3 + records["result"]
            scores += np.bincount(score_result, minlength=scores.size).reshape(scores.shape)
            counts, columns = material_columns(records)
            piece_totals += counts.sum(axis=0)
            for hist, values, shift in zip(histograms, columns, (0, 0, 0, 270)):
                hist += np.bincount(values + shift, minlength=len(hist))
        final_stat = os.fstat(source.fileno())
        if (initial_stat.st_size, initial_stat.st_mtime_ns, initial_stat.st_ctime_ns) != (
                final_stat.st_size, final_stat.st_mtime_ns, final_stat.st_ctime_ns):
            raise ValueError(f"{path}: changed while sampling")
    if offset != sample_size:
        raise ValueError(f"{path}: sampled {offset} of {sample_size} records")
    unique, multiplicities, duplicates = board_runs(keys)
    return {
        "source": path.name,
        "records": count,
        "sample_records": sample_size,
        "sample_order": "ascending zero-based record index",
        "index_sha256_le_i64": sha256(indexes.astype("<i8", copy=False)).hexdigest(),
        "sample_raw_sha256": sample_hash.hexdigest(),
        "score": score_summary(scores, k),
        "board": {
            "duplicates": duplicates,
            "total_pieces_with_kings": distribution(total_pieces),
            "phase": distribution(phase),
            "total_material_pawn_units": distribution(total_material),
            "stm_minus_opponent_material_pawn_units": distribution(material_delta, -270),
            "piece_totals_pnbrq_by_stm_then_opponent": piece_totals.tolist(),
        },
    }, (unique, multiplicities)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archives", nargs=2, type=Path, help="Two local archives, in sampling stream order")
    parser.add_argument("--seed", type=int, default=20261124)
    parser.add_argument("--sample-size", type=int, default=10_000_000)
    parser.add_argument("--block-records", type=int, default=1_048_576)
    parser.add_argument("--k", type=float, default=400, help="Trainer sigmoid denominator for calibration")
    args = parser.parse_args()
    if args.sample_size < 1 or args.block_records < 1 or args.seed < 0 or args.k < 1 or not np.isfinite(args.k):
        parser.error("require positive sample size, block size and finite k >= 1, and a nonnegative seed")
    if args.archives[0].samefile(args.archives[1]):
        parser.error("expected two distinct archives")
    report = {
        "seed": args.seed,
        "sample_algorithm": "PCG64 SeedSequence([seed, source ordinal]); NumPy choice without replacement, shuffle=False",
        "k": args.k,
        "archives": [],
    }
    boards = []
    for stream, path in enumerate(args.archives):
        print(f"Sampling {path}", file=sys.stderr, flush=True)
        summary, board = audit(path, args.sample_size, args.seed, stream, args.block_records, args.k)
        print(f"Sampled {summary['sample_records']} records from {path.name}", file=sys.stderr, flush=True)
        report["archives"].append(summary)
        boards.append(board)
    report["cross_archive_duplicate_boards"] = shared_boards(*boards)
    print(json.dumps(report, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()

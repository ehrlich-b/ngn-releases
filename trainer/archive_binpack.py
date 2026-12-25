"""Count-weighted training on archives and frozen prefixes of new binpacks."""

from contextlib import ExitStack, closing
import glob
from pathlib import Path

import numpy as np

from trainer.archive import ARCHIVE_DTYPE, HASH_VERSION, board_hash, canonical_records
from trainer.binpack_stream import Binpack, BinpackValidation, file_options, source_receipt, validation_prefix
from trainer.matched_corpus import matched_half_mask


class ArchiveFile:
    """Read bounded blocks using the same partition and conversion as Archive."""

    def __init__(self, path, args):
        self.path = path
        self.receipt = source_receipt(path)
        self.count, tail = divmod(self.receipt["bytes"], ARCHIVE_DTYPE.itemsize)
        if not self.count or tail:
            raise ValueError(f"{path}: expected a nonempty 32-byte record archive")
        self.receipt["records"] = self.count
        self.block_size = args.block_records
        self.seed = args.archive_split_seed
        self.matched_half = getattr(args, "matched_half_corpus", False)
        self.mask = np.uint64(args.archive_holdout_modulus - 1)

    def raw_blocks(self, order):
        with open(self.path, "rb") as stream:
            for start in order:
                size = min(self.block_size, self.count - start)
                stream.seek(start * ARCHIVE_DTYPE.itemsize)
                rows = np.fromfile(stream, dtype=ARCHIVE_DTYPE, count=size)
                if len(rows) != size:
                    raise ValueError(f"{self.path}: archive ended before its recorded size")
                yield rows

    def holdout_mask(self, rows):
        return (board_hash(rows, self.seed) & self.mask) == 0

    def validation(self, seed, scan, cap):
        return validation_prefix(self.raw_blocks(range(0, self.count, self.block_size)),
                                 self.holdout_mask, scan, cap)

    def training_rows(self, seed, *, repeat):
        rng = np.random.default_rng(seed)
        while True:
            starts = np.arange(0, self.count, self.block_size)
            rng.shuffle(starts)
            seen = 0
            with closing(self.raw_blocks(starts)) as blocks:
                for rows in blocks:
                    train = rows[~self.holdout_mask(rows)]
                    if self.matched_half:
                        train = train[matched_half_mask(train)]
                    if len(train):
                        seen += len(train)
                        rng.shuffle(train)
                        yield train
            if not seen and (repeat or self.matched_half):
                raise ValueError(f"{self.path}: archive has no training records")
            if not repeat:
                return


def quotas(total, weights):
    """Apportion a cumulative number of draws; each source is monotonic."""
    remaining = sum(weights)
    for weight in weights:
        take = total * weight // remaining
        yield take
        total -= take
        remaining -= weight


class ArchiveBinpack:
    def __init__(self, args):
        paths = sorted({str(Path(p).resolve()) for pattern in args.data for p in glob.glob(pattern)})
        if not paths or any(not path.endswith(".bf") for path in paths):
            raise ValueError("Mixed binpack training requires .bf archives in --data")
        new = [str(Path(path).resolve()) for path in args.binpack_new]
        if len(set(new)) != len(new) or not new:
            raise ValueError("Declare each new binpack once with --binpack-new")
        prefixes = file_options(args.binpack_prefix, new, "--binpack-prefix", int)
        if set(new) != prefixes.keys() or any(not 0 < n < 1 << 64 for n in prefixes.values()):
            raise ValueError("Every new binpack requires a positive --binpack-prefix FILE=RECORDS")
        january = [str(Path(path).resolve()) for path in args.binpack_january]
        if len(set(january)) != len(january) or not set(january) <= prefixes.keys():
            raise ValueError("--binpack-january requires a unique new binpack with a prefix")
        scales = file_options(args.binpack_scale, new, "--binpack-scale", float)
        factors = file_options(args.binpack_post_factor, new, "--binpack-post-factor", float)
        archives = [ArchiveFile(path, args) for path in paths]
        binpacks = [
            Binpack([path], args.binpack_command, args.binpack_keep, args.binpack_shuffle_records,
                    args.binpack_workers, [f"{path}={scales[path]}"] if path in scales else [],
                    [], [path], None, args.archive_split_seed, args.archive_holdout_modulus,
                    args.block_records, prefix=prefixes[path], january_q=path in january,
                    post_factors=[f"{path}={factors[path]}"] if path in factors else [],
                    matched_half=getattr(args, "matched_half_corpus", False))
            for path in sorted(new)
        ]
        self.sources = archives + binpacks
        self.q_sources = [False] * len(archives) + [binpack.january_q for binpack in binpacks]
        self.has_q_scores = any(self.q_sources)
        self.paths = paths + sorted(new)
        self.weights = [archive.count for archive in archives] + [prefixes[path] for path in sorted(new)]
        self.raw_count = sum(self.weights)
        self.split_receipt = {
            "hash": HASH_VERSION, "seed": args.archive_split_seed, "modulus": args.archive_holdout_modulus,
            "archives": [archive.receipt for archive in archives],
            "binpacks": [binpack.split_receipt["sources"][0] for binpack in binpacks],
            "sampling_weights": dict(zip(self.paths, self.weights)),
        }
        self.exposure_counts = dict.fromkeys(self.paths, 0)

    def validation(self, seed, scan, cap):
        parts = []
        for source, size, limit in zip(self.sources, quotas(scan, self.weights), quotas(cap, self.weights)):
            if size and limit:
                holdout = source.validation(seed, size, limit)
                if holdout is not None:
                    parts.append(holdout.records)
        return BinpackValidation(np.concatenate(parts), has_q_scores=self.has_q_scores) if parts else None

    def training_batches(self, batch, positions, seed, *, completed_epochs=0):
        """Continue the same stream across epochs and replay it on resume."""
        if batch < 1 or positions < 1:
            raise ValueError("Positive batch and epoch sizes are required")
        rng = np.random.default_rng(seed)
        counts = [0] * len(self.sources)
        total = 0
        with ExitStack() as resources:
            streams = [resources.enter_context(closing(source.training_rows(seed + index, repeat=True)))
                       for index, source in enumerate(self.sources)]
            pending = [np.empty(0, dtype=ARCHIVE_DTYPE) for _ in self.sources]
            epoch = 0
            while True:
                for offset in range(0, positions, batch):
                    size = min(batch, positions - offset)
                    total += size
                    targets = list(quotas(total, self.weights))
                    parts = ([], [])
                    for index, wanted in enumerate(targets):
                        take = wanted - counts[index]
                        while take:
                            if not len(pending[index]):
                                pending[index] = next(streams[index])
                            admitted = min(take, len(pending[index]))
                            if epoch >= completed_epochs:
                                parts[self.q_sources[index]].append(pending[index][:admitted])
                            pending[index] = pending[index][admitted:]
                            take -= admitted
                    counts = targets
                    order = rng.permutation(size)
                    if epoch >= completed_epochs:
                        canonical = [canonical_records(np.concatenate(group), q_scores)
                                     for q_scores, group in enumerate(parts) if group]
                        rows = canonical[0] if len(canonical) == 1 else np.concatenate(canonical)
                        self.exposure_counts = dict(zip(self.paths, counts))
                        yield rows[order].view(np.uint8).reshape(-1, 32)
                epoch += 1

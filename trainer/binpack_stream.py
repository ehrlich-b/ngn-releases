"""Stream converted BINP records into the trainer's archive batch layout."""

from contextlib import ExitStack, closing
import glob
import hashlib
import json
import math
import os
from pathlib import Path
import signal
import subprocess

import numpy as np

from trainer.archive import ARCHIVE_DTYPE, HASH_VERSION, board_hash, canonical_records
from trainer.matched_corpus import matched_half_mask


def file_options(values, paths, name, parse):
    result = {}
    for value in values:
        path, separator, raw = value.rpartition("=")
        if not separator or not path:
            raise ValueError(f"{name} requires FILE=VALUE")
        path = str(Path(path).resolve())
        if path not in paths or path in result:
            raise ValueError(f"{name}: unknown or repeated input {path}")
        result[path] = parse(raw)
    return result


def source_receipt(path):
    stat = Path(path).stat()
    return {"path": path, "bytes": stat.st_size, "modified_ns": stat.st_mtime_ns}


def require_validated_binpacks(paths, manifest):
    """Check the exact on-disk bytes before opening any training stream."""
    if not paths:
        return
    if not manifest:
        raise ValueError(f"{paths[0]}: new binpacks require --binpack-manifest")
    valid = set()
    with open(manifest, encoding="utf-8") as rows:
        for line_number, line in enumerate(rows, 1):
            try:
                entry = json.loads(line)
                digest = entry["sha256"]
                decoded, skipped = entry["decoded"], entry["value_none_skipped"]
                maximum, accepted = entry["max_abs_raw"], entry["valid"]
                if (not isinstance(digest, str) or type(accepted) is not bool
                        or any(type(value) is not int for value in (decoded, skipped, maximum))):
                    raise ValueError("invalid entry fields")
                if accepted:
                    if (len(digest) != 64 or any(ch not in "0123456789abcdef" for ch in digest)
                            or not 0 <= skipped <= decoded or decoded == 0 or not 0 <= maximum <= 26624):
                        raise ValueError("invalid validated entry")
                    valid.add(digest)
            except (KeyError, TypeError, ValueError) as err:
                raise ValueError(f"{manifest}:{line_number}: {err}") from err
    for path in paths:
        if not Path(path).is_file():
            raise ValueError(f"{path}: new binpack must be a regular file")
        with open(path, "rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        if digest not in valid:
            raise ValueError(f"{path}: SHA-256 {digest} has no valid entry in {manifest}")


class Binpack:
    def __init__(self, patterns, binary, keep, shuffle_records, workers, scales,
                 legacy, new, conflicts, split_seed, modulus, block_records, *, prefix=0, january_q=False,
                 matched_half=False, post_factors=()):
        if not 0 < keep <= 1 or shuffle_records < 0 or not 1 <= workers <= 64 or block_records < 1:
            raise ValueError("Invalid binpack keep probability, shuffle size, workers or block size")
        if not 2 <= modulus <= 1 << 64 or modulus & (modulus - 1):
            raise ValueError("Binpack holdout modulus must be a power of two in [2, 2**64]")
        paths = sorted({str(Path(p).resolve()) for pattern in patterns for p in glob.glob(pattern)})
        if not paths or any(not p.endswith((".binpack", ".binpack.zst")) or not Path(p).is_file()
                            for p in paths):
            raise ValueError("--data must match .binpack or .binpack.zst files")
        scales = file_options(scales, paths, "--binpack-scale", float)
        if any(not math.isfinite(scale) or scale <= 0 for scale in scales.values()):
            raise ValueError("Binpack scales must be finite and positive")
        factors = file_options(post_factors, paths, "--binpack-post-factor", float)
        if any(not math.isfinite(factor) or factor <= 0 for factor in factors.values()):
            raise ValueError("--binpack-post-factor must be finite and positive")
        if january_q and factors:
            raise ValueError("--binpack-post-factor cannot be used with January Q targets")
        identities = file_options(legacy, paths, "--binpack-legacy", str.lower)
        new_paths = set()
        for path in new:
            path = str(Path(path).resolve())
            if path not in paths:
                raise ValueError(f"--binpack-new: unknown input {path}")
            if path in new_paths or path in identities:
                raise ValueError(f"Binpack input declared more than once: {path}")
            new_paths.add(path)
        for path in paths:
            if path not in identities and path not in new_paths:
                raise ValueError(f"Binpack input is undeclared: {path}; use --binpack-legacy or --binpack-new")
        for path, identity in identities.items():
            if len(identity) != 64 or any(c not in "0123456789abcdef" for c in identity):
                raise ValueError(f"--binpack-legacy: source SHA-256 for {path} must contain 64 hex digits")
        if identities and not conflicts:
            raise ValueError(f"Legacy binpack input {next(iter(identities))} requires --binpack-conflicts")
        if conflicts and not identities:
            raise ValueError("--binpack-conflicts requires a legacy binpack input")
        if conflicts:
            conflicts = str(Path(conflicts).resolve())
            if not Path(conflicts).is_file():
                raise ValueError(f"--binpack-conflicts: missing ledger {conflicts}")
        if january_q and (not prefix or scales):
            raise ValueError("January Q targets require a new binpack prefix without raw score scaling")
        self.january_q = january_q
        self.matched_half = matched_half
        self.has_new = bool(new_paths)
        self.mixed = self.has_new and bool(identities)
        self.options = [binary, "--keep", str(keep), "--shuffle-records", str(shuffle_records),
                        "--workers", str(workers)]
        if prefix:
            if prefix < 0 or len(paths) != 1 or not self.has_new or keep != 1:
                raise ValueError("Binpack prefix requires one new file and keep probability 1")
            self.options.extend(("--eligible-prefix", str(prefix)))
        if january_q:
            self.options.append("--january-q")
        if self.mixed:
            self.options.append("--tag-new-sources")
        if conflicts:
            self.options.extend(("--conflicts", conflicts))
        for name, values in (("--scale", scales), ("--post-factor", factors), ("--source-sha256", identities)):
            for path, value in values.items():
                self.options.extend((name, f"{path}={value}"))
        self.paths, self.block_records = paths, block_records
        self.split_seed, self.mask = split_seed, np.uint64(modulus - 1)
        self.split_receipt = {"hash": HASH_VERSION, "seed": split_seed, "modulus": modulus,
                              "sources": [dict(source_receipt(path), scale=scales.get(path, 1.0),
                                               mode="new" if path in new_paths else "legacy",
                                               legacy_source_sha256=identities.get(path)) for path in paths],
                              "conflicts": source_receipt(conflicts) if conflicts else None}

        if prefix:
            self.split_receipt["sources"][0]["eligible_prefix"] = prefix
        if january_q:
            self.split_receipt["sources"][0]["score_encoding"] = "january-q"

    def raw_batches(self, seed, limit=0, *, tag_sources=False):
        # Go's flag is int64. Match archive's unsigned masking for arbitrary seeds.
        seed = (seed + (1 << 63)) % (1 << 64) - (1 << 63)
        tags = ["--tag-source-index"] if tag_sources else []
        command = [*self.options, *tags, "--seed", str(seed), "--limit", str(limit), "--", *self.paths]
        with subprocess.Popen(command, stdout=subprocess.PIPE, start_new_session=True) as process:
            try:
                while data := process.stdout.read(self.block_records * ARCHIVE_DTYPE.itemsize):
                    if len(data) % ARCHIVE_DTYPE.itemsize:
                        raise ValueError("Binpack streamer returned a partial archive record")
                    yield np.frombuffer(data, dtype=ARCHIVE_DTYPE)
            finally:
                # Always check the exit status, including if the child exited
                # before we closed a partially consumed stream.
                process.stdout.close()
                try:
                    rc = process.wait(timeout=30)
                except subprocess.TimeoutExpired:
                    try:
                        os.killpg(process.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                    process.wait()
                    raise
                if rc:
                    raise subprocess.CalledProcessError(rc, command)

    def holdout_mask(self, records):
        if not self.has_new:
            return np.zeros(len(records), dtype=bool)
        if not self.mixed:
            return (board_hash(records, self.split_seed) & self.mask) == 0
        new = records["reserved"][:, 0] == 1
        new[new] = (board_hash(records[new], self.split_seed) & self.mask) == 0
        return new

    def validation(self, seed, scan_records, max_records):
        """Keep a fixed, bounded prefix sample of the content holdout."""
        if max_records < 1:
            raise ValueError("--binpack-validation-records must be positive")
        if not self.has_new:
            return None
        return validation_prefix(self.raw_batches(seed), self.holdout_mask, scan_records, max_records,
                                 q_scores=self.january_q)

    def _matched_source_rows(self, source, seed, limit, *, repeat):
        """Read a source's admitted stream in the original sampler order."""
        cycle = 0
        while True:
            seen = False
            with closing(self.raw_batches(seed + cycle, limit, tag_sources=True)) as stream:
                for rows in stream:
                    rows = rows[(self._source_indexes(rows) == source) & ~self.holdout_mask(rows)]
                    rows = rows[matched_half_mask(rows)]
                    if len(rows):
                        seen = True
                        yield rows
            if not seen:
                raise ValueError(f"{self.paths[source - 1]}: binpack pass contained no matched-half training records")
            if not repeat:
                return
            cycle += 1

    def _source_indexes(self, rows):
        tags = rows["reserved"]
        indexes = tags[:, 1].astype(np.uint16) | (tags[:, 2].astype(np.uint16) << 8)
        if np.any((indexes == 0) | (indexes > len(self.paths))):
            raise ValueError("Binpack streamer returned an invalid source index")
        return indexes

    def _matched_multi_rows(self, seed, limit, *, repeat):
        # Reuse the original multiplexed stream as the per-file draw schedule.
        # Independent replays prevent a slow or skewed source from forcing
        # unbounded buffering of the other files.
        with ExitStack() as resources:
            sources, pending = {}, {}
            cycle = 0
            while True:
                seen = False
                with closing(self.raw_batches(seed + cycle, limit, tag_sources=True)) as schedule:
                    for rows in schedule:
                        train = rows[~self.holdout_mask(rows)]
                        if not len(train):
                            continue
                        seen = True
                        indexes = self._source_indexes(train)
                        for source in np.unique(indexes):
                            if source not in sources:
                                sources[source] = resources.enter_context(closing(
                                    self._matched_source_rows(source, seed + cycle, limit, repeat=True)))
                                pending[source] = np.empty(0, dtype=ARCHIVE_DTYPE)
                            slots = np.flatnonzero(indexes == source)
                            while len(slots):
                                if not len(pending[source]):
                                    pending[source] = next(sources[source])
                                take = min(len(slots), len(pending[source]))
                                train[slots[:take]] = pending[source][:take]
                                slots = slots[take:]
                                pending[source] = pending[source][take:]
                        train["reserved"] = 0
                        yield train
                if not seen:
                    raise ValueError(f"{self.paths[0]}: binpack pass contained no training records")
                if not repeat:
                    return
                cycle += 1

    def training_rows(self, seed, *, repeat, limit=0):
        if self.matched_half and len(self.paths) > 1:
            yield from self._matched_multi_rows(seed, limit, repeat=repeat)
            return
        cycle = 0
        while True:
            seen = 0
            with closing(self.raw_batches(seed + cycle, limit)) as stream:
                for rows in stream:
                    train = rows[~self.holdout_mask(rows)] if self.has_new else rows
                    if self.mixed:
                        train["reserved"][:, 0] = 0
                    if self.matched_half:
                        train = train[matched_half_mask(train)]
                    if len(train):
                        seen += len(train)
                        yield train
            if not seen and (repeat or self.matched_half):
                raise ValueError(f"{self.paths[0]}: binpack pass contained no training records")
            if not repeat:
                return
            cycle += 1

    def training_batches(self, batch, positions, seed, *, completed_epochs=0):
        """Continue through input across epochs and reblock at each boundary."""
        with closing(self.training_rows(seed, repeat=True)) as stream:
            rows = next(stream)
            # Replay the deterministic prefix on resume without materializing batches.
            skip = completed_epochs * positions
            while skip >= len(rows):
                skip -= len(rows)
                rows = next(stream)
            rows = rows[skip:]
            remaining = positions
            while True:
                needed = min(remaining, batch)
                pieces = []
                while needed:
                    if not len(rows):
                        rows = next(stream)
                    take = min(needed, len(rows))
                    pieces.append(rows[:take])
                    rows = rows[take:]
                    needed -= take
                selected = pieces[0] if len(pieces) == 1 else np.concatenate(pieces)
                remaining -= len(selected)
                if not remaining:
                    remaining = positions
                yield canonical_records(selected, self.january_q).view(np.uint8).reshape(-1, 32)


def validation_prefix(blocks, holdout_mask, scan, cap, *, q_scores=False):
    parts = []
    with closing(blocks):
        for rows in blocks:
            rows = rows[:scan]
            selected = rows[holdout_mask(rows)][:cap]
            if len(selected):
                parts.append(canonical_records(selected, q_scores))
            scan -= len(rows)
            cap -= len(selected)
            if not scan or not cap:
                break
    return BinpackValidation(np.concatenate(parts), has_q_scores=q_scores) if parts else None


class BinpackValidation:
    def __init__(self, records, *, has_q_scores=False):
        self.records = records
        self.has_q_scores = has_q_scores
        self.count = len(records)

    def batches(self, batch_size, seed, shuffle=False):
        for start in range(0, self.count, batch_size):
            yield self.records[start:start + batch_size].view(np.uint8).reshape(-1, 32)

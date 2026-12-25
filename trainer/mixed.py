"""Deterministic fixed-quota archive and NGNP training batches."""

from fractions import Fraction

import numpy as np


def _ngnp_quota(size, fraction):
    """Round half up, including for the final short batch."""
    return int(size * fraction + Fraction(1, 2))


class _SourceRows:
    """Fill batches across independently shuffled source-pass boundaries."""

    def __init__(self, source, batch_size, rng, feeder):
        self.batches = self.cycle(source, batch_size, rng, feeder)
        self.pending = np.empty((0, 32), dtype=np.uint8)

    @staticmethod
    def cycle(source, batch_size, rng, feeder):
        while True:
            seed = int(rng.integers(0, 1 << 63))
            if feeder is None:
                yield from source.batches(batch_size, seed)
            else:
                yield from source.batches(batch_size, seed, feeder=feeder)

    def fill(self, destination):
        while len(destination):
            if not len(self.pending):
                self.pending = next(self.batches)
            take = min(len(destination), len(self.pending))
            destination[:take] = self.pending[:take]
            destination = destination[take:]
            self.pending = self.pending[take:]


class MixedBatches:
    def __init__(self, batch_size, fraction):
        self.batch_size, self.fraction = batch_size, fraction
        self.ngnp_full = _ngnp_quota(batch_size, fraction)
        if not 0 < self.ngnp_full < batch_size:
            raise ValueError("Mixed training needs rows from both sources in a full batch")
        self.exposure = None

    def batches(self, archive, ngnp, positions, seed, *, feeder=None):
        batch_size, ngnp_full = self.batch_size, self.ngnp_full
        order_seed, archive_seed, ngnp_seed = np.random.SeedSequence(seed).spawn(3)
        order = np.random.default_rng(order_seed)
        archive_rows = _SourceRows(archive, batch_size - ngnp_full, np.random.default_rng(archive_seed), feeder)
        ngnp_rows = _SourceRows(ngnp, ngnp_full, np.random.default_rng(ngnp_seed), feeder)
        archive_seen, ngnp_seen = 0, 0
        for start in range(0, positions, batch_size):
            size = min(batch_size, positions - start)
            ngnp_size = ngnp_full if size == batch_size else _ngnp_quota(size, self.fraction)
            archive_size = size - ngnp_size
            raw = np.empty((size, 32), dtype=np.uint8)
            archive_rows.fill(raw[:archive_size])
            ngnp_rows.fill(raw[archive_size:])
            archive_seen += archive_size
            ngnp_seen += ngnp_size
            yield raw[order.permutation(size)]
        self.exposure = {
            "archive_positions": archive_seen,
            "ngnp_positions": ngnp_seen,
            "ngnp_fraction": ngnp_seen / positions,
            "ngnp_training_records": ngnp.count,
            "ngnp_distinct_training_rows": ngnp.distinct_training_inputs,
            "ngnp_presentations_per_record": ngnp_seen / ngnp.count,
            "ngnp_presentations_per_distinct_input": ngnp_seen / ngnp.distinct_training_inputs,
            "ngnp_exhaustion": "reshuffle",
            # Finishing a pass exactly at epoch end does not start a new one.
            "ngnp_restarts": (ngnp_seen - 1) // ngnp.count if ngnp_seen else 0,
            "archive_restarts": (archive_seen - 1) // archive.count if archive_seen else 0,
        }

"""Training-only selection of a fixed half of each occupied-board corpus."""


import numpy as np

from trainer.archive import board_hash, canonical_records


# A fixed domain independent of the holdout and training seeds. Changing a
# run's shuffle seed must never change which boards belong to the half pool.
MATCHED_HALF_SEED = 0x6E676E2D68616C66


def matched_half_mask(rows):
    return (board_hash(rows, MATCHED_HALF_SEED) & np.uint64(1)) != 0


class MatchedArchive:
    """Preserve Archive's batch shapes and per-file draw schedule.

    The original schedule needs only the existing holdout index, not decoded
    rows. Each source independently supplies draws from its admitted rows in
    shuffled block order, cycling if necessary.
    """

    def __init__(self, archive):
        self.archive = archive
        self.count = archive.count
        self.source_blocks = [[] for _ in archive.maps]
        for block_id, (source, _, _) in enumerate(archive.blocks):
            self.source_blocks[source].append(block_id)

    def _source_rows(self, block_ids, seed, shuffle):
        archive = self.archive
        rng = np.random.default_rng(seed)
        while True:
            seen = False
            order = rng.permutation(block_ids) if shuffle else block_ids
            for block_id in order:
                source, start, end = archive.blocks[block_id]
                rows = archive.maps[source][start:end]
                keep = np.ones(len(rows), dtype=bool)
                keep[archive.heldout[block_id]] = False
                train = rows[keep]
                train = train[matched_half_mask(train)]
                if len(train):
                    seen = True
                    if shuffle:
                        rng.shuffle(train)
                    yield canonical_records(train, archive.q_scores[source]).view(np.uint8).reshape(-1, 32)
            if not seen:
                path = archive.source_paths[archive.blocks[block_ids[0]][0]]
                raise ValueError(f"{path}: archive has no matched-half training records")

    def batches(self, batch_size, seed, shuffle=True, *, feeder=None):
        archive = self.archive
        order = np.random.default_rng(seed).permutation(len(archive.blocks)) if shuffle else range(len(archive.blocks))
        streams = [self._source_rows(blocks, seed + index, shuffle)
                   for index, blocks in enumerate(self.source_blocks)]
        pending = [np.empty((0, 32), dtype=np.uint8) for _ in streams]
        parts, spans, size = [], [], 0
        for block_id in order:
            source, start, end = archive.blocks[block_id]
            remaining = end - start - len(archive.heldout[block_id])
            while remaining:
                if not len(pending[source]):
                    pending[source] = next(streams[source])
                take = min(remaining, len(pending[source]), batch_size - size)
                parts.append(pending[source][:take])
                pending[source] = pending[source][take:]
                spans.append((source, take))
                size += take
                remaining -= take
                if size == batch_size:
                    archive.batch_source_spans = spans
                    yield np.concatenate(parts)
                    parts, spans, size = [], [], 0
        if size:
            archive.batch_source_spans = spans
            yield np.concatenate(parts)

    def record_exposure(self, take):
        self.archive.record_exposure(take)

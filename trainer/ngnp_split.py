"""Optional board-disjoint holdout for NGN-owned self-play shards."""

import copy
from functools import partial
from pathlib import Path

import numpy as np

from trainer.archive import ARCHIVE_DTYPE, HASH_VERSION, board_hash
from trainer.matched_corpus import MATCHED_HALF_SEED
from trainer.ngnp import RECORD_DTYPE, Shards, _BYTE_COUNTS


_FILE_MIRROR = np.asarray([int(f"{byte:08b}"[::-1], 2) for byte in range(256)], dtype=np.uint8)


def _archive_input_hashes(records, seed, mirror_files):
    """Hash the W90 archive representation and, with a king map, its file mirror."""
    board = np.empty(len(records), dtype=ARCHIVE_DTYPE)
    ranks = np.ascontiguousarray(records["occupancy"]).view(np.uint8).reshape(-1, 8)
    black = records["stm"] == 1
    archive_ranks = np.where(black[:, None], ranks[:, ::-1], ranks)
    codes = np.empty((len(records), 32), dtype=np.uint8)
    codes[:, 0::2] = records["pieces"] & 15
    codes[:, 1::2] = records["pieces"] >> 4

    def hash_board(ranks, archive_codes):
        board["occupancy"] = ranks.view("<u8").ravel()
        board["pieces"] = archive_codes[:, 0::2] | (archive_codes[:, 1::2] << 4)
        return board_hash(board, seed)

    # Black to move flips ranks and swaps colors. A file mirror reverses the
    # occupied pieces inside each rank, leaving the order of the ranks alone.
    counts = _BYTE_COUNTS[ranks]
    ends = np.cumsum(counts, axis=1, dtype=np.uint8)
    normalized = np.zeros_like(codes)
    mirrored = np.zeros_like(codes) if mirror_files else None
    for rank in range(8):
        row, offset = np.nonzero(np.arange(8) < counts[:, rank, None])
        count = counts[row, rank]
        start = ends[row, rank] - count
        black_rows = black[row]
        target = np.where(black_rows, ends[row, -1] - ends[row, rank], start)
        pieces = codes[row, start + offset]
        pieces = np.where(black_rows, (pieces + 6) % 12, pieces)
        archive_codes = pieces + np.uint8(2) * (pieces >= 6)
        normalized[row, target + offset] = archive_codes
        if mirror_files:
            mirrored[row, target + count - 1 - offset] = archive_codes

    original = hash_board(archive_ranks, normalized)
    if not mirror_files:
        return original, original
    return original, hash_board(_FILE_MIRROR[archive_ranks], mirrored)


def _content_mask(eligible, holdout, seed, modulus, offsets, block):
    if offsets is None:
        selected = (board_hash(block, seed) & np.uint64(modulus - 1)) == 0
        return eligible(block) & (selected if holdout else ~selected)
    keep = np.zeros(len(block), dtype=bool) if holdout else eligible(block)
    keep[offsets] = holdout
    return keep


class ContentShards(Shards):
    """Share read-only shard maps; partition only records surviving NGNP filters.

    NGNP-only mode hashes occupied boards and groups both sides to move.
    Mixed mode partitions by W90 archive hashes in network input order.
    """

    def __init__(self, patterns, drop_flags=0x0F, min_ply=0, block_records=262144,
                 require_kings=False, record_counts=None, modulus=1024, seed=20261008,
                 *, archive_normalized=False, mirror_files=False):
        if modulus < 2 or modulus & (modulus - 1):
            raise ValueError("NGNP holdout modulus must be a power of two >= 2")
        # The ordinary reader validates all records and indexes every block
        # containing eligible rows, including blocks entirely assigned holdout.
        super().__init__(patterns, drop_flags, min_ply, block_records, require_kings, record_counts)
        eligible = self.count
        self.modulus, self.split_seed, self.split = modulus, seed, "train"
        self.archive_normalized = archive_normalized
        self.mirror_files = mirror_files
        self._archive_partition_offsets = [] if archive_normalized else None
        training_hashes = np.empty(eligible, dtype=np.uint64) if archive_normalized else None
        heldout, written = 0, 0
        for shard, start, end in self.blocks:
            block = self.maps[shard][start:end]
            accepted = super().mask(block)
            selected, input_hashes = self._partition(block)
            selected &= accepted
            heldout += int(selected.sum())
            if archive_normalized:
                keep = accepted & ~selected
                # A mirror pair yields the same unordered pair of board hashes.
                hashes = np.minimum(*input_hashes)[keep]
                training_hashes[written:written + len(hashes)] = hashes
                written += len(hashes)
                # Reuse sparse offsets on every reshuffled pass.
                self._archive_partition_offsets.append(np.flatnonzero(selected))
        self.count = eligible - heldout
        # A small mixed shard can still have no rows assigned to holdout.
        if not self.count or (not archive_normalized and not heldout):
            raise ValueError("NGNP split has an empty training or holdout partition")
        # Record mapped prefixes rather than current file sizes: a snapshot's
        # later appends cannot alter either the split or resume identity.
        self.split_receipt = {
            "hash": HASH_VERSION, "seed": seed, "modulus": modulus,
            "holdout_remainder": 0, "block_records": block_records,
            "sources": [{"path": str(Path(m.filename).resolve()), "records": len(m)} for m in self.maps],
            "raw_records": self.raw_count, "eligible_records": eligible,
            "training_records": self.count, "holdout_records": heldout,
            "contract": "identical occupied boards share partition; labels and STM excluded",
        }
        if archive_normalized:
            training_hashes = training_hashes[:written]
            training_hashes.sort()
            self.distinct_training_inputs = 1 + int(np.count_nonzero(training_hashes[1:] != training_hashes[:-1]))
            contract = "W90 partition of side-to-move-normalized archive boards"
            if mirror_files:
                contract += "; hold out if either the board or its file mirror is in W90 holdout"
            self.split_receipt.update(
                cross_source_excluded_records=0,
                distinct_training_inputs=self.distinct_training_inputs,
                contract=contract,
            )

    def _partition(self, records):
        mask = np.uint64(self.modulus - 1)
        if self.archive_normalized:
            hashes = _archive_input_hashes(records, self.split_seed, self.mirror_files)
            original, mirror = ((keys & mask) == 0 for keys in hashes)
            return original | mirror, hashes
        return (board_hash(records, self.split_seed) & mask) == 0, None

    def holdout(self):
        view = copy.copy(self)
        view.split = "holdout"
        view.count = self.split_receipt["holdout_records"]
        return view

    def mask(self, records):
        eligible = super().mask(records)
        if not hasattr(self, "split"):
            return eligible
        selected, _ = self._partition(records)
        return eligible & (selected if self.split == "holdout" else ~selected)

    def _block_mask(self, block_id, block):
        if self._archive_partition_offsets is None:
            return super()._block_mask(block_id, block)
        heldout = self._archive_partition_offsets[block_id]
        return _content_mask(super().mask, self.split == "holdout", self.split_seed,
                             self.modulus, heldout, block)

    def _worker_mask(self, block_id):
        offsets = self._archive_partition_offsets
        return partial(_content_mask, super()._worker_mask(block_id), self.split == "holdout",
                       self.split_seed, self.modulus, None if offsets is None else offsets[block_id])


class MatchedContentShards:
    """Thin an already eligible, side-to-move-normalized NGNP training stream."""

    def __init__(self, shards):
        self.shards = shards
        self.count = shards.count
        self.distinct_training_inputs = shards.distinct_training_inputs

    def batches(self, batch_size, seed, *, feeder=None):
        batches = (self.shards.batches(batch_size, seed) if feeder is None else
                   self.shards.batches(batch_size, seed, feeder=feeder))
        seen = False
        for raw in batches:
            hashes, _ = _archive_input_hashes(raw.view(RECORD_DTYPE).reshape(-1), MATCHED_HALF_SEED, False)
            keep = (hashes & np.uint64(1)) != 0
            if np.any(keep):
                seen = True
                yield raw[keep]
        if not seen:
            raise ValueError("NGNP source has no matched-half training records")

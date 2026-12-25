"""Mixed archive/NGNP batch quotas, source passes and checkpoint continuation."""

from fractions import Fraction
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import numpy as np
import torch

from trainer.archive import ARCHIVE_DTYPE, Archive, board_hash, canonical_records
from trainer.king_buckets import load_map
from trainer.model import NGNN, decode_gpu
from trainer.mixed import MixedBatches
from trainer.ngnp import RECORD_DTYPE, Position, decode_record, encode_record
from trainer.ngnp_split import ContentShards
from trainer.tests.synthetic import random_records
from trainer.tests.test_archive import archive_fixture
from trainer.train import mixed_validation_metrics, validation_metrics


class MemorySource:
    def __init__(self, start, count):
        self.count = self.distinct_training_inputs = count
        self.rows = np.zeros((count, 32), dtype=np.uint8)
        self.rows[:, 0] = np.arange(start, start + count)

    def batches(self, batch_size, seed):
        rows = self.rows[np.random.default_rng(seed).permutation(self.count)]
        for offset in range(0, self.count, batch_size):
            yield rows[offset:offset + batch_size]


def mirror_record(row):
    position = decode_record(row)
    return encode_record(Position(position.squares ^ 7, position.pieces, position.stm),
                         int(row["score"]), int(row["result"]))


def ordered_inputs(records):
    raw = torch.from_numpy(records.view(np.uint8).reshape(-1, 32))
    mapping = load_map("recipe-v2")
    features, stm, _, _, bucket = decode_gpu(raw, 8, torch.tensor(mapping), max(mapping) + 1)
    white, black = features.chunk(2)
    us = torch.where(stm[:, None] == 0, white, black)
    them = torch.where(stm[:, None] == 0, black, white)
    return us, them, bucket


class MixedBatchTests(unittest.TestCase):
    def test_seed_quota_tail_and_cycles(self):
        archive, ngnp = MemorySource(0, 7), MemorySource(128, 3)
        mixer = MixedBatches(6, Fraction("0.25"))

        batches = list(mixer.batches(archive, ngnp, 26, 69))
        self.assertEqual([len(batch) for batch in batches], [6, 6, 6, 6, 2])
        self.assertEqual([int((batch[:, 0] >= 128).sum()) for batch in batches], [2, 2, 2, 2, 1])
        sequence = np.concatenate(batches)[:, 0]
        for source, presentations in ((archive, 17), (ngnp, 9)):
            full_passes, tail = divmod(presentations, source.count)
            actual = sorted(int((sequence == row[0]).sum()) for row in source.rows)
            self.assertEqual(actual, [full_passes] * (source.count - tail) + [full_passes + 1] * tail)

        receipt = mixer.exposure
        self.assertEqual(receipt["archive_positions"], 17)
        self.assertEqual(receipt["ngnp_positions"], 9)
        self.assertEqual(receipt["ngnp_fraction"], 9 / 26)
        self.assertEqual(receipt["ngnp_distinct_training_rows"], 3)
        self.assertEqual(receipt["ngnp_training_records"], 3)
        self.assertEqual(receipt["ngnp_presentations_per_record"], 3)
        self.assertEqual(receipt["ngnp_presentations_per_distinct_input"], 3)
        self.assertEqual(receipt["ngnp_restarts"], 2)
        self.assertEqual(receipt["archive_restarts"], 2)
        self.assertEqual(receipt["ngnp_exhaustion"], "reshuffle")
        np.testing.assert_array_equal(np.concatenate(list(mixer.batches(archive, ngnp, 26, 69)))[:, 0], sequence)
        self.assertFalse(np.array_equal(np.concatenate(list(mixer.batches(archive, ngnp, 26, 70)))[:, 0], sequence))

    def test_rejects_full_batches_with_only_one_source(self):
        for f in ("0.01", "0.99"):
            with self.assertRaisesRegex(ValueError, "both sources"):
                MixedBatches(6, Fraction(f))

    def test_mixed_source_holdouts_share_w90_mirror_partition(self):
        seed, modulus = 20261006, 4
        records = random_records(256, np.random.default_rng(10873))
        records["flags"] = 0
        mirrored = np.asarray([mirror_record(row) for row in records], dtype=RECORD_DTYPE)
        archive = np.asarray([archive_fixture(row) for row in records], dtype=ARCHIVE_DTYPE)
        archive_mirrored = np.asarray([archive_fixture(row) for row in mirrored], dtype=ARCHIVE_DTYPE)
        holdout = board_hash(archive, seed) % modulus == 0
        mirror_holdout = board_hash(archive_mirrored, seed) % modulus == 0
        cases = {
            "mirror_of_archive_holdout": holdout & ~mirror_holdout,
            "mirror_of_archive_training": ~holdout & mirror_holdout,
            "both_training": ~holdout & ~mirror_holdout,
            "both_holdout": holdout & mirror_holdout,
        }
        for stm in (0, 1):
            with self.subTest(stm=stm), tempfile.TemporaryDirectory() as tmp:
                indexes = [np.flatnonzero(mask & (records["stm"] == stm))[0] for mask in cases.values()]
                left = canonical_records(archive[indexes])
                right = canonical_records(archive_mirrored[indexes])
                variants = mirrored[indexes]
                variants["score"] = np.arange(10, 14)
                for actual, expected in zip(ordered_inputs(variants), ordered_inputs(left)):
                    torch.testing.assert_close(actual, expected)
                for actual, expected in zip(ordered_inputs(right), ordered_inputs(left)):
                    torch.testing.assert_close(actual, expected)
                opposite = variants.copy()
                opposite["stm"] ^= 1
                us = ordered_inputs(variants)[0]
                opposite_us = ordered_inputs(opposite)[0]
                self.assertTrue(torch.all((us != opposite_us).any(dim=1)).item())

                path = Path(tmp) / "data.ngnp"
                variants.tofile(path)
                ngnp = ContentShards([str(path)], block_records=3, modulus=modulus, seed=seed,
                                     require_kings=True, archive_normalized=True, mirror_files=True)

                def scores(source):
                    return [int(row["score"]) for raw in source.batches(2, seed)
                            for row in raw.ravel().view(RECORD_DTYPE)]

                # A holdout bit for either mirror member is sufficient.
                self.assertEqual(scores(ngnp), [12])
                self.assertEqual(sorted(scores(ngnp.holdout())), [10, 11, 13])
                self.assertEqual(ngnp.split_receipt["cross_source_excluded_records"], 0)
                self.assertEqual(ngnp.count + ngnp.holdout().count, ngnp.split_receipt["eligible_records"])
                np.testing.assert_array_equal(ngnp.mask(variants), [False, False, True, False])
                np.testing.assert_array_equal(ngnp.holdout().mask(variants), [True, True, False, True])

                unmirrored = ContentShards([str(path)], modulus=modulus, seed=seed,
                                           archive_normalized=True)
                self.assertEqual(sorted(scores(unmirrored)), [10, 12])
                self.assertEqual(sorted(scores(unmirrored.holdout())), [11, 13])
                self.assertEqual(unmirrored.split_receipt["cross_source_excluded_records"], 0)

    def test_file_symmetric_row_follows_its_single_partition_bit(self):
        seed, modulus = 20261006, 4
        # The format supports kingless rows when king validation is disabled.
        # Two same-colored pawns on opposite files give genuine file symmetry.
        records = np.asarray([
            encode_record(Position(np.array([rank * 8 + file, rank * 8 + 7 - file]), np.array([0, 0]), 0), rank, 1)
            for rank in range(1, 7) for file in range(4)
        ], dtype=RECORD_DTYPE)
        np.testing.assert_array_equal(records, [mirror_record(row) for row in records])
        archive = np.zeros(len(records), dtype=ARCHIVE_DTYPE)
        archive["occupancy"] = records["occupancy"]
        archive["pieces"] = records["pieces"]  # White pawn code is zero in both formats.
        holdout = board_hash(archive, seed) % modulus == 0
        self.assertTrue(holdout.any())
        self.assertTrue((~holdout).any())
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "symmetric.ngnp"
            records.tofile(path)
            ngnp = ContentShards([str(path)], modulus=modulus, seed=seed,
                                 archive_normalized=True, mirror_files=True)
            for source, expected in ((ngnp, ~holdout), (ngnp.holdout(), holdout)):
                np.testing.assert_array_equal(source.mask(records), expected)
                emitted = np.concatenate(list(source.batches(2, seed, shuffle=False)))
                np.testing.assert_array_equal(emitted.ravel().view(RECORD_DTYPE), records[expected])

    def test_exposure_counts_duplicate_network_inputs_once(self):
        seed, modulus = 20261006, 4
        records = random_records(128, np.random.default_rng(1398))
        records["flags"] = 0
        mirrored = np.asarray([mirror_record(row) for row in records], dtype=RECORD_DTYPE)
        archive = np.asarray([archive_fixture(row) for row in records], dtype=ARCHIVE_DTYPE)
        archive_mirrored = np.asarray([archive_fixture(row) for row in mirrored], dtype=ARCHIVE_DTYPE)
        holdout = board_hash(archive, seed) % modulus == 0
        mirror_holdout = board_hash(archive_mirrored, seed) % modulus == 0
        first, second = np.flatnonzero(~holdout & ~mirror_holdout)[:2]
        validation = np.flatnonzero(holdout & mirror_holdout)[0]
        data = np.array([records[first], records[first], records[second], mirrored[second], records[validation]],
                        dtype=RECORD_DTYPE)
        data["score"][1] = int(data["score"][0]) + 1
        data["result"][1] = (int(data["result"][0]) + 1) % 3
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "data.ngnp"
            data.tofile(path)
            ngnp = ContentShards([str(path)], block_records=2, modulus=modulus, seed=seed,
                                 require_kings=True, archive_normalized=True, mirror_files=True)
            mixer = MixedBatches(8, Fraction("0.5"))
            list(mixer.batches(MemorySource(0, 7), ngnp, 24, 69))
            receipt = mixer.exposure
            self.assertEqual(receipt["ngnp_positions"], 12)
            self.assertEqual(receipt["ngnp_distinct_training_rows"], 2)
            self.assertEqual(receipt["ngnp_training_records"], 4)
            self.assertEqual(receipt["ngnp_presentations_per_distinct_input"], 6.0)
            self.assertEqual(receipt["ngnp_presentations_per_record"], 3.0)
            self.assertNotIn("ngnp_distinct_rows_presented", receipt)

    def test_empty_mixed_holdout_keeps_archive_validation_loss(self):
        seed, modulus = 20261006, 4
        records = random_records(64, np.random.default_rng(1656))
        records["flags"] = 0
        archive_rows = np.asarray([archive_fixture(row) for row in records], dtype=ARCHIVE_DTYPE)
        mirrors = np.asarray([archive_fixture(mirror_record(row)) for row in records], dtype=ARCHIVE_DTYPE)
        holdout = board_hash(archive_rows, seed) % modulus == 0
        mirror_holdout = board_hash(mirrors, seed) % modulus == 0
        with tempfile.TemporaryDirectory() as tmp:
            archive_path, ngnp_path = Path(tmp) / "data.bf", Path(tmp) / "data.ngnp"
            archive_rows.tofile(archive_path)
            records[~holdout & ~mirror_holdout].tofile(ngnp_path)
            archive = Archive([str(archive_path)], seed=seed, holdout_modulus=modulus).holdout()
            ngnp = ContentShards([str(ngnp_path)], require_kings=True, modulus=modulus, seed=seed,
                                 archive_normalized=True, mirror_files=True).holdout()
            self.assertEqual(ngnp.count, 0)
            self.assertEqual(list(ngnp.batches(8, seed)), [])
            model = NGNN(16, 8, load_map("recipe-v2"), king_factorizer=True)
            args = (8, torch.device("cpu"), 0.90, 400)
            archive_metrics = validation_metrics(model, archive, *args)
            combined = mixed_validation_metrics(model, archive, ngnp, *args)
            self.assertEqual(combined.pop("validation_by_source"), {
                "archive": dict(archive_metrics, validation_records=archive.count),
                "ngnp": dict(dict.fromkeys(archive_metrics), validation_records=0),
            })
            self.assertEqual(combined, archive_metrics)

    def test_train_and_resume_preserve_source_splits_and_metrics(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            archive, ngnp = directory / "archive.bf", directory / "selfplay.ngnp"
            rng = np.random.default_rng(927)
            records = random_records(160, rng)
            records["score"] = rng.integers(-900, 900, len(records))
            np.array([archive_fixture(record) for record in records], dtype=ARCHIVE_DTYPE).tofile(archive)
            random_records(160, rng).tofile(ngnp)

            common = [sys.executable, "-B", "-m", "trainer.train", "--data", str(archive),
                      "--data-format", "archive", "--ngnp-data", str(ngnp),
                      "--archive-holdout-modulus", "8", "--archive-split-seed", "13",
                      "--hidden", "16", "--buckets", "8", "--format", "3",
                      "--kb-map", "recipe-v2", "--king-factorizer", "--batch", "8",
                      "--positions-per-epoch", "21", "--decay", "none", "--threads", "2",
                      "--device", "cpu", "--precision", "fp32", "--keep-best-only"]

            def run(out, epochs, fraction, *extra, check=True):
                command = common + ["--out", str(directory / out), "--epochs", str(epochs),
                                    "--ngnp-fraction", fraction, *extra]
                result = subprocess.run(command, text=True, capture_output=True, timeout=60)
                if check:
                    self.assertEqual(result.returncode, 0, result.stderr)
                return result

            run("full", 2, "0.25")
            run("resume", 1, "0.25")
            latest = directory / "resume/latest.pt"
            rejected = run("resume", 2, "0.5", "--resume", str(latest), check=False)
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn("Resume options differ: ngnp_fraction", rejected.stderr)
            run("resume", 2, "1/4", "--resume", str(latest))
            full = torch.load(directory / "full/latest.pt", map_location="cpu", weights_only=True)
            resumed = torch.load(latest, map_location="cpu", weights_only=True)
            for name, value in full["model"].items():
                self.assertTrue(torch.equal(value, resumed["model"][name]), name)

            config = json.loads((directory / "resume/config.json").read_text())
            pure_archive = Archive([str(archive)], seed=13, holdout_modulus=8)
            self.assertEqual(config["archive_split"], pure_archive.split_receipt)
            self.assertEqual(config["ngnp_split"]["seed"], config["archive_split"]["seed"])
            self.assertIn("cross_source_excluded_records", config["ngnp_split"])
            for a, b in zip(full["history"], resumed["history"]):
                self.assertEqual(a["mixed_exposure"], b["mixed_exposure"])
                self.assertEqual(a["mixed_exposure"]["ngnp_positions"], 5)
                validation = a["validation_by_source"]
                self.assertEqual(validation, b["validation_by_source"])
                self.assertEqual(validation["archive"]["validation_records"], pure_archive.holdout().count)
                self.assertEqual(validation["ngnp"]["validation_records"], config["ngnp_split"]["holdout_records"])
                for key in ("validation_loss", "validation_loss_lambda_075", "validation_loss_result"):
                    seen = sum(source["validation_records"] for source in validation.values())
                    expected = sum(source[key] * source["validation_records"] for source in validation.values()) / seen
                    self.assertEqual(a[key], expected)
                    self.assertEqual(a[key], b[key])


if __name__ == "__main__":
    unittest.main()

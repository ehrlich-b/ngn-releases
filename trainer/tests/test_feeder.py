"""The process feeder preserves training and validation's raw byte streams."""

from contextlib import nullcontext
from fractions import Fraction
import os
from pathlib import Path
import tempfile
import unittest

import numpy as np
import torch

from trainer.archive import ARCHIVE_DTYPE, Archive
from trainer.feeder import BatchFeeder, BlockRead
from trainer.mixed import MixedBatches
from trainer.ngnp import RECORD_DTYPE, Shards
from trainer.ngnp_split import ContentShards
from trainer.tests.synthetic import random_records
from trainer.tests.test_archive import archive_fixture
from trainer.train import training_raw_batches, validation_raw_batches


def crash_worker(*_):
    os._exit(23)


class FeederTests(unittest.TestCase):
    def test_training_validation_and_exposure_are_identical(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            archives = []
            rng = np.random.default_rng(731)
            for source in range(2):
                records = random_records(131 + source * 22, rng)
                path = root / f"source-{source}.bf"
                np.asarray([archive_fixture(row) for row in records], dtype=ARCHIVE_DTYPE).tofile(path)
                archives.append(str(path))
            ngnp_path = root / "owned.ngnp"
            random_records(271, rng).tofile(ngnp_path)
            device = torch.device("cpu")

            def streams(workers):
                archive = Archive(archives, block_records=29, holdout_modulus=8)
                ngnp = Shards([str(ngnp_path)], block_records=31)
                mixed_shards = ContentShards([str(ngnp_path)], block_records=27, modulus=8,
                                             archive_normalized=True)
                validation = archive.holdout()
                mixer = MixedBatches(13, Fraction(2, 5))

                def raw_bytes(batches):
                    return [raw.numpy().tobytes() for raw in batches]

                with BatchFeeder(workers) if workers else nullcontext() as feeder:
                    train = raw_bytes(training_raw_batches(archive, 17, archive.count + 37, 123,
                                                           device, feeder=feeder))
                    exposure = tuple(archive.exposure_counts)
                    first_val = raw_bytes(validation_raw_batches(validation, 7, feeder=feeder))
                    second_val = raw_bytes(validation_raw_batches(validation, 9, feeder=feeder))
                    owned = raw_bytes(training_raw_batches(ngnp, 23, ngnp.count + 7, 234,
                                                           device, feeder=feeder))
                    mixed = raw_bytes(training_raw_batches(archive, 13, archive.count + 31, 345,
                                                           device, feeder=feeder, mixer=mixer,
                                                           ngnp=mixed_shards))
                    owned_val = raw_bytes(validation_raw_batches(mixed_shards.holdout(), 7, feeder=feeder))
                return train, exposure, first_val, second_val, owned, mixed, owned_val, mixer.exposure

            self.assertEqual(streams(0), streams(2))

    def test_worker_exit_fails_the_reader(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "records.ngnp"
            np.zeros(1, dtype=RECORD_DTYPE).tofile(path)
            job = BlockRead(str(path), 0, 1, RECORD_DTYPE, crash_worker, ())
            with BatchFeeder(1) as feeder:
                with self.assertRaisesRegex(RuntimeError, "worker .* exited unexpectedly"):
                    next(feeder.blocks([(0, job)], 1, RECORD_DTYPE))

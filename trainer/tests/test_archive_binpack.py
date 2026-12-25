"""Proportional mixed archive/binpack draw and split regression."""

from contextlib import closing, redirect_stderr
import io
import json
import os
import subprocess
import sys
from itertools import islice
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import numpy as np
import torch

from trainer.archive import ARCHIVE_DTYPE, board_hash, canonical_records
from trainer.binpack_stream import Binpack
from trainer.model import decode_gpu, teacher_probability
from trainer.ngnp import RECORD_DTYPE
from trainer.tests.synthetic import random_records
from trainer.tests.test_archive import archive_fixture
from trainer.train import parse_training_args, training_loss, validation_metrics


class ArchiveBinpackTests(unittest.TestCase):
    def test_post_factor_routing(self):
        with tempfile.TemporaryDirectory() as tmp, patch("trainer.train.require_validated_binpacks"):
            root = Path(tmp).resolve()
            archive = root / "archive.bf"
            archive.write_bytes(bytes(32))
            a, b, q = [root / name for name in ("a.binpack", "b.binpack", "q.binpack")]
            mixed = ["--data-format", "archive", "--data", str(archive), "--out", tmp,
                     "--positions-per-epoch", "16", "--binpack-january", str(q)]
            for path in (a, b, q):
                path.touch()
                mixed += ["--binpack-new", str(path), "--binpack-prefix", f"{path}=16"]
            options = ["--binpack-post-factor", f"{b}=0.75", "--binpack-post-factor", f"{a}=1.10"]
            _, args, mix = parse_training_args(mixed + ["--binpack-scale", f"{a}=2"] + options)
            self.assertEqual(args.binpack_post_factor, [f"{b}=0.75", f"{a}=1.10"])

            def factors(source):
                return [source.options[i + 1] for i, flag in enumerate(source.options) if flag == "--post-factor"]

            self.assertEqual([factors(source) for source in mix.sources[1:]], [[f"{a}=1.1"], [f"{b}=0.75"], []])
            self.assertIn(f"{a}=2.0", mix.sources[1].options)
            self.assertIn("--january-q", mix.sources[3].options)
            direct = ["--data-format", "binpack", "--data", str(a), str(b), "--out", tmp,
                      "--binpack-new", str(a), "--binpack-new", str(b)]
            _, _, source = parse_training_args(direct + options)
            self.assertCountEqual(factors(source), [f"{a}=1.1", f"{b}=0.75"])
            for bad in (f"{a}=1", f"{archive}=1", f"{q}=1", f"{b}=0", f"{b}=-1", f"{b}=nan", f"{b}=inf"):
                with self.subTest(bad=bad), redirect_stderr(io.StringIO()) as errors, self.assertRaises(SystemExit):
                    parse_training_args(mixed + ["--binpack-post-factor", f"{a}=1", "--binpack-post-factor", bad])
                self.assertIn("--binpack-post-factor", errors.getvalue().splitlines()[-1])

    def test_post_factor_config_and_resume(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            source, ledger, stream = root / "fixture.binpack", root / "conflicts.bin", root / "stream"
            ledger.touch()
            # Stand in for the converter with already encoded archive rows.
            rows = np.array([archive_fixture(row) for row in random_records(16, np.random.default_rng(17))],
                            dtype=ARCHIVE_DTYPE)
            rows["score"][::2], rows["score"][1::2] = 11000, -11000
            rows.tofile(source)
            stream.write_text(f"#!{sys.executable}\nimport pathlib, sys\n"
                              "sys.stdout.buffer.write(pathlib.Path(sys.argv[-1]).read_bytes())\n")
            stream.chmod(0o700)
            raw = torch.from_numpy(canonical_records(rows).view(np.uint8).reshape(-1, 32))
            score = decode_gpu(raw)[2]
            expected = torch.tensor([11000., -11000.] * 8)
            torch.testing.assert_close(score, expected, rtol=0, atol=0)
            torch.testing.assert_close(teacher_probability(score, 10000), torch.sigmoid(expected / 10000))

            def run(out, *extra, reject=False):
                cmd = [sys.executable, "-m", "trainer.train", "--data-format", "binpack", "--data", str(source),
                       "--binpack-legacy", f"{source}={'0' * 64}", "--binpack-conflicts", str(ledger),
                       "--binpack-command", str(stream), "--out", str(out), "--hidden", "16", "--batch", "16",
                       "--positions-per-epoch", "16", "--epochs", "2", "--device", "cpu", "--threads", "1", *extra]
                proc = subprocess.run(cmd, capture_output=True, text=True, timeout=90)
                if reject:
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("Resume options differ: binpack_post_factor", proc.stderr)
                else:
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    return json.loads((out / "config.json").read_text())

            def resumed_update(out):
                # Resuming epoch 1 of 2 must replay the stream and train epoch 2.
                last = json.loads((out / "history.json").read_text())[-1]
                self.assertEqual(last["epoch"], 2)
                self.assertGreaterEqual(last["updates"], 1)

            old, scaled = root / "old", root / "scaled"
            resumed_old, resumed = root / "resumed-old", root / "resumed"
            flag, key = "--binpack-post-factor", "binpack_post_factor"
            self.assertNotIn(key, run(old))
            old_resume = ["--resume", str(old / "epoch-0001.pt")]
            self.assertEqual(run(resumed_old, *old_resume, flag, f"{source}=1")[key], [f"{source}=1"])
            resumed_update(resumed_old)
            run(resumed, *old_resume, flag, f"{source}=1.1", reject=True)
            self.assertEqual(run(scaled, flag, f"{os.path.relpath(source)}=1.10")[key], [f"{source}=1.10"])
            resume = ["--resume", str(scaled / "epoch-0001.pt")]
            run(resumed, *resume, flag, f"{source}=1.1")
            resumed_update(resumed)
            run(resumed, *resume, flag, f"{source}=1.2", reject=True)
            run(resumed, *resume, reject=True)

    def test_partial_stream_close_raises_on_child_failure(self):
        source = object.__new__(Binpack)
        source.options = [sys.executable, "-c",
                          "import sys; sys.stdout.buffer.write(bytes(32)); sys.exit(1)"]
        source.paths = ["bad-score.binpack"]
        source.block_records = 1
        stream = source.raw_batches(1)
        self.assertEqual(len(next(stream)), 1)
        with self.assertRaisesRegex(subprocess.CalledProcessError, "bad-score.binpack"):
            stream.close()

    def test_mixed_parser_proportions_holdout_prefix_and_resume(self):
        rng = np.random.default_rng(17911)
        records = np.array([archive_fixture(row) for row in random_records(240, rng)],
                           dtype=ARCHIVE_DTYPE)
        seed, modulus, positions, batch = 20261006, 4, 91, 17
        raw_archives = records[:17].copy(), records[17:48].copy()
        raw_binpack = records[48:].copy()
        for hundred, rows in enumerate((*raw_archives, raw_binpack), 1):
            rows["score"] = 100 * hundred + np.arange(len(rows))
        prefix = 43

        with tempfile.TemporaryDirectory() as tmp:
            archives = [Path(tmp, f"{index}.bf") for index in range(2)]
            for source, rows in zip(archives, raw_archives):
                rows.tofile(source)
            binpack = Path(tmp, "source.binpack")
            binpack.touch()
            options = ["--data", *map(str, archives), "--data-format", "archive",
                       "--archive-split-seed", str(seed), "--archive-holdout-modulus", str(modulus),
                       "--binpack-new", str(binpack), "--binpack-prefix", f"{binpack}={prefix}",
                       "--positions-per-epoch", str(positions), "--block-records", "8", "--out", tmp]
            with patch("trainer.train.require_validated_binpacks"):
                _, _, mix = parse_training_args(options)
            self.assertEqual(mix.weights, [17, 31, 43])

            def converted(source, seed, limit=0):
                self.assertIn(str(prefix), source.options)
                selected = raw_binpack[:prefix]
                for start in range(0, len(selected), 8):
                    yield selected[start:start + 8]

            def collect(completed_epochs=0, epochs=1, sampler_seed=73):
                with closing(mix.training_batches(batch, positions, sampler_seed,
                                                  completed_epochs=completed_epochs)) as batches:
                    rows = list(islice(batches, epochs * ((positions + batch - 1) // batch)))
                self.assertEqual([len(raw) for raw in rows[:6]], [17, 17, 17, 17, 17, 6])
                return np.concatenate(rows).reshape(-1).view(RECORD_DTYPE)

            with patch.object(Binpack, "raw_batches", converted):
                combined = collect(epochs=2)
                self.assertEqual(list(mix.exposure_counts.values()), [34, 62, 86])
                for rows in (combined[:positions], combined[positions:]):
                    np.testing.assert_array_equal(np.bincount(rows["score"] // 100)[1:], mix.weights)
                np.testing.assert_array_equal(collect(), combined[:positions])
                np.testing.assert_array_equal(collect(completed_epochs=1), combined[positions:])
                self.assertFalse(np.array_equal(collect(sampler_seed=74), combined[:positions]))

                validation = mix.validation(73, 300, 300)
                heldout_scores = []
                for raw in (*raw_archives, raw_binpack[:prefix]):
                    heldout = (board_hash(raw, seed) & (modulus - 1)) == 0
                    expected = canonical_records(raw[~heldout])
                    self.assertTrue(set(expected["score"]) <= set(combined["score"]))
                    heldout_scores.extend(raw["score"][heldout])
                self.assertTrue(heldout_scores)
                np.testing.assert_array_equal(sorted(validation.records["score"]), sorted(heldout_scores))
                self.assertFalse(set(combined["score"]) & set(heldout_scores))
                self.assertLess(max(combined["score"]), 300 + prefix)

    def test_january_labels_reach_training_and_validation(self):
        records = np.array([archive_fixture(row) for row in random_records(96, np.random.default_rng(318))],
                           dtype=ARCHIVE_DTYPE)
        archive, january = records[:48].copy(), records[48:].copy()
        archive["score"] = 359
        january["score"] = 25654
        january["reserved"] = np.frombuffer(b"BTQ", dtype=np.uint8)
        with tempfile.TemporaryDirectory() as tmp:
            archive_path = Path(tmp, "archive.bf")
            archive.tofile(archive_path)
            jan_path = Path(tmp, "jan.binpack")
            jan_path.touch()
            options = ["--data", str(archive_path), "--data-format", "archive",
                       "--archive-holdout-modulus", "2", "--archive-split-seed", "42",
                       "--binpack-new", str(jan_path), "--binpack-prefix", f"{jan_path}=48",
                       "--binpack-january", str(jan_path), "--positions-per-epoch", "16", "--out", tmp]
            with patch("trainer.train.require_validated_binpacks"):
                _, _, mixed = parse_training_args(options)
            self.assertEqual(mixed.split_receipt["binpacks"][0]["score_encoding"], "january-q")
            self.assertIn("--january-q", mixed.sources[1].options)
            def converted(source, seed, limit=0):
                yield january

            with patch.object(Binpack, "raw_batches", converted):
                validation = mixed.validation(21, 96, 96)
            self.assertTrue(validation.has_q_scores)
            self.assertEqual(set(validation.records["reserved"]), {0, 1})
            with patch.object(Binpack, "raw_batches", converted):
                with closing(mixed.training_batches(16, 16, 21)) as batches:
                    batch = next(batches)
            rows = batch.reshape(-1).view(RECORD_DTYPE)
            self.assertEqual(np.count_nonzero(rows["reserved"]), 8)
            np.testing.assert_array_equal(rows["reserved"] == 1, rows["score"] == 25654)

            k = 400
            jan_loss = (0.5 - (1 + 25654 / 32000) / 2) ** 2
            cp_loss = (0.5 - torch.sigmoid(torch.tensor(359 / k)).item()) ** 2
            score = torch.tensor(rows["score"].astype(np.float32))
            mask = torch.tensor(rows["reserved"] == 1)
            evaluation = torch.zeros(16)
            result = torch.zeros(16)
            args = SimpleNamespace(wdl=1, k=k, disagree_mode="off", loss_power=2.0)
            loss = training_loss(evaluation, score, result, args, None, 0, 0, q_scores=mask)
            control = training_loss(evaluation, score, result, args, None, 0, 0)
            self.assertAlmostEqual(loss.item(), (jan_loss + cp_loss) / 2)
            self.assertGreater(abs(control.item() - loss.item()), 0.03)

            class ZeroModel(torch.nn.Module):
                buckets, king_map, king_buckets, threat_weights = 1, None, 1, None

                def forward(self, features, stm, bucket):
                    return torch.zeros_like(stm, dtype=torch.float32)

            validation_q = np.count_nonzero(validation.records["reserved"])
            expected = (validation_q * jan_loss + (validation.count - validation_q) * cp_loss) / validation.count
            metrics = validation_metrics(ZeroModel(), validation, 16, torch.device("cpu"), 1, k)
            self.assertAlmostEqual(metrics["validation_loss"], expected)

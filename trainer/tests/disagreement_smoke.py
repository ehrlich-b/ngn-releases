"""CPU smoke against the fetched trainer baseline plus holdout and disk controls."""

import argparse
import hashlib
import io
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile

import torch

from trainer.disagreement import batch_weights
from trainer.model import NGNN, blended_loss, decode_gpu
from trainer.ngnp import Shards
from trainer.tests.synthetic import generate
from trainer.train import parser, validation_loss


BASE = "3394fdfbd766e036e73a0c5c3185ae83e7f4c74c"
METRICS = {"train_w_min", "train_w_p95", "train_w_max", "train_ess_ratio", "train_noise_frac"}


def run(cwd, scratch, logs, name, common, mode=None, extra=()):
    output = scratch / name
    tmp = scratch / f"{name}-tmp"
    tmp.mkdir()
    log = logs / name / "training.log"
    log.parent.mkdir(parents=True)
    flags = [] if mode is None else ["--disagree-mode", mode, "--disagree-alpha", "4" if mode != "off" else "0"]
    command = [sys.executable, "-m", "trainer.train", *common, "--out", str(output), *flags, *extra]
    print(command, flush=True)
    with log.open("w") as stream:
        status = subprocess.call(command, cwd=cwd, stdout=stream, stderr=subprocess.STDOUT,
                                 env={**os.environ, "TMPDIR": str(tmp)})
    assert status == 0, log.read_text()
    rows = [json.loads(line) for line in log.read_text().splitlines() if line.startswith("{")]
    assert len(rows) == 2 and rows[-1]["epoch"] == 1, rows
    expected_files = {"latest.pt", "best.pt", "latest.nnue", "best.nnue", "config.json", "history.json"}
    artifacts = {str(path.relative_to(output)) for path in output.rglob("*")}
    assert artifacts == expected_files, artifacts
    assert not list(tmp.rglob("*")), list(tmp.rglob("*"))
    row = rows[-1]
    assert row["positions"] == 257 and row["updates"] == 5
    if mode in ("target", "placebo"):
        assert all(math.isfinite(row[key]) for key in METRICS), row
        assert 0 < row["train_w_min"] <= row["train_w_p95"] <= row["train_w_max"], row
        assert 0 < row["train_ess_ratio"] <= 1 and 0 <= row["train_noise_frac"] <= 1, row
    else:
        assert not METRICS & row.keys(), row
    digest = hashlib.sha256((output / "best.nnue").read_bytes()).hexdigest()
    print(name, json.dumps({"nnue_sha256": digest, **row}), flush=True)
    return (row["loss"], row["validation_loss"], digest), output / "best.pt"


def weighted_holdout_control(checkpoint, holdout, modes, expected):
    model = NGNN(hidden=32)
    state = torch.load(checkpoint, map_location="cpu", weights_only=True)["model"]
    model.load_state_dict(state)
    for path in modes:
        candidate = torch.load(path, map_location="cpu", weights_only=True)["model"]
        assert all(torch.equal(value, candidate[key]) for key, value in state.items())
    shards = Shards([str(holdout)])
    assert validation_loss(model, shards, 64, torch.device("cpu"), 0.75, 400) == expected
    args = parser().parse_args(["--data", str(holdout), "--out", "unused", "--device", "cpu", "--threads", "2",
                                "--disagree-mode", "target", "--disagree-alpha", "4"])
    total, seen = 0.0, 0
    with torch.no_grad():
        for raw in shards.batches(64, 0, shuffle=False):
            features, stm, score, result, bucket = decode_gpu(torch.from_numpy(raw.copy()), 1)
            evaluation = model(features, stm, bucket)
            losses = blended_loss(evaluation, score, result, 0.75, args.k, reduction="none")
            weights, _, _ = batch_weights(evaluation, score, args, 0, 0)
            total += (losses * weights).mean().item() * len(raw)
            seen += len(raw)
    assert abs(total / seen - expected) > 1e-5, (total / seen, expected)
    print(f"Identical checkpoint holdout loss={expected:.12g}; weighted control={total / seen:.12g}")


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--logs", type=Path, required=True)
    args = cli.parse_args()
    torch.set_num_threads(2)
    torch.set_num_interop_threads(1)
    torch.set_float32_matmul_precision("high")
    torch.use_deterministic_algorithms(True)

    root = Path.cwd()
    logs = Path(tempfile.mkdtemp(prefix="smoke-", dir=args.logs.resolve()))
    with tempfile.TemporaryDirectory(prefix="disagreement-") as directory:
        scratch = Path(directory)
        baseline = scratch / "baseline-source"
        baseline.mkdir()
        archive = subprocess.check_output(["git", "archive", BASE, "trainer"])
        with tarfile.open(fileobj=io.BytesIO(archive)) as source:
            source.extractall(baseline, filter="data")
        data = scratch / "inputs/train.ngnp"
        holdout = scratch / "inputs/holdout.ngnp"
        generate(data, 320, 31)
        generate(holdout, 101, 32)
        inputs = {path: hashlib.sha256(path.read_bytes()).hexdigest() for path in (data, holdout)}
        common = ["--data", str(data), "--validation-data", str(holdout), "--epochs", "1",
                  "--positions-per-epoch", "257", "--batch", "64", "--hidden", "32",
                  "--seed", "20421", "--device", "cpu", "--threads", "2", "--precision", "fp32",
                  "--keep-best-only"]

        base, base_checkpoint = run(baseline, scratch, logs, "baseline", common)
        default, _ = run(root, scratch, logs, "default", common)
        off, _ = run(root, scratch, logs, "off", common, "off")
        target, _ = run(root, scratch, logs, "target", common, "target")
        assert base == default == off, (base, default, off)
        assert base[0] != target[0] and base[2] != target[2], (base, target)

        holdout_runs = [run(root, scratch, logs, f"holdout-{mode}", common, mode,
                            ("--init-from", str(base_checkpoint), "--lr", "0"))
                        for mode in ("off", "target", "placebo")]
        assert all(row[0][1] == base[1] and row[0][2] == base[2] for row in holdout_runs)
        weighted_holdout_control(base_checkpoint, holdout, [checkpoint for _, checkpoint in holdout_runs], base[1])
        assert {path: hashlib.sha256(path.read_bytes()).hexdigest() for path in (data, holdout)} == inputs
        assert set(data.parent.iterdir()) == set(inputs)
    print(f"No archive or filtered corpus files in any run directory or TMPDIR. Logs: {logs}")


if __name__ == "__main__":
    main()

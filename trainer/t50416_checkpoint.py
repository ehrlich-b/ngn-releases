"""Versioned T50416 state and durable publication of one checkpoint generation."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import shutil
import uuid

import torch

from trainer.t50416 import (KB16_SHA256, T50416_LIMIT, T50416_MARKER, T50416_Q, T50416_ROWS,
                            T50416_SHA256, require_kb16)


def layout(hidden, factorized):
    return dict(feature="T50416", version=4, marker=T50416_MARKER.hex(), rows_sha256=T50416_SHA256,
                shape=[T50416_ROWS, hidden], scale=T50416_Q, limit=T50416_LIMIT, kb_sha256=KB16_SHA256,
                factorized=factorized, microbatch=None)


def check_state(state, config=None):
    enabled = "t50416_weights" in state
    if enabled != ("t50416_marker" in state) or (config is not None and enabled != config.get("t50416", False)):
        raise ValueError("T50416 state/config mismatch")
    if not enabled:
        if config is not None and "t50416_layout" in config:
            raise ValueError("Orphan T50416 layout")
        return
    if not {"king_map", "ngp2_head_kind", "pp3wide_weights", "psqt", "w1"} <= state.keys():
        raise ValueError("Incomplete T50416 model")
    marker = state["t50416_marker"]
    require_kb16(state["king_map"].tolist())
    hidden = state["w1"].shape[-1]
    factor = "w1_shared" in state
    weights = state["t50416_weights"]
    if (marker.dtype != torch.uint8 or marker.tolist() != list(T50416_MARKER)
            or state["ngp2_head_kind"].item() != 2 or weights.dtype != torch.float32
            or weights.shape != (T50416_ROWS, hidden) or factor != ("psqt_shared" in state)
            or any(k.startswith("sigma_head.") for k in state)):
        raise ValueError("Invalid T50416 state or marker")
    if config is not None:
        required = dict(t50416_layout=layout(hidden, factor), hidden=hidden, king_factorizer=factor,
                        king_map=state["king_map"].tolist(), sparse_features=True, pp3wide=True,
                        psqt_buckets=8, buckets=8, head_kind="stack-dual-skip", arch="paired-stack")
        if config.get("format") is not None or config.get("sigma_head") or any(
                config.get(k) != v for k,v in required.items()):
            raise ValueError("Invalid T50416 checkpoint contract")


def sha(path):
    with open(path, "rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def input_hashes(args, *datasets):
    paths = set()
    for data in datasets:
        if data is not None:
            paths.update(getattr(data, "paths", ()) or getattr(data, "source_paths", ()))
    for key in ("binpack_manifest", "binpack_conflicts", "record_counts"):
        if getattr(args, key, None):
            paths.add(getattr(args, key))
    if getattr(args, "binpack_command", None):
        exe = shutil.which(args.binpack_command)
        if not exe:
            raise ValueError("T50416 converter not found")
        paths.add(exe)
    if not paths:
        raise ValueError("No T50416 input files to bind")
    return {path: sha(path) for path in sorted({str(Path(p).resolve()) for p in paths})}


def optimizer_names(model, optimizer):
    names = {id(p): name for name, p in model.named_parameters()}
    order = [[names[id(p)] for p in group["params"]] for group in optimizer.param_groups]
    flat = [name for group in order for name in group]
    if sorted(flat) != sorted(names.values()):
        raise ValueError("Missing or duplicate optimizer entry")
    return order


def validate_resume(checkpoint, model, optimizer, args, steps):
    check_state(checkpoint["model"], checkpoint["config"])
    cfg = checkpoint["config"]
    for key in ("t50416_layout", "optimizer_names", "input_sha256"):
        if cfg.get(key) != getattr(args, key):
            raise ValueError("T50416 resume mismatch " + key)
    current = model.state_dict()
    state = checkpoint["model"]
    if (current.keys() != state.keys() or any(v.dtype != state[k].dtype or v.shape != state[k].shape
                                             for k,v in current.items())):
        raise ValueError("T50416 model shape or dtype mismatch")
    actual = checkpoint["optimizer"]
    groups = actual["param_groups"]
    if [g["params"] for g in groups] != [g["params"] for g in optimizer.state_dict()["param_groups"]]:
        raise ValueError("Changed optimizer slot ordering")
    epoch = checkpoint["epoch"]
    if not (0 < epoch <= args.epochs and checkpoint["step"] == epoch * steps
            and len(checkpoint["history"]) == epoch and checkpoint["history"][-1]["step"] == checkpoint["step"]):
        raise ValueError("Invalid T50416 continuation step")
    for group, target in zip(groups, optimizer.param_groups):
        for key in ("betas", "eps", "weight_decay", "amsgrad", "maximize", "fused"):
            if group.get(key) != target.get(key):
                raise ValueError("Changed optimizer " + key)
        for index, param in zip(group["params"], target["params"]):
            slot = actual["state"].get(index, {})
            if (set(slot) != {"exp_avg", "exp_avg_sq", "step"} or slot["step"].item() != checkpoint["step"]
                    or any(slot[k].shape != param.shape or slot[k].dtype != param.dtype
                           for k in ("exp_avg", "exp_avg_sq"))):
                raise ValueError("Invalid T50416 AdamW slot")
    weights = state["t50416_weights"]
    if weights.abs().max() > T50416_LIMIT / T50416_Q:
        raise ValueError("Unclipped T50416 resume weights")
    check_finite(state, actual)


def check_finite(state, optimizer):
    values = list(state.values()) + [v for slot in optimizer["state"].values() for v in slot.values()]
    if any(not torch.isfinite(v).all() for v in values if torch.is_tensor(v) and v.is_floating_point()):
        raise RuntimeError("Non-finite model or AdamW state")


def _sync(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _manifest(path):
    with path.open("rb") as stream:
        prefix = stream.read(4096).lstrip()
        while not prefix and (chunk := stream.read(4096)):
            prefix = chunk.lstrip()
        if not prefix.startswith(b"{"):
            return None
        stream.seek(0)
        receipt = json.load(stream)
    name = receipt["generation"]
    if Path(name).name != name or not name.startswith("t50416-"):
        raise ValueError("Invalid generation name")
    return receipt


@contextmanager
def _open_checkpoint(path):
    receipt = _manifest(path)
    if receipt is None:
        yield path, None
        return
    while True:
        folder = path.parent / receipt["generation"]
        try:
            for member in ("net.nnue", "net.nnue.json"):
                if sha(folder / member) != receipt["sha256"][member]:
                    raise ValueError("Generation hash mismatch " + member)
            state = (folder / "state.pt").open("rb")
            break
        except FileNotFoundError:
            current = _manifest(path)
            if current is None or current["generation"] == receipt["generation"]:
                raise
            receipt = current
    # Hash and deserialize the same open file even if publication unlinks it.
    with state:
        if hashlib.file_digest(state, "sha256").hexdigest() != receipt["sha256"]["state.pt"]:
            raise ValueError("Generation hash mismatch state.pt")
        state.seek(0)
        yield state, receipt


def resolve(path):
    """Return a verified path snapshot. Use load_checkpoint for a live manifest."""
    with _open_checkpoint(Path(path)) as (pt, receipt):
        return Path(pt.name) if receipt is not None else pt


def load_checkpoint(path, device):
    with _open_checkpoint(Path(path)) as (pt, receipt):
        state = torch.load(pt, map_location=device, weights_only=True)
    if receipt is not None and (not state.get("config", {}).get("t50416")
                                or any(state[k] != receipt[k] for k in ("epoch", "step"))):
        raise ValueError("Generation epoch or step mismatch")
    return state


def publish(out, stem, checkpoint, export, panels=None):
    from trainer.ngp2_refeval import NGP2Network
    check_state(checkpoint["model"], checkpoint["config"])
    check_finite(checkpoint["model"], checkpoint["optimizer"])
    manifest = out / (stem + ".json")
    previous = None
    if manifest.exists():
        with _open_checkpoint(manifest) as (_, receipt):
            if receipt is None:
                raise ValueError("Refusing to replace a non-manifest checkpoint")
            previous = out / receipt["generation"]
    folder = out / ("t50416-" + stem + "-" + uuid.uuid4().hex)
    folder.mkdir()
    pending = folder / "manifest.tmp"
    installed = False
    try:
        pt, net = folder / "state.pt", folder / "net.nnue"
        torch.save(checkpoint, pt)
        staged = torch.load(pt, map_location="cpu", weights_only=True)
        check_state(staged["model"], staged["config"])
        export(staged["model"], net)
        loaded = NGP2Network(net)
        descriptor = json.loads(Path(str(net) + ".json").read_text())
        if (loaded.version != 4 or loaded.hidden != staged["config"]["hidden"]
                or descriptor["proof"] != loaded.proof or descriptor["rows_sha256"] != T50416_SHA256):
            raise ValueError("T50416 staged export mismatch")
        if panels:
            import numpy as np
            from trainer.ngnp import RECORD_DTYPE
            for source, (raw, expected) in panels.items():
                records = np.frombuffer(raw, dtype=RECORD_DTYPE)
                for i, (record, value) in enumerate(zip(records, expected, strict=True)):
                    score = loaded.evaluate_record(record)
                    if score != value:
                        raise ValueError(f"T50416 {source} holdout {i}: exported {score}, expected {value}")
        receipt = dict(generation=folder.name, step=staged["step"], epoch=staged["epoch"],
                       sha256={p.name: sha(p) for p in folder.iterdir()})
        for p in folder.iterdir():
            _sync(p)
        pending.write_text(json.dumps(receipt, sort_keys=True) + "\n")
        _sync(pending)
        _sync(folder)
        _sync(out)
        pending.replace(manifest)
        installed = True
        _sync(out)
    finally:
        if not installed:
            shutil.rmtree(folder)
    if previous and previous.name.startswith("t50416-" + stem + "-"):
        for member in ("state.pt", "net.nnue", "net.nnue.json"):
            (previous / member).unlink()
        previous.rmdir()

"""Split NGP2 king buckets without changing the starting evaluation."""

import argparse
from pathlib import Path

import torch

from trainer.king_buckets import load_map, validate_map
from trainer.ngp2_wire import MAX_KING_BUCKETS


def expand_kings(checkpoint, target):
    state = checkpoint["model"]
    config = checkpoint["config"]
    if "ngp2_head_kind" not in state or state["king_map"].dtype != torch.int64:
        raise ValueError("Expected an NGP2 checkpoint with an int64 king map")
    old = validate_map(state["king_map"], MAX_KING_BUCKETS)
    if old != validate_map(config["king_map"], MAX_KING_BUCKETS):
        raise ValueError("Model and config king maps differ")
    new = load_map(target, MAX_KING_BUCKETS)
    count = max(old) + 1
    parents = [None] * (max(new) + 1)
    for parent, child in zip(old, new):
        if parents[child] not in (None, parent):
            raise ValueError("Target king map merges different parent buckets")
        parents[child] = parent
    if None in parents or len(parents) <= count:
        raise ValueError("Target must expand the bucket count with contiguous IDs")

    # Copy the learned bucket rows directly. Shared rows are added only at
    # evaluation/export, and pawn-pair features have no bucket dimension.
    expanded = dict(state)
    expanded["king_map"] = state["king_map"].new_tensor(new)
    for name in ("w1", "psqt"):
        if name == "psqt" and name not in state:
            continue
        rows = state[name]
        if rows.ndim != 2 or rows.shape[0] != count * 768:
            raise ValueError(f"Expected {count * 768} rows for {name}")
        expanded[name] = rows.reshape(count, 768, -1)[parents].flatten(0, 1)

    result = dict(checkpoint)
    result.pop("optimizer", None)
    result["model"] = expanded
    result["config"] = dict(config, king_map=list(new), kb_map=target)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("target", help="Refined king map name or JSON path")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    checkpoint = torch.load(args.source, map_location="cpu", weights_only=True)
    expanded = expand_kings(checkpoint, args.target)
    with args.output.open("xb") as stream:
        torch.save(expanded, stream)


if __name__ == "__main__":
    main()

"""Bounded per-step timing and canonical byte receipts, separate from checkpoints."""
import hashlib
import json
from time import perf_counter

import torch


class StepTrace:
    def __init__(self, device, steps, audit):
        self.device, self.steps, self.audit = device, steps, audit
        self.events, self.batches = [], []
        self.index = 0
        self.start = perf_counter()

    def mark(self, name):
        if self.index < self.steps:
            event = None
            if self.device.type == "cuda":
                event = torch.cuda.Event(enable_timing=True)
                event.record()
            self.events.append((self.index, name, perf_counter(), event))

    def raw(self, rows):
        self.mark("prefetch_wait")
        if self.audit:
            self.batches.append(hashlib.sha256(len(rows).to_bytes(4, "little") + rows.tobytes()).hexdigest())
            self.mark("batch_hash")

    def flush(self, path, epoch, validation, save):
        if self.events and self.device.type == "cuda":
            torch.cuda.synchronize()
        stages = []
        for (i, _, start, a), (j, name, end, b) in zip(self.events, self.events[1:]):
            if i == j:
                stages.append((i, name, (end-start)*1000, a.elapsed_time(b) if a is not None else None))
        with path.open("a") as stream:
            print(json.dumps(dict(epoch=epoch, wall_seconds=perf_counter()-self.start,
                                  validation_seconds=validation, save_seconds=save,
                                  stages_step_name_host_ms_device_ms=stages,
                                  canonical_sha256=self.batches)), file=stream)

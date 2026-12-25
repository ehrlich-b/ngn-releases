"""Bounded, ordered block reads in spawned CPU processes."""

from collections import deque
from concurrent.futures import Future
from contextlib import ExitStack
from dataclasses import dataclass
import multiprocessing as mp
from multiprocessing.connection import wait
from multiprocessing.shared_memory import SharedMemory
import traceback
from typing import Callable

import numpy as np


@dataclass
class BlockRead:
    source: object
    start: int
    end: int
    dtype: np.dtype
    decode: Callable
    options: tuple
    shuffle_rows: int = 0

    def read(self):
        if isinstance(self.source, str):
            # Map only this window so a long run cannot accumulate mapped
            # corpus pages in the feeder processes' resident sets.
            rows = np.memmap(self.source, dtype=self.dtype, mode="r",
                             offset=self.start * self.dtype.itemsize,
                             shape=(self.end - self.start,))
            return self.decode(rows, 0, len(rows), *self.options)
        return self.decode(self.source, self.start, self.end, *self.options)


def _store_rows(slot, records, shuffle_rows, order_offset):
    output = np.ndarray(len(records), dtype=records.dtype, buffer=slot.buf)
    if shuffle_rows:
        if shuffle_rows != len(records):
            raise ValueError("Shuffled block has an unexpected number of records")
        order = np.ndarray(shuffle_rows, dtype=np.intp, buffer=slot.buf, offset=order_offset)
        np.take(records, order, out=output, mode="clip")
    else:
        output[:] = records


def _worker(pipe):
    with pipe:
        pipe.send(None)
        while (task := pipe.recv()) is not None:
            job, name, order_offset = task
            try:
                records = job.read()
                slot = SharedMemory(name=name)
                try:
                    _store_rows(slot, records, job.shuffle_rows, order_offset)
                finally:
                    slot.close()
            except Exception:
                pipe.send((None, traceback.format_exc()))
            else:
                pipe.send((len(records), None))


def _release_slot(slot):
    slot.close()
    slot.unlink()


class BatchFeeder:
    def __init__(self, workers):
        self.workers = workers
        # Spawn inherits affinity without forking an initialized Torch/CUDA
        # runtime. Pipes carry only block descriptors and completion messages.
        self.context = mp.get_context("spawn")
        self.processes = {}
        self.idle = deque()
        self.running = {}
        self.failed = False

    def __enter__(self):
        try:
            self._start()
        except BaseException:
            self._shutdown(terminate=True)
            raise
        return self

    def __exit__(self, exc_type, *_):
        if exc_type is None and not self.failed:
            while self.running:
                self._collect()
        else:
            self.failed = True
        self._shutdown(terminate=exc_type is not None)

    def _shutdown(self, *, terminate):
        processes = self.processes
        self.processes = {}
        for pipe, process in processes.items():
            try:
                if process.exitcode is None:
                    if terminate:
                        process.terminate()
                    else:
                        pipe.send(None)
            except (EOFError, BrokenPipeError, ProcessLookupError):
                pass  # Report a concurrent exit after joining all workers.
            finally:
                pipe.close()
        for process in processes.values():
            process.join()
        if not terminate:
            for process in processes.values():
                if process.exitcode != 0:
                    raise RuntimeError(f"Batch feeder worker {process.pid} exited with code {process.exitcode}")

    def _start(self):
        for _ in range(self.workers):
            parent, child = self.context.Pipe()
            process = self.context.Process(target=_worker, args=(child,))
            try:
                process.start()
            except BaseException:
                parent.close()
                raise
            finally:
                child.close()
            self.processes[parent] = process

        starting = set(self.processes)
        sentinels = {process.sentinel: process for process in self.processes.values()}
        while starting:
            for ready in wait([*sentinels, *starting]):
                if ready in sentinels:
                    self._crash(sentinels[ready])
                try:
                    ready.recv()
                except (EOFError, OSError):
                    self._crash(self.processes[ready])
                starting.remove(ready)
                self.idle.append(ready)

    def _crash(self, process):
        self.failed = True
        self._shutdown(terminate=True)
        raise RuntimeError(f"Batch feeder worker {process.pid} exited unexpectedly ({process.exitcode})")

    def _collect(self):
        sentinels = {process.sentinel: process for process in self.processes.values()}
        for ready in wait([*sentinels, *self.running]):
            if ready in sentinels:
                self._crash(sentinels[ready])
            try:
                count, error = ready.recv()
            except (EOFError, OSError):
                self._crash(self.processes[ready])
            future = self.running.pop(ready)
            self.idle.append(ready)
            if error is None:
                future.set_result(count)
            else:
                future.set_exception(RuntimeError(f"Batch feeder could not read a block:\n{error}"))

    def _submit(self, job, slot, order_offset):
        if self.failed:
            raise RuntimeError("The batch feeder has stopped")
        if not self.processes:
            self._start()
        if not self.idle:
            self._collect()
        pipe = self.idle.popleft()
        future = Future()
        try:
            pipe.send((job, slot.name, order_offset))
        except (EOFError, OSError):
            self._crash(self.processes[pipe])
        self.running[pipe] = future
        return future

    def _wait(self, future):
        while not future.done():
            self._collect()

    def blocks(self, jobs, max_rows, dtype, *, shuffle_rng=None):
        """Yield (block ID, records) in request order, using bounded shared slots."""
        jobs = iter(jobs)
        pending = deque()
        order_offset = max_rows * dtype.itemsize
        slot_bytes = order_offset
        if shuffle_rng is not None:
            slot_bytes += max_rows * np.dtype(np.intp).itemsize
        with ExitStack() as cleanup:
            def submit(slot=None):
                item = next(jobs, None)
                if item is None:
                    return False
                key, job = item
                future = None
                if job is not None:
                    if slot is None:
                        slot = SharedMemory(create=True, size=slot_bytes)
                        cleanup.callback(_release_slot, slot)
                    if job.shuffle_rows:
                        # Only the parent advances the stream's RNG. The worker
                        # gathers canonical rows into this slot in that order.
                        order = np.ndarray(job.shuffle_rows, dtype=np.intp, buffer=slot.buf, offset=order_offset)
                        order[:] = np.arange(job.shuffle_rows)
                        shuffle_rng.shuffle(order)
                    future = self._submit(job, slot, order_offset)
                pending.append((key, future, slot))
                return True

            try:
                for _ in range(self.workers):
                    if not submit():
                        break
                while pending:
                    key, future, slot = pending[0]
                    records = None
                    if future is not None:
                        self._wait(future)
                        # Let yielded batches outlive reuse of this slot.
                        records = np.ndarray(future.result(), dtype=dtype, buffer=slot.buf).copy()
                    pending.popleft()
                    submit(slot)
                    yield key, records
            finally:
                # A consumer can stop mid-block. Drain its writes before
                # unlinking the slots, including when sources are interleaved.
                for _, future, _ in pending:
                    if future is not None and not self.failed:
                        self._wait(future)

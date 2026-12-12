"""Generation limits, deadlines and cancellation."""
import asyncio
import math
import threading
import time
from contextlib import suppress
from dataclasses import dataclass, field

from faq_ai.models import AppError


@dataclass(frozen=True)
class CallControl:
    cancelled: threading.Event = field(default_factory=threading.Event)
    deadline: float | None = None  # time.monotonic(), never wall-clock time

    def __post_init__(self):
        if self.deadline is not None and not math.isfinite(self.deadline):
            raise ValueError("Deadline must be finite or None")

    def check(self):
        if self.cancelled.is_set():
            raise AppError("generation_cancelled", "Generation was cancelled.")
        if self.deadline is not None and time.monotonic() >= self.deadline:
            raise AppError("generation_timeout", "Generation deadline expired.")


@dataclass(frozen=True)
class GenerationResult:
    value: object
    queue_ms: float
    inference_ms: float


class BoundedGeneration:
    def __init__(self, concurrency=1, queue_timeout=0, timeout=60, max_queued=16):
        if (type(concurrency) is not int or concurrency < 1 or type(max_queued) is not int or max_queued < 0
                or not math.isfinite(queue_timeout) or queue_timeout < 0
                or not math.isfinite(timeout) or timeout <= 0):
            raise ValueError("Invalid generation limits")
        self.gate = threading.BoundedSemaphore(concurrency)
        self.waiters = threading.BoundedSemaphore(max_queued)
        self.queue_timeout, self.timeout = queue_timeout, timeout

    async def invoke(self, operation, control=None):
        started = time.monotonic()
        parent = control or CallControl()
        deadline = min(parent.deadline if parent.deadline is not None else float("inf"), started + self.timeout)
        control = CallControl(parent.cancelled, deadline)
        control.check()
        if not self.gate.acquire(blocking=False):
            if self.queue_timeout == 0 or not self.waiters.acquire(blocking=False):
                raise AppError("generation_busy", "Generation capacity is exhausted.")
            try:
                while not self.gate.acquire(blocking=False):
                    control.check()
                    if time.monotonic() - started >= self.queue_timeout:
                        raise AppError("generation_busy", "Generation capacity is exhausted.")
                    await asyncio.sleep(min(0.01, self.queue_timeout))
            finally:
                self.waiters.release()
        queued = time.monotonic()
        task = None
        try:
            control.check()
            task = asyncio.create_task(operation())
            while not task.done():
                control.check()
                await asyncio.wait({task}, timeout=min(0.05, max(deadline - time.monotonic(), 0.001)))
            control.check()
            value = await task
            return GenerationResult(value, (queued - started) * 1000,
                                    (time.monotonic() - queued) * 1000)
        finally:
            try:
                if task is not None and not task.done():
                    task.cancel()
                    with suppress(asyncio.CancelledError):
                        await task
            finally:
                self.gate.release()

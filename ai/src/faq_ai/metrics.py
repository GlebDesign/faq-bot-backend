"""Per-request stage timings. Logs contain no question, prompt, source or tenant IDs."""
import json
import logging
import time
import uuid
from contextlib import contextmanager


LOGGER = logging.getLogger("faq_ai.metrics")


class RequestMetrics:
    def __init__(self):
        self.request_id = uuid.uuid4().hex
        self.started = time.perf_counter()
        self.stages = {}

    @contextmanager
    def measure(self, name):
        started = time.perf_counter()
        try:
            yield
        finally:
            self.stages[name] = self.stages.get(name, 0) + (time.perf_counter() - started) * 1000

    def finish(self, reason, has_answer=False):
        stages = {name: round(value, 2) for name, value in self.stages.items()}
        elapsed = round((time.perf_counter() - self.started) * 1000, 2)
        LOGGER.info(json.dumps({"event": "rag_finished", "request_id": self.request_id,
                               "reason": reason, "has_answer": has_answer,
                               "stage_ms": stages, "elapsed_ms": elapsed}))
        return stages, elapsed

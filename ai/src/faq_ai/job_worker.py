"""Document and Coverage job orchestration."""

import logging
import time
from dataclasses import dataclass
from pathlib import Path

from faq_ai.index_job import CoverageJob, DeleteJob, InvalidIndexJob, decode_job, prepare_index
from faq_ai.local_knowledge import StaleJob, UnknownJob
from faq_ai.models import AppError
from faq_ai.parsers import MAX_SOURCE_BYTES, ParseError

LOG = logging.getLogger(__name__)
TRANSIENT_PARSE = {"parser_unavailable", "parse_timeout"}


@dataclass(frozen=True)
class Delivery:
    result: dict | None = None
    rejected: bool = False


class LocalOriginals:
    """Resolve originals registered by the test operator under one fixture directory."""

    def __init__(self, directory):
        self.root = Path(directory).resolve(strict=True)

    def read(self, metadata):
        if not isinstance(metadata, dict) or not isinstance(metadata.get("path"), str):
            raise UnknownJob("Original source is unavailable for this job")
        path = (self.root / metadata["path"]).resolve()
        if not path.is_relative_to(self.root) or not path.is_file():
            raise OSError("Original is missing or outside the fixture directory")
        with path.open("rb") as file:
            raw = file.read(MAX_SOURCE_BYTES + 1)
        if len(raw) > MAX_SOURCE_BYTES:
            raise ParseError("file_size_limit")
        return raw, path.suffix.lower().lstrip("."), path.name


class JobWorker:
    def __init__(self, repository, originals, backend, settings, *, coverage=None):
        self.repository = repository
        self.originals = originals
        self.backend = backend
        self.settings = settings
        self.coverage = coverage

    def handle(self, body: bytes, routing_key: str) -> Delivery:
        try:
            job = decode_job(body, routing_key)
            for attempt in range(3):
                result, source = self.repository.start_job(job)
                if result is not None:
                    return Delivery(result)
                if isinstance(job, DeleteJob):
                    return Delivery(self.repository.commit_result(job, job.completed()))
                if isinstance(job, CoverageJob) and self.coverage is None:
                    raise UnknownJob("Coverage is not configured")
                try:
                    if isinstance(job, CoverageJob):
                        result = job.completed(self.coverage.run(job, source))
                        return Delivery(self.repository.commit_result(job, result))
                    raw, kind, filename = self.originals.read(source)
                    batch = prepare_index(job, raw, kind, embeddings=self.backend.embeddings,
                                          settings=self.settings)
                except (AppError, OSError) as exc:
                    if getattr(exc, "code", None) == "knowledge_changed":
                        return Delivery()
                    permanent = isinstance(exc, ParseError) and exc.code not in TRANSIENT_PARSE
                    permanent |= getattr(exc, "code", None) in {"invalid_coverage", "embedding_dimension_mismatch"}
                    LOG.warning("job_processing_error event=%s attempt=%s error=%s", job.event_type, attempt + 1,
                                getattr(exc, "code", type(exc).__name__))
                    if permanent or attempt == 2:
                        return Delivery(self.repository.commit_result(job, job.failed()))
                    time.sleep(0.25 * (attempt + 1))
                else:
                    result = job.completed(len(batch.chunks))
                    return Delivery(self.repository.commit_result(
                        job, result, batch=batch, filename=filename, embedding_key=self.backend.embedding_key
                    ))
        except (InvalidIndexJob, UnknownJob):
            return Delivery(rejected=True)
        except StaleJob:
            return Delivery()
        raise AssertionError("Job processing did not reach a terminal outcome")

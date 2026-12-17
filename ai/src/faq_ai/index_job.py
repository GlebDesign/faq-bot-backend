"""AMQP v1 document.index messages and preparation of staged chunks."""

import json
from dataclasses import dataclass
from typing import Annotated, Literal

from pydantic import BaseModel, ConfigDict, Field, field_validator

from faq_ai.config import Settings
from faq_ai.embeddings import BoundedEmbeddings
from faq_ai.models import AppError
from faq_ai.parsers import chunks_for, parse_bytes, parse_isolated

MAX_JOB_BYTES = 16_384
MAX_INT64 = (1 << 63) - 1
UUIDText = Annotated[str, Field(
    min_length=36, max_length=36,
    pattern=r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$",
)]
CorrelationID = Annotated[str, Field(min_length=1, max_length=128)]
Version = Annotated[int, Field(ge=1, le=MAX_INT64)]


class InvalidIndexJob(ValueError):
    pass


def _unique_fields(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise InvalidIndexJob("Duplicate field in document.index message")
        result[key] = value
    return result


class Job(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    schema_version: int = Field(ge=1, le=1)
    event_type: str
    job_id: UUIDText
    operation_id: UUIDText
    account_id: UUIDText
    agent_id: UUIDText
    knowledge_revision: Version
    request_id: CorrelationID
    trace_id: CorrelationID
    attempt: int = Field(ge=1, le=100)

    @field_validator("request_id", "trace_id")
    @classmethod
    def valid_correlation_id(cls, value: str) -> str:
        if "\x00" in value or any(0xD800 <= ord(char) <= 0xDFFF for char in value):
            raise ValueError("Invalid character in correlation ID")
        return value

    @classmethod
    def decode(cls, body: bytes, routing_key: str) -> "Job":
        if not 0 < len(body) <= MAX_JOB_BYTES:
            raise InvalidIndexJob("Unexpected route or message size")
        try:
            data = json.loads(body.decode("utf-8"), object_pairs_hook=_unique_fields)
            if not isinstance(data, dict) or data.get("event_type") != routing_key:
                raise InvalidIndexJob("Unexpected route")
            return cls.model_validate(data)
        except (ValueError, RecursionError):
            raise InvalidIndexJob("Invalid AMQP v1 job message") from None

    def _result(self, status, **fields):
        return dict(self.model_dump(), event_type=f"{self.event_type}.{status}", status=status, **fields)

    def failed(self, code="processing_failed"):
        return self._result("failed", error_code=code)


class IndexJob(Job):
    event_type: Literal["document.index", "document.reindex"]
    document_id: UUIDText
    document_version: Version

    def completed(self, chunks_indexed: int) -> dict:
        if type(chunks_indexed) is not int or not 0 <= chunks_indexed <= MAX_INT64:
            raise ValueError("Invalid chunk count")
        return self._result("completed", chunks_indexed=chunks_indexed)


class DeleteJob(Job):
    event_type: Literal["document.delete"]
    document_id: UUIDText
    document_version: Version

    def completed(self):
        return self._result("completed")

    def failed(self, code="delete_failed"):
        return self._result("failed", error_code=code)


class CoverageJob(Job):
    event_type: Literal["coverage.run"]
    coverage_run_id: UUIDText

    def completed(self, items):
        if len(items) != 10:
            raise ValueError("Coverage must contain ten items")
        return self._result("completed", results=[
            {"question": item["question"], "has_answer": item["covered"], "answer": item["answer"]}
            for item in items
        ])


JOB_TYPES = {"document.index": IndexJob, "document.reindex": IndexJob,
             "document.delete": DeleteJob, "coverage.run": CoverageJob}


def decode_job(body: bytes, routing_key: str) -> Job:
    job_type = JOB_TYPES.get(routing_key)
    if job_type is None:
        raise InvalidIndexJob("Unsupported job route")
    return job_type.decode(body, routing_key)


@dataclass(frozen=True)
class PreparedIndex:
    job: IndexJob
    chunks: list[dict]
    vectors: list[list[float]]


def prepare_index(job: IndexJob, raw: bytes, kind: str, *,
                  embeddings: BoundedEmbeddings, settings: Settings) -> PreparedIndex:
    """Prepare chunks from the original already resolved and authorized by the caller."""
    sections = parse_isolated(raw, kind) if kind in {"pdf", "docx"} else parse_bytes(raw, kind)
    chunks = chunks_for(sections, job.document_id.lower(), job.document_version,
                        settings.chunk_size, settings.chunk_overlap)
    vectors = embeddings.embed_documents([chunk["content"] for chunk in chunks])
    dimensions = {len(vector) for vector in vectors}
    if len(dimensions) != 1 or (settings.embedding_dimension is not None
                                and dimensions != {settings.embedding_dimension}):
        raise AppError("embedding_dimension_mismatch", "Embedding dimensions do not match the index.")
    return PreparedIndex(job, chunks, vectors)

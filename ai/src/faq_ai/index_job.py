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


class IndexJob(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    schema_version: int = Field(ge=1, le=1)
    event_type: Literal["document.index"]
    job_id: UUIDText
    operation_id: UUIDText
    account_id: UUIDText
    agent_id: UUIDText
    document_id: UUIDText
    document_version: Version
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
    def decode(cls, body: bytes, routing_key: str) -> "IndexJob":
        if routing_key != "document.index" or not 0 < len(body) <= MAX_JOB_BYTES:
            raise InvalidIndexJob("Unexpected route or message size")
        try:
            data = json.loads(body.decode("utf-8"), object_pairs_hook=_unique_fields)
            return cls.model_validate(data)
        except (ValueError, RecursionError):
            raise InvalidIndexJob("Invalid AMQP v1 document.index message") from None

    def completed(self, chunks_indexed: int) -> dict:
        if type(chunks_indexed) is not int or not 0 <= chunks_indexed <= MAX_INT64:
            raise ValueError("Invalid chunk count")
        return dict(self.model_dump(), event_type="document.index.completed",
                    status="completed", chunks_indexed=chunks_indexed)

    def failed(self) -> dict:
        return dict(self.model_dump(), event_type="document.index.failed",
                    status="failed", error_code="processing_failed")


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

import json
from pathlib import Path

import pytest

from faq_ai.config import Settings
from faq_ai.embeddings import BoundedEmbeddings
from faq_ai.index_job import IndexJob, InvalidIndexJob, MAX_JOB_BYTES, prepare_index
from faq_ai.models import AppError
from faq_ai.parsers import ParseError
from test_parsers import pdf


CONTRACTS = Path(__file__).resolve().parents[2] / "contracts" / "amqp"
FIXTURES = {
    item["name"]: item["message"]
    for item in json.loads((CONTRACTS / "fixtures-v1.json").read_text(encoding="utf-8"))
    if item["valid"]
}


def decode(**updates):
    body = dict(FIXTURES["document.index"], **updates)
    return IndexJob.decode(json.dumps(body).encode("utf-8"), "document.index")


def test_matches_go_index_and_result_fixtures():
    job = decode()
    assert job.model_dump() == FIXTURES["document.index"]
    assert job.completed(0) == FIXTURES["document.index.completed"]
    assert job.failed() == FIXTURES["document.index.failed"]
    assert decode(request_id=" keep spaces ").completed(2)["request_id"] == " keep spaces "


@pytest.mark.parametrize("changes", [
    {"schema_version": 2}, {"schema_version": True}, {"attempt": 1.0}, {"attempt": "1"},
    {"attempt": 101}, {"document_version": 0}, {"knowledge_revision": 1 << 63},
    {"account_id": "not-a-uuid"}, {"agent_id": None}, {"event_type": "document.reindex"},
    {"status": "completed"}, {"storage_key": "unexpected"},
    {"request_id": "\x00"}, {"trace_id": "\ud800"},
])
def test_rejects_noncanonical_jobs(changes):
    with pytest.raises(InvalidIndexJob):
        decode(**changes)


def test_rejects_bad_wire_messages():
    body = dict(FIXTURES["document.index"])
    del body["document_id"]
    duplicate = json.dumps(FIXTURES["document.index"]).replace(
        '"attempt": 1', '"attempt": 1, "attempt": 2"'
    ).encode()
    for invalid in (b"{}", b"\xff", json.dumps(body).encode(), duplicate, b"x" * (MAX_JOB_BYTES + 1)):
        with pytest.raises(InvalidIndexJob):
            IndexJob.decode(invalid, "document.index")
    with pytest.raises(InvalidIndexJob):
        IndexJob.decode(json.dumps(FIXTURES["document.index"]).encode(), "document.delete")


class EncoderStub:
    def __init__(self):
        self.calls = []

    def embed_documents(self, texts):
        self.calls.extend(texts)
        return [[3, 4] for _ in texts]


def test_prepares_versioned_chunks_with_page_and_embeddings():
    encoder = EncoderStub()
    embeddings = BoundedEmbeddings(encoder, dimension=2)
    raw = pdf("Delivery costs 500 rubles.")
    first = prepare_index(decode(), raw, "pdf", embeddings=embeddings, settings=Settings())
    retry = prepare_index(decode(attempt=2), raw, "pdf", embeddings=embeddings, settings=Settings())
    updated = prepare_index(decode(document_version=2), raw, "pdf", embeddings=embeddings, settings=Settings())
    assert first.job.account_id == FIXTURES["document.index"]["account_id"]
    assert first.chunks == retry.chunks and first.vectors == retry.vectors == [[0.6, 0.8]]
    assert first.chunks[0]["chunk_id"] != updated.chunks[0]["chunk_id"]
    assert first.chunks[0]["page"] == 1
    assert "500" in first.chunks[0]["content"] and "500" in encoder.calls[0]


def test_parse_error_precedes_embedding_and_bad_vectors_abort_preparation():
    encoder = EncoderStub()
    with pytest.raises(ParseError, match="corrupt_docx"):
        prepare_index(decode(), b"broken", "docx", embeddings=BoundedEmbeddings(encoder, dimension=2),
                      settings=Settings())
    assert not encoder.calls
    with pytest.raises(AppError) as error:
        prepare_index(decode(), b"Delivery costs 500 rubles.", "txt",
                      embeddings=BoundedEmbeddings(encoder, dimension=3), settings=Settings())
    assert error.value.code == "embedding_dimension_mismatch"

def test_rejects_mixed_dimensions_across_embedding_batches():
    class VariableDimensionEncoder:
        def embed_documents(self, texts):
            return [[1, 0] if "First" in text else [1, 0, 0] for text in texts]

    embeddings = BoundedEmbeddings(VariableDimensionEncoder(), batch=1)
    with pytest.raises(AppError) as error:
        prepare_index(decode(), b"First section.\n\nSecond section.", "txt",
                      embeddings=embeddings, settings=Settings())
    assert error.value.code == "embedding_dimension_mismatch"

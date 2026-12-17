import json
from pathlib import Path
from urllib.parse import parse_qs

import httpx
import pytest

from faq_ai.amqp_worker import declare_document_queues
from faq_ai.backend_knowledge import BackendKnowledge
from faq_ai.backend_worker import BackendIndexWorker, IndexJournal
from faq_ai.backends import demo_backend
from faq_ai.config import Settings
from faq_ai.index_job import decode_job
from faq_ai.models import AppError, Scope
from faq_ai.parsers import MAX_SOURCE_BYTES, ParseError
from faq_ai.worker_api import CHUNK_FIELDS, WorkerAPI, WorkerAPIUnavailable


FIXTURES = Path(__file__).resolve().parents[2] / "contracts/amqp/fixtures-v1.json"


def fixture_job(event):
    fixtures = json.loads(FIXTURES.read_text(encoding="utf-8"))
    fields = next(item["message"] for item in fixtures if item["name"] == "document.index")
    if event == "document.reindex":
        fields = dict(fields, event_type=event, document_version=2)
    return decode_job(json.dumps(fields).encode(), event)


@pytest.fixture
def worker_client(tmp_path, monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[1] / "scripts"))
    from verify_grpc import make_test_certs

    tls = tmp_path / "tls"
    make_test_certs(tls, client_identity="faq-index-worker.internal")
    client = WorkerAPI("https://worker.example", tls)
    try:
        yield client
    finally:
        client.close()


def bind_transport(api, handler):
    api.client.close()
    api.client = httpx.Client(base_url="https://worker.example", transport=httpx.MockTransport(handler))


def deliver(worker, job):
    return worker.handle(job.model_dump_json().encode(), job.event_type)


@pytest.mark.parametrize("event", ["document.index", "document.reindex"])
def test_go_authorizes_and_registers_before_completion(tmp_path, worker_client, event):
    item = fixture_job(event)
    observed = []
    expected_params = {key: [str(value)] for key, value in item.model_dump(
        exclude={"schema_version", "job_id"}
    ).items()}

    def request(req):
        observed.append(req.method)
        assert parse_qs(req.url.query.decode()) == expected_params
        prefix = f"/internal/v1/document-jobs/{item.job_id}"
        if req.method == "GET":
            assert req.url.path == prefix + "/original"
            return httpx.Response(200, content="Доставка стоит 500 рублей.".encode(),
                                  headers={"Content-Type": "text/plain; charset=utf-8",
                                           "Content-Disposition": 'attachment; filename="original.docx"'})
        assert req.url.path == prefix + "/chunks"
        chunks = json.loads(req.content)
        assert chunks and set(chunks[0]) == set(CHUNK_FIELDS)
        assert chunks[0]["number"] == 0
        assert chunks[0]["content"] == "Доставка стоит 500 рублей."
        return httpx.Response(204)

    bind_transport(worker_client, request)
    journal_path = tmp_path / "ai.sqlite3"
    backend = demo_backend()
    first = BackendIndexWorker(worker_client, IndexJournal(journal_path), backend, Settings())
    assert deliver(first, item).result == item.completed(1)
    assert observed == ["GET", "PUT"]

    # Create a new journal handle as a restarted process would. Go may now reject GET for this job.
    restarted = BackendIndexWorker(worker_client, IndexJournal(journal_path), backend, Settings())
    assert deliver(restarted, item).result == item.completed(1)
    assert observed == ["GET", "PUT"]
    wrong_scope = item.model_copy(update={"agent_id": "00000000-0000-4000-8000-000000000044"})
    assert deliver(restarted, wrong_scope).rejected
    assert observed == ["GET", "PUT"]


def test_registration_outage_preserves_prepared_data(tmp_path, worker_client):
    item = fixture_job("document.index")
    original_reads, registrations = [], []

    def request(req):
        if req.method == "GET":
            original_reads.append(req)
            return httpx.Response(200, content=b"Delivery costs 500.",
                                  headers={"Content-Type": "text/plain"})
        registrations.append(req.content)
        return httpx.Response(503 if len(registrations) == 1 else 204)

    bind_transport(worker_client, request)
    journal_path = tmp_path / "ai.sqlite3"
    worker = BackendIndexWorker(worker_client, IndexJournal(journal_path), demo_backend(), Settings())
    with pytest.raises(WorkerAPIUnavailable):
        deliver(worker, item)
    prepared, receipt = worker.journal.load(item)
    assert prepared["vectors"] and receipt is None

    restarted = BackendIndexWorker(worker_client, IndexJournal(journal_path), demo_backend(), Settings())
    assert deliver(restarted, item).result == item.completed(1)
    assert len(original_reads) == 1 and len(registrations) == 2 and registrations[0] == registrations[1]


@pytest.mark.parametrize("changed", [False, True])
def test_go_rejects_stale_or_unknown_job(tmp_path, worker_client, changed):
    item = fixture_job("document.index")

    def request(req):
        if changed and req.method == "GET":
            return httpx.Response(200, content=b"Delivery costs 500.",
                                  headers={"Content-Type": "text/plain"})
        return httpx.Response(404)

    bind_transport(worker_client, request)
    worker = BackendIndexWorker(worker_client, IndexJournal(tmp_path / "ai.sqlite3"), demo_backend(), Settings())
    delivery = deliver(worker, item)
    assert delivery.rejected and delivery.result is None
    assert worker.journal.load(item)[1] is None


def test_trust_settings_reject_plain_http(tmp_path):
    with pytest.raises(ValueError, match="HTTPS"):
        WorkerAPI("http://worker.example", tmp_path)


def test_snapshot_uses_only_go_ready_index_from_same_scope(tmp_path, worker_client, monkeypatch):
    item = fixture_job("document.index")
    scope = Scope(account_id=item.account_id, agent_id=item.agent_id)
    bind_transport(worker_client, lambda req: httpx.Response(
        200, content=b"Delivery costs 500.", headers={"Content-Type": "text/plain"}
    ) if req.method == "GET" else httpx.Response(204))
    journal = IndexJournal(tmp_path / "ai.sqlite3")
    worker = BackendIndexWorker(worker_client, journal, demo_backend(), Settings())
    assert deliver(worker, item).result == item.completed(1)
    prepared, _ = journal.load(item)
    chunk_id = prepared["chunks"][0]["chunk_id"]
    reader = BackendKnowledge(journal, "unused")
    entry = (item.document_id, item.document_version, "Delivery", item.job_id, item.attempt, [chunk_id])
    manifest = [entry]
    monkeypatch.setattr(reader, "_manifest", lambda _: (item.knowledge_revision, manifest.copy()))
    revision, chunks = reader.snapshot(scope)
    assert [chunk["chunk_id"] for chunk in chunks] == [chunk_id]
    assert reader.snapshot_is_current(scope, revision, chunks)

    other_scope = Scope(account_id=item.account_id, agent_id="00000000-0000-4000-8000-000000000044")
    with pytest.raises(AppError) as error:
        reader.snapshot(other_scope)
    assert error.value.code == "stale_index"

    manifest.clear()  # Go can remove a document without advancing the active revision.
    assert not reader.snapshot_is_current(scope, revision, chunks)
    assert reader.snapshot(scope) == (revision, [])


@pytest.mark.parametrize("extra", [0, 1])
def test_original_limit_matches_go_10_mib(worker_client, extra):
    item = fixture_job("document.index")
    assert MAX_SOURCE_BYTES == 10 * 1024 * 1024
    content = b"x" * (MAX_SOURCE_BYTES + extra)
    bind_transport(worker_client, lambda _: httpx.Response(
        200, content=content, headers={"Content-Type": "text/plain"}
    ))
    if extra:
        with pytest.raises(ParseError) as error:
            worker_client.read_original(item)
        assert error.value.code == "file_size_limit"
    else:
        assert worker_client.read_original(item) == (content, "txt")


def test_dead_letter_configuration_routes_both_document_events():
    from unittest.mock import Mock, call

    channel = Mock()
    declare_document_queues(channel, "index", "index.dlq")
    channel.exchange_declare.assert_called_once_with("faq.jobs", exchange_type="topic", durable=True)
    assert channel.queue_declare.call_args_list == [
        call("index.dlq", durable=True),
        call("index", durable=True, arguments={
            "x-dead-letter-exchange": "", "x-dead-letter-routing-key": "index.dlq",
        }),
    ]
    assert channel.queue_bind.call_args_list == [
        call("index", "faq.jobs", routing_key="document.index"),
        call("index", "faq.jobs", routing_key="document.reindex"),
    ]
    with pytest.raises(ValueError):
        declare_document_queues(channel, "index", "index")

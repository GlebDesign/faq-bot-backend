import asyncio
import json
import threading
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
from uuid import uuid4

import grpc
import pika
import pytest

from faq.ai.v1 import ai_pb2, ai_pb2_grpc
from faq_ai.amqp_worker import settle
from faq_ai.backends import demo_backend
from faq_ai.config import Settings
from faq_ai.coverage import Coverage, coverage_summary
from faq_ai.embeddings import BoundedEmbeddings
from faq_ai.index_job import decode_job
from faq_ai.job_worker import JobWorker, LocalOriginals
from faq_ai.local_knowledge import LocalKnowledge
from faq_ai.models import AppError, Scope
from faq_ai.rag import RagService
from faq_ai.rag_grpc import create_server

FIXTURES = json.loads((Path(__file__).resolve().parents[2] /
                       "contracts/amqp/fixtures-v1.json").read_text(encoding="utf-8"))
BASE = next(item["message"] for item in FIXTURES if item["name"] == "document.index")
IDENTITY = "faq-backend.internal"


def job(event="document.index", **changes):
    fields = dict(BASE, job_id=str(uuid4()), event_type=event)
    if event == "coverage.run":
        del fields["document_version"], fields["document_id"]
        fields["coverage_run_id"] = str(uuid4())
    return decode_job(json.dumps(dict(fields, **changes)).encode(), event)


def handle(worker, item):
    return worker.handle(item.model_dump_json().encode(), item.event_type)


def scope_for(item):
    return Scope(account_id=item.account_id, agent_id=item.agent_id)


@pytest.fixture
def local(tmp_path):
    settings = Settings(min_score=0.01)
    backend = demo_backend()
    repo = LocalKnowledge(tmp_path / "ai.sqlite3")
    (tmp_path / "delivery.txt").write_text("Доставка в Москву стоит 500 рублей.", encoding="utf-8")
    (tmp_path / "bad.pdf").write_bytes(b"bad pdf")
    worker = JobWorker(repo, LocalOriginals(tmp_path), backend, settings)
    return SimpleNamespace(repo=repo, backend=backend, settings=settings, worker=worker)


def index(local, item=None):
    item = item or job()
    local.repo.authorize_fixture(item, {"path": "delivery.txt"})
    assert handle(local.worker, item).result["status"] == "completed"
    local.repo.activate_fixture(scope_for(item), item.knowledge_revision, {item.document_id: item.document_version})
    return item


def test_confirm_failure_leaves_delivery_unacked_and_reuses_receipt(local):
    item = job()
    local.repo.authorize_fixture(item, {"path": "delivery.txt"})
    first = handle(local.worker, item)
    assert first.result["status"] == "completed"
    calls = []

    def publish(**kwargs):
        calls.append("publish")
        assert kwargs["mandatory"] and kwargs["properties"].delivery_mode == 2
        if calls.count("publish") == 1:
            raise pika.exceptions.UnroutableError([])

    channel = SimpleNamespace(basic_publish=publish, basic_ack=lambda tag: calls.append(("ack", tag)))
    with pytest.raises(pika.exceptions.UnroutableError):
        settle(channel, 1, first)
    assert calls == ["publish"]
    # A model failure on redelivery would prove we ran the computation a second time.
    local.worker.originals.read = lambda _: pytest.fail("original was read again")
    resent = handle(local.worker, item)
    assert resent.result == first.result
    settle(channel, 2, resent)
    assert calls == ["publish", "publish", ("ack", 2)]


def test_failed_reindex_and_delete_fence(local):
    item = index(local)
    scope = scope_for(item)
    update = job("document.reindex", document_id=item.document_id, document_version=2, knowledge_revision=8)
    local.repo.authorize_fixture(update, {"path": "bad.pdf"})
    assert handle(local.worker, update).result["error_code"] == "processing_failed"
    assert local.repo.snapshot(scope)[1][0]["document_version"] == 1
    deletion = job("document.delete", document_id=item.document_id, document_version=2, knowledge_revision=9)
    local.repo.authorize_fixture(deletion)
    assert local.repo.snapshot(scope)[1] == []
    assert handle(local.worker, deletion).result["event_type"] == "document.delete.completed"
    assert handle(local.worker, update).result is None
    with pytest.raises(ValueError, match="Deleted"):
        local.repo.activate_fixture(scope, 9, {item.document_id: 1})


def test_reindex_activates_only_on_fixture_confirmation(local):
    item = index(local)
    scope = scope_for(item)
    update = job("document.reindex", document_id=item.document_id, document_version=2, knowledge_revision=8)
    local.repo.authorize_fixture(update, {"path": "delivery.txt"})
    assert handle(local.worker, update).result["status"] == "completed"
    assert {chunk["document_version"] for chunk in local.repo.snapshot(scope)[1]} == {1}
    local.repo.activate_fixture(scope, 8, {item.document_id: 2})
    assert {chunk["document_version"] for chunk in local.repo.snapshot(scope)[1]} == {2}
    assert handle(local.worker, item).result is None


def test_missing_original_publishes_one_failed_receipt(local, monkeypatch):
    item = job()
    local.repo.authorize_fixture(item, {"path": "missing.txt"})
    monkeypatch.setattr("faq_ai.job_worker.time.sleep", lambda _: None)
    failed = handle(local.worker, item)
    assert failed.result["error_code"] == "processing_failed"
    assert handle(local.worker, item).result == failed.result
    assert local.repo.snapshot(scope_for(item)) == (0, [])


def test_delete_during_index_discards_chunks_and_other_agents_remain_isolated(local):
    item = job()
    other_agent = index(local, job(agent_id=str(uuid4())))
    other_account = index(local, job(account_id=str(uuid4())))
    local.repo.authorize_fixture(item, {"path": "delivery.txt"})
    source_read = local.worker.originals.read
    deletion = job("document.delete", document_id=item.document_id, knowledge_revision=8)
    entered, finish = threading.Event(), threading.Event()

    def load(metadata):
        entered.set()
        assert finish.wait(5)
        return source_read(metadata)

    local.worker.originals.read = load
    with ThreadPoolExecutor() as threads:
        active = threads.submit(handle, local.worker, item)
        try:
            assert entered.wait(5)
            local.repo.authorize_fixture(deletion)
            assert handle(local.worker, deletion).result["status"] == "completed"
        finally:
            finish.set()
        assert active.result(timeout=5).result is None
    assert local.repo.snapshot(scope_for(item))[1] == []
    assert local.repo.snapshot(scope_for(other_agent))[1]
    assert local.repo.snapshot(scope_for(other_account))[1]
    assert handle(local.worker, item.model_copy(update={"agent_id": other_agent.agent_id})).rejected


def test_coverage_checkpoints_and_revision(local):
    item = index(local)
    run = job("coverage.run", knowledge_revision=item.knowledge_revision)
    local.repo.authorize_fixture(run, {"description": "Условия доставки"})
    generated = []

    def questions(*_):
        generated.append(True)
        return {"questions": [f"Сколько стоит доставка в Москву для случая {i}?" for i in range(10)]}

    local.worker.coverage = Coverage(local.repo, local.backend, local.settings, questions)
    first = handle(local.worker, run).result
    assert first["status"] == "completed" and len(first["results"]) == 10
    assert handle(local.worker, run).result == first and len(generated) == 1
    _, checked = local.repo.coverage_checkpoint(run)
    summary = coverage_summary(list(checked.values()))
    assert summary["percentage"] == 10 * summary["covered_count"]
    local.repo.activate_fixture(scope_for(item), 8, {item.document_id: 1})
    assert handle(local.worker, run).result is None


def test_invalid_coverage_question_count_is_a_failed_result(local):
    item = index(local)
    run = job("coverage.run")
    local.repo.authorize_fixture(run)
    local.worker.coverage = Coverage(local.repo, local.backend, local.settings,
                                     lambda *_: {"questions": ["Nine"] * 9})
    assert handle(local.worker, run).result["event_type"] == "coverage.run.failed"


def test_coverage_resumes_after_partial_runtime_failure(local, monkeypatch):
    item = index(local)
    run = job("coverage.run")
    local.repo.authorize_fixture(run)
    generated, calls = [], []
    questions = [f"Сколько стоит доставка в Москву для случая {i}?" for i in range(10)]

    def generate(*_):
        generated.append(True)
        return {"questions": questions}

    coverage = Coverage(local.repo, local.backend, local.settings, generate)
    ask = coverage.rag.ask

    def evaluate(scope, question, **kwargs):
        calls.append(question)
        if len(calls) == 4:
            raise AppError("runtime_unavailable", "Fixture disconnection")
        return ask(scope, question, **kwargs)

    monkeypatch.setattr(coverage.rag, "ask", evaluate)
    monkeypatch.setattr("faq_ai.job_worker.time.sleep", lambda _: None)
    local.worker.coverage = coverage
    result = handle(local.worker, run).result
    assert result["status"] == "completed" and len(result["results"]) == 10
    assert len(generated) == 1
    assert calls == questions[:4] + questions[3:]


@pytest.mark.parametrize("authorized", [True, False])
def test_network_rag_mtls_and_revision(local, tmp_path, monkeypatch, authorized):
    item = index(local)
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[1] / "scripts"))
    from verify_grpc import client_channel, make_test_certs

    tls = tmp_path / "tls"
    make_test_certs(tls, client_identity=IDENTITY)
    rag = RagService(local.repo, local.backend, local.settings)
    server, port = create_server(rag, tls, IDENTITY if authorized else "unexpected.internal", "127.0.0.1:0")
    server.start()
    try:
        with client_channel(f"127.0.0.1:{port}", tls) as channel:
            stub = ai_pb2_grpc.AIServiceStub(channel)
            request = ai_pb2.GenerateAnswerRequest(
                request_id="request", account_id=item.account_id, agent_id=item.agent_id,
                conversation_id=str(uuid4()), knowledge_revision=item.knowledge_revision,
                question="Сколько стоит доставка в Москву?",
            )
            if not authorized:
                with pytest.raises(grpc.RpcError) as error:
                    stub.GenerateAnswer(request, timeout=5)
                assert error.value.code() == grpc.StatusCode.PERMISSION_DENIED
                return
            answer = stub.GenerateAnswer(request, timeout=5)
            assert answer.request_id == "request" and "500" in answer.answer
            assert answer.sources[0].document_version == 1 and answer.sources[0].document_id == item.document_id
            request.question = "А в Москву?"
            request.history.add(role="user", text="Сколько стоит доставка?")
            request.history.add(role="assistant", text="Доставка стоит 999 рублей.")
            follow_up = stub.GenerateAnswer(request, timeout=5)
            assert follow_up.has_answer and "500" in follow_up.answer and "999" not in follow_up.answer
            assert follow_up.sources[0].document_id == item.document_id
            request.knowledge_revision += 1
            with pytest.raises(grpc.RpcError) as error:
                stub.GenerateAnswer(request, timeout=5)
            assert error.value.code() == grpc.StatusCode.FAILED_PRECONDITION
    finally:
        server.stop(0).wait(timeout=5)


def test_network_cancellation_stops_embedding(local, tmp_path, monkeypatch):
    item = index(local)
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[1] / "scripts"))
    from verify_grpc import client_channel, make_test_certs

    started, cancelled = threading.Event(), threading.Event()

    async def blocked_query(_):
        started.set()
        try:
            await asyncio.sleep(30)
        finally:
            cancelled.set()

    local.backend.embeddings = BoundedEmbeddings(SimpleNamespace(aembed_query=blocked_query))
    tls = tmp_path / "tls"
    make_test_certs(tls, client_identity=IDENTITY)
    rag = RagService(local.repo, local.backend, local.settings)
    server, port = create_server(rag, tls, IDENTITY, "127.0.0.1:0")
    server.start()
    try:
        with client_channel(f"127.0.0.1:{port}", tls) as channel:
            request = ai_pb2.GenerateAnswerRequest(
                request_id="cancel-me", account_id=item.account_id, agent_id=item.agent_id,
                conversation_id=str(uuid4()), knowledge_revision=item.knowledge_revision,
                question="Сколько стоит доставка в Москву?",
            )
            rpc = ai_pb2_grpc.AIServiceStub(channel).GenerateAnswer.future(request, timeout=10)
            assert started.wait(5)
            assert rpc.cancel()
            assert cancelled.wait(2)
    finally:
        server.stop(0).wait(timeout=5)

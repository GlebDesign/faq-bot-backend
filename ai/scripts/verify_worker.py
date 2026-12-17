"""Verify the Python worker against RabbitMQ, Ollama and gRPC on a local fixture."""

import hashlib
import json
import os
import threading
import time
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.request import urlopen
from uuid import uuid4

import grpc
import pika

from faq.ai.v1 import ai_pb2, ai_pb2_grpc
from faq_ai.amqp_worker import serve
from faq_ai.backends import ollama_backend
from faq_ai.config import Settings
from faq_ai.coverage import Coverage, coverage_summary, ollama_question_generator
from faq_ai.index_job import decode_job
from faq_ai.job_worker import JobWorker, LocalOriginals
from faq_ai.local_knowledge import LocalKnowledge
from faq_ai.models import Scope
from faq_ai.rag import RagService
from faq_ai.rag_grpc import create_server
from verify_grpc import client_channel, make_test_certs

AI = Path(__file__).resolve().parents[1]
IDENTITY = "faq-backend.internal"


def new_job(event="document.index"):
    path = AI.parent / "contracts" / "amqp" / "fixtures-v1.json"
    fixtures = json.loads(path.read_text(encoding="utf-8"))
    message = next(item["message"] for item in fixtures if item["name"] == event)
    return decode_job(json.dumps(message).encode(), event)


def model_details(settings):
    with urlopen(f"{settings.ollama_base_url}/api/tags", timeout=5) as response:
        tags = json.load(response)["models"]
    digests = {tag["name"]: tag["digest"] for tag in tags}
    print(f"generation={settings.llm_model} digest={digests[settings.llm_model]}")
    print(f"embeddings={settings.embedding_model} digest={digests[settings.embedding_model]}")


def process_job(worker, job, amqp_url):
    tag = uuid4().hex
    with pika.BlockingConnection(pika.URLParameters(amqp_url)) as connection:
        channel = connection.channel()
        channel.exchange_declare("faq.jobs", "topic", durable=True)
        channel.exchange_declare("faq.job-results", "topic", durable=True)
        channel.exchange_declare(f"ai.verify.dlx.{tag}", "fanout", auto_delete=True)
        dead = channel.queue_declare("", exclusive=True).method.queue
        channel.queue_bind(dead, f"ai.verify.dlx.{tag}")
        jobs = channel.queue_declare(
            f"ai.verify.{tag}", auto_delete=True, arguments={"x-dead-letter-exchange": f"ai.verify.dlx.{tag}"}
        ).method.queue
        results = channel.queue_declare("", exclusive=True).method.queue
        channel.queue_bind(jobs, "faq.jobs", job.event_type)
        channel.queue_bind(results, "faq.job-results", "jobs.completed")

        stop = threading.Event()
        thread = threading.Thread(target=serve, args=(amqp_url, jobs, worker), kwargs={"stop": stop}, daemon=True)
        thread.start()

        def wait_for(queue):
            deadline = time.monotonic() + 180
            while time.monotonic() < deadline:
                method, _, body = channel.basic_get(queue, auto_ack=True)
                if method is not None:
                    return json.loads(body)
                if not thread.is_alive():
                    raise RuntimeError("AI worker stopped without a result")
                connection.sleep(0.1)
            raise TimeoutError("RabbitMQ result did not arrive")

        try:
            def emit(body):
                channel.basic_publish("faq.jobs", job.event_type, body)

            start = time.monotonic()
            emit(job.model_dump_json().encode())
            result = wait_for(results)
            assert result == job.completed(result["chunks_indexed"]) and result["chunks_indexed"] > 0
            print(f"rabbitmq_index_ms={1000 * (time.monotonic() - start):.0f} result={json.dumps(result)}")
            emit(job.model_dump_json().encode())
            assert wait_for(results) == result
            emit(b'{"unexpected":true}')
            assert wait_for(dead) == {"unexpected": True}
            print("rabbitmq_duplicate=same_receipt rabbitmq_malformed=dead_lettered")
        finally:
            stop.set()
            thread.join(timeout=20)


def generate(worker, settings, job, directory):
    repo = worker.repository
    scope = Scope(account_id=job.account_id, agent_id=job.agent_id)
    repo.activate_fixture(scope, job.knowledge_revision, {job.document_id: job.document_version})
    _, chunks = repo.snapshot(scope)
    dimension = len(json.loads(chunks[0]["vector"]))
    print(f"indexed_embedding_dimension={dimension}")
    tls = directory / "tls"
    make_test_certs(tls, client_identity=IDENTITY)
    server, port = create_server(RagService(repo, worker.backend, settings), tls, IDENTITY, "127.0.0.1:0")
    server.start()
    try:
        with client_channel(f"127.0.0.1:{port}", tls) as channel:
            stub = ai_pb2_grpc.AIServiceStub(channel)
            request = ai_pb2.GenerateAnswerRequest(
                request_id=job.request_id, account_id=job.account_id, agent_id=job.agent_id,
                conversation_id=str(uuid4()), knowledge_revision=job.knowledge_revision,
                question="Сколько стоит доставка в Москву?",
            )
            start = time.monotonic()
            answer = stub.GenerateAnswer(request, timeout=180)
            assert answer.request_id == job.request_id and answer.has_answer and "500" in answer.answer
            source = answer.sources[0]
            assert source.document_id == job.document_id and source.document_version == job.document_version
            print(f"grpc_rag_ms={1000 * (time.monotonic() - start):.0f} answer={answer.answer}")
            print(f"source={source.document_id}/{source.document_version}/{source.chunk_id}")
            try:
                stub.GenerateAnswer(request, timeout=0.01)
            except grpc.RpcError as error:
                assert error.code() == grpc.StatusCode.DEADLINE_EXCEEDED
                print("grpc_deadline=DEADLINE_EXCEEDED")
            else:
                raise AssertionError("Expected the real model call to exceed 10 ms")
        with urlopen(f"{settings.ollama_base_url}/api/ps", timeout=5) as response:
            loaded = json.load(response)["models"]
        for model in loaded:
            print(f"loaded_model={model['name']} bytes={model['size']} vram_bytes={model['size_vram']}")
    finally:
        server.stop(0).wait(timeout=10)


def run_coverage(worker, settings, indexed):
    repo = worker.repository
    fields = new_job("coverage.run").model_dump()
    fields.update(
        job_id=str(uuid4()), account_id=indexed.account_id, agent_id=indexed.agent_id,
        knowledge_revision=indexed.knowledge_revision,
    )
    coverage = decode_job(json.dumps(fields).encode(), "coverage.run")
    repo.authorize_fixture(coverage, {"description": "Служба доставки товаров, доставляет заказы по России."})
    worker.coverage = Coverage(repo, worker.backend, settings, ollama_question_generator(settings))
    start = time.monotonic()
    result = worker.handle(coverage.model_dump_json().encode(), "coverage.run").result
    assert result is not None and result["status"] == "completed" and len(result["results"]) == 10, result
    _, checked = repo.coverage_checkpoint(coverage)
    summary = coverage_summary(list(checked.values()))
    print(f"coverage_ms={1000 * (time.monotonic() - start):.0f} "
          f"questions=10 covered={summary['covered_count']} percent={summary['percentage']}")
    print("coverage_sample=" + json.dumps(
        next((item for item in result["results"] if item["has_answer"]), result["results"][0]), ensure_ascii=False
    ))


def main():
    amqp_url = os.environ.get("TEST_AI_AMQP_URL")
    if not amqp_url:
        raise SystemExit("Set TEST_AI_AMQP_URL to a disposable RabbitMQ instance.")
    profile = json.loads((AI / "local-models.json").read_text(encoding="utf-8"))
    for key, value in profile.items():
        os.environ.setdefault(key, value)
    settings = Settings.from_env()
    os.chdir(AI)
    model_details(settings)
    proto = AI / "contracts" / "proto" / "faq" / "ai" / "v1" / "ai.proto"
    print("proto_sha256_lf=" + hashlib.sha256(proto.read_bytes().replace(b"\r\n", b"\n")).hexdigest())
    with TemporaryDirectory(prefix="faq-ai-worker-") as dirname:
        directory = Path(dirname)
        (directory / "delivery.txt").write_text("Доставка в Москву стоит 500 рублей.", encoding="utf-8")
        repo = LocalKnowledge(directory / "knowledge.sqlite3")
        job = new_job()
        repo.authorize_fixture(job, {"path": "delivery.txt"})
        worker = JobWorker(repo, LocalOriginals(directory), ollama_backend(settings), settings)
        process_job(worker, job, amqp_url)
        generate(worker, settings, job, directory)
        if os.environ.get("TEST_AI_COVERAGE") == "1":
            run_coverage(worker, settings, job)


if __name__ == "__main__":
    main()

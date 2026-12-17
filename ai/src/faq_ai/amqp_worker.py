"""RabbitMQ transport with publisher confirms before acknowledging input."""

import argparse
import logging
import os
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pika

from faq_ai.backend_worker import BackendIndexWorker, IndexJournal
from faq_ai.backends import ollama_backend
from faq_ai.config import Settings
from faq_ai.coverage import Coverage, ollama_question_generator
from faq_ai.job_worker import JobWorker, LocalOriginals
from faq_ai.local_knowledge import LocalKnowledge, canonical
from faq_ai.worker_api import WorkerAPI, WorkerAPIUnavailable

LOG = logging.getLogger(__name__)
RESULT_EXCHANGE = "faq.job-results"
JOBS_EXCHANGE = "faq.jobs"
DOCUMENT_ROUTES = ("document.index", "document.reindex")


def declare_document_queues(channel, queue, dlq):
    if not queue or not dlq or queue == dlq:
        raise ValueError("The document queue and its DLQ must have distinct names.")
    channel.exchange_declare(JOBS_EXCHANGE, exchange_type="topic", durable=True)
    channel.queue_declare(dlq, durable=True)
    channel.queue_declare(queue, durable=True, arguments={
        "x-dead-letter-exchange": "",
        "x-dead-letter-routing-key": dlq,
    })
    for route in DOCUMENT_ROUTES:
        channel.queue_bind(queue, JOBS_EXCHANGE, routing_key=route)


def settle(channel, tag, delivery):
    if delivery.rejected:
        # Broker topology must provide dead lettering for permanent rejections.
        channel.basic_reject(tag, requeue=False)
        return
    if delivery.result is not None:
        result = delivery.result
        channel.basic_publish(
            exchange=RESULT_EXCHANGE,
            routing_key=f"jobs.{result['status']}",
            body=canonical(result).encode("utf-8"),
            properties=pika.BasicProperties(
                content_type="application/json", delivery_mode=2, type=result["event_type"],
                message_id=result["job_id"], correlation_id=result["request_id"],
            ),
            mandatory=True,
        )
    channel.basic_ack(tag)


def run_connection(connection, queue, worker, executor, *, stop=None, document_jobs_dlq=None):
    channel = connection.channel()
    if document_jobs_dlq is not None:
        declare_document_queues(channel, queue, document_jobs_dlq)
    channel.basic_qos(prefetch_count=1)
    channel.confirm_delivery()
    pending = None

    def receive(_channel, method, properties, body):
        nonlocal pending
        if pending is not None:
            raise RuntimeError("RabbitMQ delivered more than one unacknowledged job")
        route = method.routing_key
        if properties.type and properties.type != route:
            route = ""
        pending = method.delivery_tag, executor.submit(worker.handle, body, route)

    channel.basic_consume(queue=queue, on_message_callback=receive, auto_ack=False)
    while stop is None or not stop.is_set():
        connection.process_data_events(time_limit=0.25)
        if pending is not None and pending[1].done():
            tag, future = pending
            settle(channel, tag, future.result())
            pending = None


def serve(amqp_url, queue, worker, *, stop=None, document_jobs_dlq=None):
    parameters = pika.URLParameters(amqp_url)
    if not parameters.heartbeat:
        parameters.heartbeat = 30
    parameters.blocked_connection_timeout = 15
    parameters.socket_timeout = 10
    parameters.stack_timeout = 15

    while stop is None or not stop.is_set():
        try:
            with pika.BlockingConnection(parameters) as connection, ThreadPoolExecutor(max_workers=1) as executor:
                run_connection(connection, queue, worker, executor, stop=stop,
                               document_jobs_dlq=document_jobs_dlq)
        except (pika.exceptions.AMQPError, WorkerAPIUnavailable) as exc:
            # Disconnect without acknowledging; redelivery reuses the staged data or receipt.
            LOG.warning("amqp_connection_retry error=%s", type(exc).__name__)
            if stop is not None:
                stop.wait(2)
            else:
                time.sleep(2)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--queue", required=True, help="Preconfigured AMQP work queue")
    parser.add_argument("--document-jobs-dlq", help="Declare the Go document queues and bind rejections to this DLQ")
    parser.add_argument("--backend-url", help="Private Go worker HTTPS origin")
    parser.add_argument("--backend-tls-dir", type=Path)
    parser.add_argument("--state-db", type=Path, help="Persistent AI journal for Go indexing jobs")
    parser.add_argument("--local-db", type=Path, help="Local SQLite fixture")
    parser.add_argument("--originals", type=Path, help="Trusted local fixture source directory")
    args = parser.parse_args(argv)
    url = os.environ.get("AI_AMQP_URL")
    if not url:
        parser.error("Set AI_AMQP_URL.")
    api_args = (args.backend_url, args.backend_tls_dir, args.state_db)
    fixture_args = (args.local_db, args.originals)
    if any(api_args):
        if not all(api_args) or any(fixture_args):
            parser.error("Use --backend-url, --backend-tls-dir and --state-db together.")
    elif not all(fixture_args):
        parser.error("Use --local-db and --originals for the local fixture.")

    if args.document_jobs_dlq is not None and (
        not args.backend_url or not args.document_jobs_dlq or args.queue == args.document_jobs_dlq
    ):
        parser.error("--document-jobs-dlq requires Go mode and a distinct, non-empty queue name.")

    logging.basicConfig(level=logging.INFO)
    settings = Settings.from_env()
    backend = ollama_backend(settings)
    api = None
    try:
        if args.backend_url:
            journal = IndexJournal(args.state_db)
            api = WorkerAPI(args.backend_url, args.backend_tls_dir)
            worker = BackendIndexWorker(api, journal, backend, settings)
        else:
            repository = LocalKnowledge(args.local_db)
            coverage = Coverage(repository, backend, settings, ollama_question_generator(settings))
            worker = JobWorker(repository, LocalOriginals(args.originals), backend, settings, coverage=coverage)
        serve(url, args.queue, worker, document_jobs_dlq=args.document_jobs_dlq)
    except KeyboardInterrupt:
        pass
    finally:
        if api is not None:
            api.close()


if __name__ == "__main__":
    main()

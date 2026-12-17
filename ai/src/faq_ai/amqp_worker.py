"""RabbitMQ transport with publisher confirms before acknowledging input."""

import argparse
import logging
import os
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pika

from faq_ai.backends import ollama_backend
from faq_ai.config import Settings
from faq_ai.coverage import Coverage, ollama_question_generator
from faq_ai.job_worker import JobWorker, LocalOriginals
from faq_ai.local_knowledge import LocalKnowledge, canonical

LOG = logging.getLogger(__name__)
RESULT_EXCHANGE = "faq.job-results"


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


def run_connection(connection, queue, worker, executor, *, stop=None):
    channel = connection.channel()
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


def serve(amqp_url, queue, worker, *, stop=None):
    parameters = pika.URLParameters(amqp_url)
    if not parameters.heartbeat:
        parameters.heartbeat = 30
    parameters.blocked_connection_timeout = 15
    parameters.socket_timeout = 10
    parameters.stack_timeout = 15

    while stop is None or not stop.is_set():
        try:
            with pika.BlockingConnection(parameters) as connection, ThreadPoolExecutor(max_workers=1) as executor:
                run_connection(connection, queue, worker, executor, stop=stop)
        except pika.exceptions.AMQPError as exc:
            # A failed confirm leaves the input unacknowledged. Redelivery reuses the receipt.
            LOG.warning("amqp_connection_retry error=%s", type(exc).__name__)
            if stop is not None:
                stop.wait(2)
            else:
                time.sleep(2)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--queue", required=True, help="Preconfigured AMQP work queue")
    parser.add_argument("--local-db", required=True, type=Path, help="Local SQLite fixture")
    parser.add_argument("--originals", required=True, type=Path, help="Trusted local fixture source directory")
    args = parser.parse_args(argv)
    url = os.environ.get("AI_AMQP_URL")
    if not url:
        parser.error("Set AI_AMQP_URL.")
    logging.basicConfig(level=logging.INFO)
    settings = Settings.from_env()
    repository = LocalKnowledge(args.local_db)
    backend = ollama_backend(settings)
    coverage = Coverage(repository, backend, settings, ollama_question_generator(settings))
    worker = JobWorker(repository, LocalOriginals(args.originals), backend, settings, coverage=coverage)
    try:
        serve(url, args.queue, worker)
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()

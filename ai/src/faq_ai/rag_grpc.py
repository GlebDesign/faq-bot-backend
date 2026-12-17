"""Serve revision-scoped RAG over the shared unary gRPC API."""

import argparse
import logging
import os
import re
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import grpc

from faq.ai.v1 import ai_pb2, ai_pb2_grpc
from faq_ai.backend_knowledge import BackendKnowledge
from faq_ai.backend_worker import IndexJournal
from faq_ai.backends import ollama_backend
from faq_ai.config import Settings
from faq_ai.generation import CallControl
from faq_ai.index_job import UUIDText
from faq_ai.local_knowledge import LocalKnowledge
from faq_ai.models import AppError, Scope
from faq_ai.rag import RagService
from pydantic import TypeAdapter, ValidationError

LOG = logging.getLogger(__name__)
UUID = TypeAdapter(UUIDText)
ERROR_CODES = {
    "invalid_input": grpc.StatusCode.INVALID_ARGUMENT,
    "context_limit": grpc.StatusCode.RESOURCE_EXHAUSTED,
    "generation_busy": grpc.StatusCode.RESOURCE_EXHAUSTED,
    "embedding_busy": grpc.StatusCode.RESOURCE_EXHAUSTED,
    "knowledge_changed": grpc.StatusCode.FAILED_PRECONDITION,
    "stale_index": grpc.StatusCode.FAILED_PRECONDITION,
    "generation_cancelled": grpc.StatusCode.CANCELLED,
    "generation_timeout": grpc.StatusCode.DEADLINE_EXCEEDED,
    "runtime_unavailable": grpc.StatusCode.UNAVAILABLE,
    "embedding_unavailable": grpc.StatusCode.UNAVAILABLE,
}


class RagRpc(ai_pb2_grpc.AIServiceServicer):
    def __init__(self, rag, client_identity):
        labels = client_identity.split(".")
        if len(client_identity) > 253 or not all(
            re.fullmatch(r"[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?", label)
            for label in labels
        ):
            raise ValueError("Client identity must be a DNS name")
        self.client_identity = client_identity.lower().encode("ascii")
        self.rag = rag

    def GenerateAnswer(self, request, context):
        if not any(dns.lower() == self.client_identity for dns in context.auth_context().get("peer_dns", ())):
            context.abort(grpc.StatusCode.PERMISSION_DENIED, "Client DNS SAN is not allowed")
        try:
            scope = Scope(account_id=UUID.validate_python(request.account_id).lower(),
                          agent_id=UUID.validate_python(request.agent_id).lower())
            UUID.validate_python(request.conversation_id)
        except ValidationError:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Invalid request scope or conversation")
        if not request.request_id.strip() or len(request.request_id) > 128 or "\x00" in request.request_id:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Invalid request ID")
        if not request.HasField("knowledge_revision") or request.knowledge_revision <= 0:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Active knowledge revision is required")
        if len(request.history) > 10 or any(
            msg.role not in {"user", "assistant"} or not msg.text.strip() or "\x00" in msg.text
            for msg in request.history
        ):
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Invalid conversation history")
        history = [{"role": msg.role, "text": msg.text[:500]} for msg in request.history[-4:]]
        remaining = context.time_remaining()
        deadline = time.monotonic() + remaining if remaining is not None else None
        control = CallControl(deadline=deadline)
        if not context.add_callback(control.cancelled.set):
            control.cancelled.set()
        try:
            answer = self.rag.ask(scope, request.question, control, revision=request.knowledge_revision,
                                  history=history)
            control.check()
        except AppError as exc:
            if exc.code in {"generation_cancelled", "generation_timeout"}:
                LOG.info("rag_rpc_end status=%s", exc.code)
            context.abort(ERROR_CODES.get(exc.code, grpc.StatusCode.INTERNAL), exc.code)
        if any(source.document_version <= 0 for source in answer.sources):
            context.abort(grpc.StatusCode.FAILED_PRECONDITION, "Source has no document version")
        sources = [ai_pb2.Source(
            document_id=source.document_id, document_version=source.document_version, chunk_id=source.chunk_id,
            display_name=source.filename, excerpt=source.quote, page=source.page, heading=source.heading,
            start_char=source.start_char, score=source.score,
        ) for source in answer.sources]
        usage = ai_pb2.Usage(available=answer.usage_available)
        if answer.usage_available:
            usage.input_tokens = answer.input_tokens
            usage.output_tokens = answer.output_tokens
        return ai_pb2.GenerateAnswerResponse(
            request_id=request.request_id, answer=answer.answer, has_answer=answer.has_answer,
            reason=answer.reason if answer.has_answer else "no_answer", sources=sources,
            knowledge_revision=answer.knowledge_version, usage=usage, generation_model=answer.generation_model,
            embedding_model=answer.embedding_model, prompt_version=answer.prompt_version,
        )


def create_server(rag, tls_dir, client_identity, listen):
    credentials = grpc.ssl_server_credentials(
        [((tls_dir / "server.key").read_bytes(), (tls_dir / "server.crt").read_bytes())],
        root_certificates=(tls_dir / "client-ca.crt").read_bytes(), require_client_auth=True,
    )
    service = RagRpc(rag, client_identity)
    server = grpc.server(ThreadPoolExecutor(max_workers=4), maximum_concurrent_rpcs=4,
                         options=[("grpc.max_receive_message_length", 64000),
                                  ("grpc.max_send_message_length", 128000)])
    ai_pb2_grpc.add_AIServiceServicer_to_server(service, server)
    port = server.add_secure_port(listen, credentials)
    if not port:
        raise RuntimeError("Cannot bind secure RAG listener")
    return server, port


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    db = parser.add_mutually_exclusive_group(required=True)
    db.add_argument("--local-db", type=Path, help="Local SQLite fixture")
    db.add_argument("--state-db", type=Path, help="Same AI journal used for Go indexing")
    parser.add_argument("--tls-dir", required=True, type=Path)
    parser.add_argument("--client-identity", required=True)
    parser.add_argument("--listen", default="127.0.0.1:50051")
    args = parser.parse_args(argv)
    settings = Settings.from_env()
    backend = ollama_backend(settings)
    if args.state_db:
        dsn = os.environ.get("AI_SNAPSHOT_DATABASE_URL")
        if not dsn:
            parser.error("Set AI_SNAPSHOT_DATABASE_URL to the read-only knowledge database role.")
        store = BackendKnowledge(IndexJournal(args.state_db), dsn)
        rag = RagService(store, backend, settings, snapshot_is_current=store.snapshot_is_current)
    else:
        rag = RagService(LocalKnowledge(args.local_db), backend, settings)
    server, _ = create_server(rag, args.tls_dir, args.client_identity, args.listen)
    server.start()
    try:
        server.wait_for_termination()
    except KeyboardInterrupt:
        server.stop(grace=2).wait()


if __name__ == "__main__":
    main()

"""Standalone mTLS transport probe; deliberately does not invoke RAG or models."""
import argparse
import json
import math
import threading
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import grpc

from faq.ai.v1 import ai_pb2, ai_pb2_grpc


def emit(event, **fields):
    print(json.dumps({"event": event, **fields}, ensure_ascii=True), flush=True)


class ProbeService(ai_pb2_grpc.AIServiceServicer):
    def __init__(self, wait_request_ids=(), wait_seconds=30):
        self.wait_request_ids = frozenset(wait_request_ids)
        self.wait_seconds = wait_seconds

    def GenerateAnswer(self, request, context):
        # Scope is supplied by authenticated Go code. This probe has no storage
        # and cannot decide whether an account owns an agent or a revision.
        required = ("request_id", "account_id", "agent_id", "question")
        if any(not getattr(request, name).strip() for name in required):
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Missing required request field")
        emit("rpc_started", request_id=request.request_id)
        if request.request_id in self.wait_request_ids:
            finished = threading.Event()
            if not context.add_callback(finished.set):
                finished.set()
            emit("rpc_waiting", request_id=request.request_id)
            finished.wait(self.wait_seconds)
            if not context.is_active():
                emit("rpc_cancelled", request_id=request.request_id)
                return ai_pb2.GenerateAnswerResponse()
        response = ai_pb2.GenerateAnswerResponse(
            request_id=request.request_id,
            answer="",
            has_answer=False,
            reason="no_answer",
            usage=ai_pb2.Usage(available=False),
            generation_model="none:transport-probe",
            embedding_model="none:transport-probe",
            prompt_version="transport-probe-v1",
        )
        # No active revision is asserted: this server never reads knowledge.
        emit("rpc_completed", request_id=request.request_id, reason=response.reason)
        return response


def create_server(tls_dir, wait_request_ids=(), wait_seconds=30):
    tls_dir = Path(tls_dir)
    credentials = grpc.ssl_server_credentials(
        [(tls_dir.joinpath("server.key").read_bytes(), tls_dir.joinpath("server.crt").read_bytes())],
        root_certificates=tls_dir.joinpath("client-ca.crt").read_bytes(),
        require_client_auth=True,
    )
    server = grpc.server(
        ThreadPoolExecutor(max_workers=4),
        maximum_concurrent_rpcs=4,
        options=[("grpc.max_receive_message_length", 64000),
                 ("grpc.max_send_message_length", 128000)],
    )
    ai_pb2_grpc.add_AIServiceServicer_to_server(
        ProbeService(wait_request_ids, wait_seconds), server
    )
    return server, credentials


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tls-dir", type=Path, required=True,
                        help="directory containing server.crt, server.key and client-ca.crt")
    parser.add_argument("--listen", default="127.0.0.1:50051")
    parser.add_argument("--wait-request-id", action="append", default=[],
                        help="synthetic request to hold while checking client cancellation; repeatable")
    parser.add_argument("--wait-seconds", type=float, default=30)
    args = parser.parse_args(argv)
    if not math.isfinite(args.wait_seconds) or not 0 < args.wait_seconds <= 300:
        parser.error("--wait-seconds must be between 0 and 300")
    try:
        server, credentials = create_server(args.tls_dir, args.wait_request_id, args.wait_seconds)
        port = server.add_secure_port(args.listen, credentials)
        if not port:
            parser.error("cannot bind the TLS listener")
    except (OSError, ValueError, RuntimeError) as exc:
        parser.error(f"cannot start TLS listener: {type(exc).__name__}")
    server.start()
    emit("server_ready", address=args.listen, port=port, transport="mtls")
    try:
        server.wait_for_termination()
    except KeyboardInterrupt:
        pass
    finally:
        emit("server_stopping")
        server.stop(grace=2).wait()
        emit("server_stopped")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

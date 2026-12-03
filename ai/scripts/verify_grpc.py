"""Exercise the shared fixture and the unchanged Go ai-check against a Python process."""
import argparse
import base64
import hashlib
import json
import os
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

import grpc

from faq.ai.v1 import ai_pb2, ai_pb2_grpc
from faq_ai.contracts import PROTO, FIXTURE, verify_contracts
from _backend_fixture import backend_source, go_environment


ROOT = Path(__file__).resolve().parents[2]


def make_test_certs(directory):
    # Ephemeral development PKI only; deployment identities/rotation belong to SRE-030.
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import rsa
    from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

    directory = Path(directory)
    if directory.exists() and any(directory.iterdir()):
        raise ValueError("Refusing to overwrite an existing TLS directory")
    directory.mkdir(parents=True, exist_ok=True)
    now = datetime.now(timezone.utc)

    def key():
        return rsa.generate_private_key(public_exponent=65537, key_size=2048)

    def name(value):
        return x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, value)])

    def certificate(subject, public_key, issuer, signer, *, ca=False, usage=None, dns=None):
        builder = (x509.CertificateBuilder().subject_name(name(subject)).issuer_name(name(issuer))
                   .public_key(public_key).serial_number(x509.random_serial_number())
                   .not_valid_before(now - timedelta(minutes=5)).not_valid_after(now + timedelta(days=1))
                   .add_extension(x509.BasicConstraints(ca=ca, path_length=0 if ca else None), critical=True))
        if usage:
            builder = builder.add_extension(x509.ExtendedKeyUsage([usage]), critical=False)
        if dns:
            builder = builder.add_extension(x509.SubjectAlternativeName([x509.DNSName(dns)]), critical=False)
        return builder.sign(signer, hashes.SHA256()).public_bytes(serialization.Encoding.PEM)

    for role, identity, usage in [
        ("server", "faq-ai", ExtendedKeyUsageOID.SERVER_AUTH),
        ("client", "faq-go-probe", ExtendedKeyUsageOID.CLIENT_AUTH),
    ]:
        ca_key, leaf_key = key(), key()
        ca_name = f"faq-local-{role}-ca"
        directory.joinpath(f"{role}-ca.crt").write_bytes(
            certificate(ca_name, ca_key.public_key(), ca_name, ca_key, ca=True))
        directory.joinpath(f"{role}.crt").write_bytes(certificate(
            identity, leaf_key.public_key(), ca_name, ca_key, usage=usage,
            dns=identity if role == "server" else None))
        path = directory / f"{role}.key"
        path.write_bytes(leaf_key.private_bytes(serialization.Encoding.PEM,
                                              serialization.PrivateFormat.PKCS8,
                                              serialization.NoEncryption()))
        path.chmod(0o600)


def client_channel(address, tls_dir, *, client_cert=True):
    tls_dir = Path(tls_dir)
    credentials = grpc.ssl_channel_credentials(
        root_certificates=tls_dir.joinpath("server-ca.crt").read_bytes(),
        private_key=tls_dir.joinpath("client.key").read_bytes() if client_cert else None,
        certificate_chain=tls_dir.joinpath("client.crt").read_bytes() if client_cert else None,
    )
    # Dial loopback while verifying the DNS identity used by the Go checker.
    return grpc.secure_channel(address, credentials,
                               options=[("grpc.ssl_target_name_override", "faq-ai")])


def run_check(go, tls_dir, temporary, backend_root):
    go = shutil.which(go) or str(Path(go).resolve())
    verify_contracts()
    proto = PROTO
    print("proto_sha256_lf=" + hashlib.sha256(proto.read_bytes().replace(b'\r\n', b'\n')).hexdigest(), flush=True)
    binary = temporary / ("ai-check.exe" if os.name == "nt" else "ai-check")
    environment = go_environment()
    subprocess.run([go, "build", "-o", str(binary), "./cmd/ai-check"], cwd=backend_root,
                   env=environment, check=True, timeout=300)
    subprocess.run([go, "test", "./internal/aipb", "./internal/aiclient"], cwd=backend_root,
                   env=environment, check=True, timeout=120)
    events = queue.Queue()
    observed = []
    process = subprocess.Popen([
        sys.executable, "-m", "faq_ai.grpc_probe", "--tls-dir", str(tls_dir),
        "--listen", "127.0.0.1:0", "--wait-request-id", "probe-cancel",
        "--wait-request-id", "probe-deadline", "--wait-seconds", "30",
    ], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, encoding="utf-8", env=environment)
    errors = []

    def read_events():
        for line in process.stdout:
            try:
                event = json.loads(line)
            except ValueError:
                continue
            observed.append(event)
            events.put(event)

    def read_errors():
        for line in process.stderr:
            errors.append(line)

    reader = threading.Thread(target=read_events, daemon=True)
    error_reader = threading.Thread(target=read_errors, daemon=True)
    reader.start()
    error_reader.start()

    def wait_event(kind, request_id=None, timeout=10):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            for event in observed:
                if event["event"] == kind and (request_id is None or event.get("request_id") == request_id):
                    return event
            if process.poll() is not None:
                raise RuntimeError("Python server exited: " + "".join(errors)[-2000:])
            try:
                events.get(timeout=min(0.1, max(deadline - time.monotonic(), 0.001)))
            except queue.Empty:
                pass
        raise TimeoutError(f"Missing server event: {kind} {request_id}")

    try:
        ready = wait_event("server_ready")
        address = f"127.0.0.1:{ready['port']}"
        print(json.dumps(ready), flush=True)
        fixture = json.loads(FIXTURE.read_text(encoding="utf-8"))
        wire = base64.b64decode(fixture["request_base64"], validate=True)
        request = ai_pb2.GenerateAnswerRequest.FromString(wire)
        assert request.SerializeToString() == wire
        assert request.question == fixture["question"]
        with client_channel(address, tls_dir) as channel:
            grpc.channel_ready_future(channel).result(timeout=5)
            stub = ai_pb2_grpc.AIServiceStub(channel)
            response = stub.GenerateAnswer(request, timeout=3)
            assert response.request_id == request.request_id
            assert response.reason == "no_answer" and not response.has_answer and not response.sources
            assert response.HasField("usage") and not response.usage.available
            assert not response.usage.HasField("input_tokens") and not response.usage.HasField("output_tokens")
            for field in ("request_id", "account_id", "agent_id", "question"):
                invalid = ai_pb2.GenerateAnswerRequest()
                invalid.CopyFrom(request)
                setattr(invalid, field, "")
                try:
                    stub.GenerateAnswer(invalid, timeout=3)
                except grpc.RpcError as exc:
                    assert exc.code() == grpc.StatusCode.INVALID_ARGUMENT
                else:
                    raise AssertionError(f"Invalid {field} was accepted")
        print("Shared wire fixture: no_answer, original request_id; invalid fields: InvalidArgument", flush=True)

        def go_probe(request_id, expected="OK", *extra):
            result = subprocess.run([
                str(binary), "-address", address, "-server-name", "faq-ai", "-tls-dir", str(tls_dir),
                "-request-id", request_id, "-expect", expected, *extra,
            ], capture_output=True, text=True, check=True, timeout=15)
            print(f"Go {request_id}: {result.stdout.strip()}", flush=True)

        go_probe("probe-success")
        go_probe("probe-invalid", "InvalidArgument")
        go_probe("probe-cancel", "Canceled", "-cancel-after", "1s", "-timeout", "5s")
        wait_event("rpc_waiting", "probe-cancel")
        cancelled = wait_event("rpc_cancelled", "probe-cancel")
        assert process.poll() is None, "Server stopped before cancellation was observed"
        print(json.dumps(cancelled), flush=True)
        print("Cancellation observed while Python server is still running", flush=True)
        go_probe("probe-deadline", "DeadlineExceeded", "-parent-timeout", "500ms", "-timeout", "5s")
        wait_event("rpc_cancelled", "probe-deadline")
        go_probe("probe-after-cancel")
        go_probe("probe-wrong-dns", "Unavailable", "-server-name", "wrong.invalid")
        with client_channel(address, tls_dir, client_cert=False) as channel:
            try:
                ai_pb2_grpc.AIServiceStub(channel).GenerateAnswer(request, timeout=3)
            except grpc.RpcError as exc:
                assert exc.code() == grpc.StatusCode.UNAVAILABLE
            else:
                raise AssertionError("mTLS accepted a connection without a client certificate")
        print("mTLS: wrong server DNS and missing client certificate rejected", flush=True)
        print("PASS: Go/Python unary, fixture, invalid request, cancellation, deadline and mTLS", flush=True)
    finally:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        reader.join(timeout=2)
        error_reader.join(timeout=2)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default=shutil.which("go"), help="Go executable, version 1.24 or newer")
    parser.add_argument("--backend-checkout", type=Path, help="optional backend author checkout; otherwise use a temporary pinned fixture")
    parser.add_argument("--tls-dir", type=Path, help="existing local mTLS certificates; otherwise make temporary ones")
    parser.add_argument("--make-certs", type=Path, help="create one-day local test certificates and exit")
    args = parser.parse_args()
    if args.make_certs:
        make_test_certs(args.make_certs)
        print(f"Local test certificates created: {args.make_certs}")
        return 0
    if not args.go:
        parser.error("Go is required for the cross-language check; supply --go PATH")
    with tempfile.TemporaryDirectory(prefix="faq-grpc-check-") as directory:
        temporary = Path(directory)
        tls_dir = args.tls_dir.resolve() if args.tls_dir else temporary / "tls"
        if not args.tls_dir:
            make_test_certs(tls_dir)
        with backend_source(args.backend_checkout) as backend_root:
            run_check(args.go, tls_dir, temporary, backend_root)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

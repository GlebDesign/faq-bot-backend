"""Build the Python gRPC image and check it with Go."""
import argparse
import json
import os
import shutil
import subprocess
import tempfile
import time
from pathlib import Path
from uuid import uuid4

from verify_grpc import CLIENT_IDENTITY, check_client_identity, make_test_certs
from _backend_fixture import backend_source, go_environment


ROOT = Path(__file__).resolve().parents[2]


def verify(docker, go, backend_root):
    docker = shutil.which(docker) or str(Path(docker).resolve())
    go = shutil.which(go) or str(Path(go).resolve())
    project = f"faq-ai-check-{uuid4().hex[:8]}"
    container = f"{project}-probe"
    compose = [docker, "compose", "-f", str(ROOT / "compose.yaml"), "-p", project, "--profile", "ai"]
    with tempfile.TemporaryDirectory(prefix="faq-grpc-container-") as temporary:
        temporary = Path(temporary)
        tls = temporary / "tls"
        make_test_certs(tls)
        binary = temporary / ("ai-check.exe" if os.name == "nt" else "ai-check")
        subprocess.run([go, "build", "-o", str(binary), "./cmd/ai-check"], cwd=backend_root, env=go_environment(),
                       check=True, timeout=300)
        env = {**os.environ, "AI_SERVER_TLS_DIR": tls.as_posix(), "AI_CLIENT_IDENTITY": CLIENT_IDENTITY}
        command = [*compose, "run", "--build", "--no-deps", "--rm", "-d", "--name", container,
                   "-p", "127.0.0.1::50051",
                   "ai", "--listen", "0.0.0.0:50051", "--tls-dir", "/run/faq-tls",
                   "--client-identity", CLIENT_IDENTITY, "--wait-request-id", "probe-cancel"]

        def logs():
            output = subprocess.check_output([docker, "logs", container], text=True, stderr=subprocess.STDOUT)
            return [json.loads(line) for line in output.splitlines() if line.startswith("{")]

        started = False
        try:
            subprocess.run(command, cwd=ROOT, env=env, check=True, timeout=300)
            started = True
            deadline = time.monotonic() + 15
            while not any(e["event"] == "server_ready" for e in logs()):
                if time.monotonic() > deadline:
                    raise TimeoutError("Container did not become ready")
                time.sleep(0.1)
            info = json.loads(subprocess.check_output([docker, "inspect", container], text=True))[0]
            assert info["Config"]["User"] == "65532:65532"
            assert all(not mount["RW"] for mount in info["Mounts"])
            assert {mount["Destination"] for mount in info["Mounts"]} == {
                f"/run/faq-tls/{name}" for name in ("server.crt", "server.key", "client-ca.crt")}
            address = subprocess.check_output([docker, "port", container, "50051/tcp"], text=True).strip()
            assert address.startswith("127.0.0.1:")

            def call(identifier, expected="OK", *extra):
                result = subprocess.run([
                    str(binary), "-address", address, "-server-name", "faq-ai", "-tls-dir", str(tls),
                    "-request-id", identifier, "-expect", expected, *extra,
                ], capture_output=True, text=True, check=True, timeout=10)
                print(f"{identifier}: {result.stdout.strip()}", flush=True)

            identity_results = check_client_identity(address, tls)
            call("probe-success")
            call("probe-invalid", "InvalidArgument")
            call("probe-cancel", "Canceled", "-cancel-after", "1s", "-timeout", "5s")
            deadline = time.monotonic() + 5
            while True:
                cancelled = [e for e in logs() if e.get("event") == "rpc_cancelled"
                             and e.get("request_id") == "probe-cancel"]
                if cancelled:
                    break
                if time.monotonic() > deadline:
                    raise TimeoutError("No cancellation event before container shutdown")
                time.sleep(0.1)
            running = subprocess.check_output([
                docker, "inspect", "--format", "{{.State.Running}}", container], text=True).strip()
            assert running == "true"
            call("probe-after-cancel")
            call("probe-wrong-dns", "Unavailable", "-server-name", "wrong.invalid")
            report = {"passed": True, "user": info["Config"]["User"], "read_only_tls_mounts": True,
                      "client_key_mounted": False, "identity": identity_results, "cancellation": cancelled[0], "alive_after_cancel": True}
            path = ROOT / "ai/.runtime/grpc-container-check.json"
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(json.dumps(report, indent=2), encoding="utf-8")
            print(json.dumps(report, indent=2), flush=True)
        finally:
            if started:
                subprocess.run([docker, "stop", "--time", "2", container],
                               stdout=subprocess.DEVNULL, check=False, timeout=15)
            subprocess.run([*compose, "down", "--timeout", "2"], cwd=ROOT, env=env,
                           stdout=subprocess.DEVNULL, check=False, timeout=30)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    local_go = ROOT / "ai/.runtime/tools/go/bin" / ("go.exe" if os.name == "nt" else "go")
    local_docker = Path(os.environ.get("ProgramFiles", "")) / "Docker/Docker/resources/bin/docker.exe"
    parser.add_argument("--go", default=shutil.which("go") or str(local_go))
    parser.add_argument("--docker", default=shutil.which("docker") or str(local_docker))
    parser.add_argument("--backend-checkout", type=Path, help="optional backend author checkout")
    args = parser.parse_args()
    for program in (args.go, args.docker):
        if not shutil.which(program) and not Path(program).is_file():
            parser.error(f"Executable not found: {program}")
    with backend_source(args.backend_checkout) as backend_root:
        verify(args.docker, args.go, backend_root)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

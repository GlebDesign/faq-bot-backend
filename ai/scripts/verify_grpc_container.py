"""Build the Python gRPC image and check it with Go."""
import argparse
import json
import os
import shutil
import subprocess
import sys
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
    with tempfile.TemporaryDirectory(prefix="faq-grpc-container-") as directory:
        temporary = Path(directory)
        tls = temporary / "tls"
        make_test_certs(tls)
        if sys.platform == "linux":
            setfacl = shutil.which("setfacl")
            if not setfacl:
                raise RuntimeError("Install setfacl (package acl) to grant the container read access to server.key")
            subprocess.run([setfacl, "--set", "u::rw-,u:65532:r--,g::---,m::r--,o::---",
                            str(tls / "server.key")],
                           check=True, timeout=10)

        binary = temporary / ("ai-check.exe" if os.name == "nt" else "ai-check")
        subprocess.run([go, "build", "-o", str(binary), "./cmd/ai-check"], cwd=backend_root,
                       env=go_environment(), check=True, timeout=300)

        ports = temporary / "ports.yaml"
        ports.write_text('services:\n  ai:\n    ports: ["127.0.0.1::50051"]\n', encoding="utf-8")
        env_file = temporary / "empty.env"
        env_file.touch()
        compose = [docker, "compose", "-f", str(ROOT / "compose.yaml"), "-f", str(ports),
                   "--env-file", str(env_file), "-p", project, "--profile", "ai"]
        env = {**os.environ, "AI_SERVER_TLS_DIR": tls.as_posix()}
        env.pop("AI_CLIENT_IDENTITY", None)

        def start_ai(*options):
            subprocess.run([*compose, "up", "-d", "--no-deps", *options, "ai"],
                           cwd=ROOT, env=env, check=True, timeout=300)
            container = subprocess.check_output(
                [*compose, "ps", "-a", "-q", "ai"], cwd=ROOT, env=env, text=True, timeout=10
            ).strip()
            deadline = time.monotonic() + 15
            while time.monotonic() < deadline:
                info = json.loads(subprocess.check_output([docker, "inspect", container], text=True, timeout=10))[0]
                logs = subprocess.check_output(
                    [docker, "logs", container], text=True, stderr=subprocess.STDOUT, timeout=10
                )
                if not info["State"]["Running"]:
                    raise RuntimeError(f"AI container exited:\n{logs}")
                if any(json.loads(line).get("event") == "server_ready"
                       for line in logs.splitlines() if line.startswith("{")):
                    break
                time.sleep(0.1)
            else:
                raise TimeoutError("AI container did not become ready")
            address = subprocess.check_output([docker, "port", container, "50051/tcp"], text=True, timeout=10).strip()
            assert address.startswith("127.0.0.1:")
            return info, address

        def call(address, identifier, expected="OK", server_name="faq-ai"):
            result = subprocess.run([
                str(binary), "-address", address, "-server-name", server_name, "-tls-dir", str(tls),
                "-request-id", identifier, "-expect", expected,
            ], capture_output=True, text=True, timeout=10)
            if result.returncode:
                raise AssertionError(f"{identifier}: {result.stdout}{result.stderr}")
            print(f"{identifier}: {result.stdout.strip()}", flush=True)

        try:
            info, address = start_ai("--build")
            assert info["Config"]["User"] == "65532:65532"
            assert all(not mount["RW"] for mount in info["Mounts"])
            assert {mount["Destination"] for mount in info["Mounts"]} == {
                f"/run/faq-tls/{name}" for name in ("server.crt", "server.key", "client-ca.crt")}
            identity_results = check_client_identity(address, tls)
            call(address, "probe-success")
            call(address, "probe-invalid", "InvalidArgument")
            call(address, "probe-wrong-dns", "Unavailable", server_name="wrong.invalid")

            env["AI_CLIENT_IDENTITY"] = "different-backend.internal"
            _, address = start_ai("--force-recreate")
            call(address, "probe-same-client", "PermissionDenied")

            report = {"passed": True, "user": info["Config"]["User"], "read_only_tls_mounts": True,
                      "client_key_mounted": False, "identity": identity_results,
                      "default_client_identity": CLIENT_IDENTITY,
                      "changed_client_identity": env["AI_CLIENT_IDENTITY"],
                      "same_certificate_after_change": "PERMISSION_DENIED"}
            path = ROOT / "ai/.runtime/grpc-container-check.json"
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(json.dumps(report, indent=2), encoding="utf-8")
            print(json.dumps(report, indent=2), flush=True)
        finally:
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

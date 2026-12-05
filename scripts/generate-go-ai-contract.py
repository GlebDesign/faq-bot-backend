import argparse
import importlib.metadata
import os
import subprocess
import sys
import tempfile
from pathlib import Path

root = Path(__file__).resolve().parents[1]
proto = root / "contracts/proto/faq/ai/v1"
parser = argparse.ArgumentParser()
parser.add_argument("--check", action="store_true")
args = parser.parse_args()
if importlib.metadata.version("grpcio-tools") != "1.85.3":
    sys.exit("Install grpcio-tools==1.85.3")

with tempfile.TemporaryDirectory() as work:
    temp = Path(work)
    generators = {
        "protoc-gen-go": ("google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.6", b"protoc-gen-go v1.36.6"),
        "protoc-gen-go-grpc": ("google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1", b"protoc-gen-go-grpc 1.5.1"),
    }
    for name, (module, version) in generators.items():
        plugin = temp / name
        subprocess.run(["go", "install", module], check=True, env=os.environ | {"GOBIN": work})
        if subprocess.check_output([plugin, "--version"]).strip() != version:
            sys.exit(f"Unexpected version of {name}")
    subprocess.run([
        sys.executable, "-m", "grpc_tools.protoc", f"-I{proto}",
        f"--go_out={temp}", "--go_opt=paths=source_relative",
        f"--go-grpc_out={temp}", "--go-grpc_opt=paths=source_relative",
        *[f"--plugin={name}={temp / name}" for name in generators], str(proto / "ai.proto"),
    ], check=True)
    for name, directory in {
        "ai.pb.go": "backend/internal/aipb",
        "ai_grpc.pb.go": "backend/internal/aipb",
    }.items():
        target = root / directory / name
        data = (temp / name).read_bytes()
        if args.check:
            if target.read_bytes() != data:
                sys.exit(f"Generated file differs: {target.relative_to(root)}")
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)

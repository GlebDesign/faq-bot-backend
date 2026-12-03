"""Generate Python bindings from the shared proto, or verify checked-in files."""
import argparse
import hashlib
import json
import subprocess
import sys
import tempfile
from pathlib import Path


from faq_ai.contracts import AI_ROOT, PROTO_ROOT, PROTO, verify_contracts

ROOT = AI_ROOT.parent
GENERATED = (Path("faq/ai/v1/ai_pb2.py"), Path("faq/ai/v1/ai_pb2_grpc.py"))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    verify_contracts()
    with tempfile.TemporaryDirectory(prefix="faq-protoc-") as temporary:
        output = Path(temporary)
        subprocess.run([
            sys.executable, "-m", "grpc_tools.protoc", f"-I{PROTO_ROOT}",
            f"--python_out={output}", f"--grpc_python_out={output}", str(PROTO),
        ], check=True)
        for relative in GENERATED:
            generated = output / relative
            target = ROOT / "ai" / "src" / relative
            if args.check:
                if not target.is_file() or target.read_text(encoding="utf-8") != generated.read_text(encoding="utf-8"):
                    raise SystemExit(f"Bindings differ: {relative}. Run scripts/generate_grpc.py")
            else:
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(generated.read_bytes())
    print(json.dumps({"proto_sha256": hashlib.sha256(PROTO.read_bytes().replace(b'\r\n', b'\n')).hexdigest(),
                      "line_endings": "LF", "bindings": "verified" if args.check else "generated"}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

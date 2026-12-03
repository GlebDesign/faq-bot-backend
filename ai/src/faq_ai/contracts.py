"""Pinned AI consumer inputs, copied byte-for-byte from the backend author's PR."""
import hashlib
import json
from pathlib import Path


AI_ROOT = Path(__file__).resolve().parents[2]
CONTRACTS = AI_ROOT / "contracts"
PROTO_ROOT = CONTRACTS / "proto"
PROTO = PROTO_ROOT / "faq/ai/v1/ai.proto"
FIXTURE = CONTRACTS / "fixtures.json"


def sha256_lf(path):
    return hashlib.sha256(Path(path).read_bytes().replace(b"\r\n", b"\n")).hexdigest()


def verify_contracts():
    manifest = json.loads(CONTRACTS.joinpath("manifest.json").read_text(encoding="utf-8"))
    expected = {"proto/faq/ai/v1/ai.proto", "fixtures.json"}
    if set(manifest["files"]) != expected:
        raise ValueError("Unexpected contract snapshot files")
    for relative, entry in manifest["files"].items():
        if sha256_lf(CONTRACTS / relative) != entry["sha256_lf"]:
            raise ValueError("Contract snapshot changed; discuss changes in the backend PR first")
    return manifest

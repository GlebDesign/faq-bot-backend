"""Download only pinned tokenizer metadata; no model weights or inference."""
import hashlib
import json
import urllib.request
from pathlib import Path


def main():
    ai = Path(__file__).resolve().parents[1]
    manifest = json.loads(ai.joinpath("tokenizers/qwen3-4b.json").read_text(encoding="utf-8"))
    target = ai / ".runtime/tokenizers/qwen3-4b-instruct-2507"
    target.mkdir(parents=True, exist_ok=True)
    prefix = f"https://huggingface.co/{manifest['upstream']}/resolve/{manifest['revision']}/"
    for name in ("tokenizer.json", "tokenizer_config.json"):
        entry = manifest["files"][name]
        if entry["url"] != prefix + name:
            raise ValueError("Unexpected tokenizer source")
        path = target / name
        if path.is_file() and hashlib.sha256(path.read_bytes()).hexdigest() == entry["sha256"]:
            continue
        with urllib.request.urlopen(entry["url"], timeout=30) as response:
            data = response.read(16_000_001)
        if len(data) > 16_000_000 or hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise ValueError("Tokenizer checksum mismatch")
        temporary = path.with_suffix(path.suffix + ".part")
        temporary.write_bytes(data)
        temporary.replace(path)
    print("Pinned Qwen tokenizer verified.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

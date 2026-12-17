"""Download and verify the Qwen tokenizer files."""
import argparse
import hashlib
import json
import urllib.request
from pathlib import Path


from faq_ai.context import AI_ROOT, tokenizer_directory


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, default=Path("tokenizers/qwen3-4b.json"))
    args = parser.parse_args(argv)
    manifest = json.loads((AI_ROOT / args.manifest).read_text(encoding="utf-8"))
    target = tokenizer_directory(manifest["upstream"])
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

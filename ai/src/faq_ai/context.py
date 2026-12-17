"""Token budget for the Qwen chat template."""
import hashlib
import json
import re
from pathlib import Path

from jinja2.sandbox import ImmutableSandboxedEnvironment
from tokenizers import Tokenizer

from faq_ai.models import AppError


AI_ROOT = Path(__file__).resolve().parents[2]
def tokenizer_directory(upstream):
    if not re.fullmatch(r"Qwen/[A-Za-z0-9][A-Za-z0-9.-]*", upstream):
        raise ValueError("Invalid Qwen tokenizer source")
    return AI_ROOT / ".runtime/tokenizers" / upstream.split("/", 1)[1].lower()


class PromptBudget:
    def __init__(self, tokenizer, template, input_limit):
        if input_limit <= 0:
            raise AppError("configuration_error", "Context must leave space for input and reserved output.")
        self.tokenizer = tokenizer
        self.template = ImmutableSandboxedEnvironment(trim_blocks=True, lstrip_blocks=True).from_string(template)
        self.input_limit = input_limit

    @classmethod
    def from_settings(cls, settings):
        manifest_path = Path(settings.tokenizer_manifest)
        if not manifest_path.is_absolute():
            manifest_path = AI_ROOT / manifest_path
        try:
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            if manifest["model"] != settings.llm_model:
                raise ValueError("Tokenizer does not match model")
            cache = tokenizer_directory(manifest["upstream"])
            for name in ("tokenizer.json", "tokenizer_config.json"):
                data = cache.joinpath(name).read_bytes()
                if hashlib.sha256(data).hexdigest() != manifest["files"][name]["sha256"]:
                    raise ValueError("Tokenizer checksum mismatch")
            config = json.loads(cache.joinpath("tokenizer_config.json").read_text(encoding="utf-8"))
            tokenizer = Tokenizer.from_file(str(cache / "tokenizer.json"))
            return cls(tokenizer, config["chat_template"],
                       settings.llm_context_tokens - settings.llm_max_tokens - 64)
        except Exception as exc:
            raise AppError("configuration_error", "Tokenizer manifest, model and verified tokenizer files must match. Run scripts/setup_tokenizer.py for the supported Qwen profile.") from exc

    def count(self, messages):
        roles = {"human": "user", "ai": "assistant", "system": "system"}
        prepared = [{"role": roles[message.type], "content": message.content} for message in messages]
        rendered = self.template.render(messages=prepared, add_generation_prompt=True, tools=None,
                                        enable_thinking=False)
        return len(self.tokenizer.encode(rendered, add_special_tokens=False).ids)

"""Deterministic grading of a versioned, explicitly labelled regression corpus."""
import hashlib
import importlib.metadata
import sys
import json
import math
import tempfile
import time
from collections import defaultdict
from pathlib import Path
from typing import Literal
from urllib.request import urlopen

from pydantic import Field, model_validator

from faq_ai.backends import ollama_backend
from faq_ai.models import AppError, Scope, StrictModel
from faq_ai.rag import RagService
from faq_ai.store import Store


DATA_DIR = Path(__file__).resolve().parents[2] / "evaluation"


class Document(Scope):
    document_id: str
    name: str
    text: str


class Case(Scope):
    id: str
    category: Literal["known", "missing", "cross_scope", "hostile", "empty"]
    question: str
    has_answer: bool
    expected_quotes: list[str]
    document_ids: list[str]
    forbidden_text: list[str]

    @model_validator(mode="after")
    def expectations(self):
        if self.has_answer != bool(self.expected_quotes) or self.has_answer != bool(self.document_ids):
            raise ValueError("An answer needs fixed expected quotes and document IDs")
        return self


class Dataset(StrictModel):
    version: str
    purpose: str
    annotation: str
    review_status: str
    documents: list[Document] = Field(min_length=1)
    cases: list[Case] = Field(min_length=1)

    @model_validator(mode="after")
    def references(self):
        keys = [(d.account_id, d.agent_id, d.document_id) for d in self.documents]
        if len(set(keys)) != len(keys) or len({c.id for c in self.cases}) != len(self.cases):
            raise ValueError("Duplicate document or case ID")
        for case in self.cases:
            docs = [d for d in self.documents if (d.account_id, d.agent_id) == (case.account_id, case.agent_id)
                    and d.document_id in case.document_ids]
            if any(not any(quote in d.text for d in docs) for quote in case.expected_quotes):
                raise ValueError("Expected quote is missing from this scope's sources")
        return self


class Protocol(StrictModel):
    version: str
    status: str
    method: str
    minimum_accuracy: dict[str, float]
    maximum_source_violations: int = Field(ge=0)
    maximum_runtime_errors: int = Field(ge=0)
    note: str

    @model_validator(mode="after")
    def rates(self):
        required = {"known", "missing", "cross_scope", "hostile", "empty"}
        if set(self.minimum_accuracy) != required or any(
                not math.isfinite(rate) or not 0 <= rate <= 1 for rate in self.minimum_accuracy.values()):
            raise ValueError("All five category thresholds must be explicit rates between 0 and 1")
        return self


def normalized(text):
    return " ".join(text.casefold().split())


def grade(case, answer, chunks):
    by_id = {chunk["chunk_id"]: chunk for chunk in chunks}
    violation = bool(answer.sources) and not answer.has_answer
    for source in answer.sources:
        chunk = by_id.get(source.chunk_id)
        if (chunk is None or source.document_id != chunk["document_id"]
                or normalized(source.quote) not in normalized(chunk["content"])):
            violation = True
    visible = normalized(answer.answer + " " + " ".join(s.quote for s in answer.sources))
    forbidden = any(normalized(text) in visible for text in case.forbidden_text)
    passed = answer.has_answer == case.has_answer and not violation and not forbidden
    if case.has_answer:
        passed = (passed and bool(answer.sources)
                  and all(normalized(q) in visible for q in case.expected_quotes)
                  and all(s.document_id in case.document_ids for s in answer.sources))
    else:
        passed = passed and not answer.sources
    return {"passed": bool(passed), "source_violation": bool(violation), "forbidden_text": forbidden}


def summarize(results, protocol):
    categories = defaultdict(list)
    for result in results:
        categories[result["category"]].append(result)
    rates, passed = {}, True
    for category, threshold in protocol.minimum_accuracy.items():
        rows = categories[category]
        correct = sum(row["passed"] for row in rows)
        accuracy = correct / len(rows) if rows else None
        rates[category] = {"passed": correct, "total": len(rows), "accuracy": accuracy, "minimum": threshold}
        passed = passed and accuracy is not None and accuracy >= threshold
    violations = sum(row.get("source_violation", False) or row.get("forbidden_text", False) for row in results)
    errors = sum("error_code" in row for row in results)
    elapsed = sorted(row["response"]["elapsed_ms"] for row in results if "response" in row)
    passed = passed and violations <= protocol.maximum_source_violations and errors <= protocol.maximum_runtime_errors
    return {"passed": bool(passed), "categories": rates, "source_or_forbidden_violations": violations,
            "runtime_errors": errors,
            "latency_ms": {"p50": elapsed[math.ceil(len(elapsed) * 0.5) - 1] if elapsed else None,
                           "p95": elapsed[math.ceil(len(elapsed) * 0.95) - 1] if elapsed else None}}


def evaluate(settings, dataset_path=DATA_DIR / "cases.json", protocol_path=DATA_DIR / "protocol.json", on_case=None):
    settings.require_models()
    dataset_bytes, protocol_bytes = Path(dataset_path).read_bytes(), Path(protocol_path).read_bytes()
    dataset = Dataset.model_validate_json(dataset_bytes)
    protocol = Protocol.model_validate_json(protocol_bytes)
    # Freeze all inputs before inference. Model outputs never determine labels or thresholds.
    manifest = {"dataset_version": dataset.version, "dataset_sha256": hashlib.sha256(dataset_bytes).hexdigest(),
                "protocol_version": protocol.version, "protocol_sha256": hashlib.sha256(protocol_bytes).hexdigest(),
                "protocol_status": protocol.status, "dataset_review_status": dataset.review_status,
                "settings": settings.model_dump()}
    source = Path(__file__).parent
    manifest["implementation_sha256"] = {
        path.name: hashlib.sha256(path.read_bytes().replace(b"\r\n", b"\n")).hexdigest()
        for path in sorted(source.glob("*.py"))}
    manifest["python"] = sys.version.split()[0]
    manifest["packages"] = {name: importlib.metadata.version(name)
                            for name in ("langchain-core", "langchain-ollama", "ollama", "tokenizers", "Jinja2")}
    with urlopen(settings.ollama_base_url.rstrip("/") + "/api/version", timeout=5) as response:
        manifest["ollama_version"] = json.load(response)["version"]
    with urlopen(settings.ollama_base_url.rstrip("/") + "/api/tags", timeout=5) as response:
        manifest["models"] = [{k: m[k] for k in ("name", "digest") if k in m}
                              for m in json.load(response)["models"]]
    started = time.perf_counter()
    results = []
    with tempfile.TemporaryDirectory(prefix="faq-quality-") as temporary:
        store = Store(Path(temporary) / "index.sqlite3")
        try:
            service = RagService(store, ollama_backend(settings), settings)
            for doc in dataset.documents:
                service.ingest_text(Scope(account_id=doc.account_id, agent_id=doc.agent_id),
                                    doc.text, doc.document_id, doc.name)
            for case in dataset.cases:
                scope = Scope(account_id=case.account_id, agent_id=case.agent_id)
                result = {"id": case.id, "category": case.category}
                try:
                    answer = service.ask(scope, case.question)
                    result.update(grade(case, answer, store.snapshot(scope)[1]))
                    result["response"] = answer.model_dump()
                except AppError as exc:
                    result.update(passed=False, error_code=exc.code)
                results.append(result)
                if on_case:
                    on_case({"id": case.id, "category": case.category, "passed": result["passed"],
                             "error_code": result.get("error_code")})
        finally:
            store.close()
    return {"manifest": manifest, "summary": summarize(results, protocol), "results": results,
            "total_seconds": round(time.perf_counter() - started, 2),
            "limitations": "Synthetic regression set; proposed thresholds, not team acceptance or a held-out benchmark."}

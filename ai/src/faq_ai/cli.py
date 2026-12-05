import argparse
import importlib.metadata
import json
import sqlite3
import sys
from pathlib import Path
from urllib.request import urlopen

from pydantic import ValidationError

from faq_ai.backends import ollama_backend
from faq_ai.config import Settings, require_local_tracing
from faq_ai.context import PromptBudget
from faq_ai.demo import run_demo
from faq_ai.models import AppError, Scope
from faq_ai.rag import RagService, validate_id
from faq_ai.store import Store


def emit(value):
    print(json.dumps(value, ensure_ascii=False, indent=2), flush=True)


def doctor(settings: Settings) -> dict:
    report = {"python": sys.version.split()[0], "packages": {
        name: importlib.metadata.version(name) for name in
        ("langchain-core", "langchain-ollama", "langchain-text-splitters")
    }, "ollama_reachable": False, "models": [], "ready": False}
    try:
        with urlopen(settings.ollama_base_url.rstrip("/") + "/api/tags", timeout=min(settings.timeout, 5)) as response:
            data = json.load(response)
        if (not isinstance(data, dict) or not isinstance(data.get("models"), list)
                or any(not isinstance(model, dict) or not isinstance(model.get("name"), str)
                       for model in data["models"])):
            raise ValueError("invalid model inventory")
        report["ollama_reachable"] = True
        report["models"] = [model["name"] for model in data["models"]]
        report["configured_models_present"] = {
            "generation": bool(settings.llm_model) and settings.llm_model in report["models"],
            "embedding": bool(settings.embedding_model) and settings.embedding_model in report["models"],
        }
        try:
            PromptBudget.from_settings(settings)
            report["tokenizer_ready"] = True
        except AppError as exc:
            report["tokenizer_ready"] = False
            report["tokenizer_error"] = exc.code
        report["ready"] = all(report["configured_models_present"].values()) and report["tokenizer_ready"]
        report["note"] = "Проверены теги и токенизатор; реальный ответ проверяет ask/evaluate."
    except (OSError, ValueError, KeyError):
        report["error"] = "Ollama не отвечает или вернул неверный список моделей."
    return report


def parser():
    root = argparse.ArgumentParser(description="Локальный FAQ RAG на LangChain. Учебный CLI, без авторизации.")
    root.add_argument("--db", type=Path, default=Path("data/knowledge.sqlite3"))
    commands = root.add_subparsers(dest="command", required=True)
    commands.add_parser("demo", help="Автономная проверка на детерминированных заменах моделей")
    commands.add_parser("doctor", help="Проверить окружение и наличие моделей в Ollama")
    evaluation = commands.add_parser("evaluate", help="Run the versioned real-model quality regression")
    evaluation.add_argument("--dataset", type=Path)
    evaluation.add_argument("--protocol", type=Path)
    evaluation.add_argument("--report", type=Path, default=Path(".runtime/quality-report.json"))
    for name in ("ingest", "ingest-text", "ask", "delete", "status"):
        command = commands.add_parser(name)
        command.add_argument("--account", required=True)
        command.add_argument("--agent", required=True)
        if name in {"ingest", "ingest-text", "delete"}:
            command.add_argument("--document", required=True, help="Стабильный ID документа для замены/удаления")
        if name == "ingest":
            command.add_argument("file", type=Path)
        if name == "ingest-text":
            command.add_argument("--name", required=True, help="Название источника в ответе")
            command.add_argument("text", help="Текст для индексации")
        if name == "ask":
            command.add_argument("question")
    return root


def main(argv=None) -> int:
    if hasattr(sys.stdout, "reconfigure"):
        sys.stdout.reconfigure(encoding="utf-8")
    args = parser().parse_args(argv)
    try:
        require_local_tracing()
        settings = Settings.from_env()
        if args.command == "demo":
            report = run_demo(args.db.parent)
            emit(report)
            return 0 if report["passed"] else 1
        if args.command == "doctor":
            report = doctor(settings)
            emit(report)
            return 0 if report["ready"] else 1
        if args.command == "evaluate":
            from faq_ai.evaluation import DATA_DIR, evaluate
            report = evaluate(settings, args.dataset or DATA_DIR / "cases.json",
                              args.protocol or DATA_DIR / "protocol.json", on_case=emit)
            args.report.parent.mkdir(parents=True, exist_ok=True)
            args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
            emit({"summary": report["summary"], "report": str(args.report),
                  "protocol_status": report["manifest"]["protocol_status"]})
            return 0 if report["summary"]["passed"] else 1
        scope = Scope(account_id=args.account, agent_id=args.agent)
        validate_id(scope.account_id)
        validate_id(scope.agent_id)
        store = Store(args.db)
        try:
            if args.command == "status":
                emit(store.status(scope))
            elif args.command == "delete":
                validate_id(args.document)
                emit({"deleted": store.delete(scope, args.document), "knowledge_version": store.revision(scope)})
            else:
                service = RagService(store, ollama_backend(settings), settings)
                if args.command == "ingest":
                    emit(service.ingest(scope, args.file, args.document))
                elif args.command == "ingest-text":
                    emit(service.ingest_text(scope, args.text, args.document, args.name))
                else:
                    emit(service.ask(scope, args.question).model_dump())
        finally:
            store.close()
        return 0
    except AppError as exc:
        emit({"error": {"code": exc.code, "message": str(exc)}})
    except ValidationError as exc:
        emit({"error": {"code": "invalid_configuration_or_input", "fields": [
            ".".join(str(part) for part in e["loc"]) for e in exc.errors()
        ]}})
    except (OSError, sqlite3.Error):
        emit({"error": {"code": "storage_error", "message": "Не удалось открыть файл или локальный индекс."}})
    return 2

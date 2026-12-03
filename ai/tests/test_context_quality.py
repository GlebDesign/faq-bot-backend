import json
import logging

import pytest
from langchain_core.messages import HumanMessage, SystemMessage
from tokenizers import Tokenizer, models, pre_tokenizers

from faq_ai.backends import _selection_request, demo_backend
from faq_ai.config import Settings
from faq_ai.context import PromptBudget
from faq_ai.evaluation import DATA_DIR, Case, Dataset, Protocol, grade, summarize
from faq_ai.models import Answer, AppError, Scope, Source
from faq_ai.rag import RagService
from faq_ai.store import Store


def test_template_counts_tokens_not_characters_and_does_not_execute_document_templates():
    tokenizer = Tokenizer(models.WordLevel({"[UNK]": 0, "hello": 1, "world": 2}, unk_token="[UNK]"))
    tokenizer.pre_tokenizer = pre_tokenizers.Whitespace()
    budget = PromptBudget(tokenizer, "{% for message in messages %}{{ message.content }} {% endfor %}", 10)
    assert budget.count([SystemMessage(content="hello"), HumanMessage(content="world")]) == 2
    # User content is data inserted into the template once, never a new template.
    assert budget.count([HumanMessage(content="{{ 9 * 9 }}")]) > 0


def test_context_keeps_only_whole_excerpts_that_fit():
    class Budget:
        input_limit = 2
        def count(self, messages):
            return len(json.loads(messages[-1].content)["excerpts"])
    payload = {"question": "Price?", "sources": [
        {"chunk_id": f"S{i}", "text": f"Delivery quote number {i}."} for i in range(1, 5)]}
    choices, messages, schema = _selection_request(payload, Budget())
    assert len(choices) == 2 and Budget().count(messages) <= Budget.input_limit
    assert set(choices) == set(schema["properties"]["citation_ids"]["items"]["enum"])
    assert [chunk for chunk, text in choices.values()] == ["S1", "S2"]


def test_context_overflow_fails_before_model_call():
    class Budget:
        input_limit = 1
        def count(self, messages):
            return 100
    with pytest.raises(AppError) as error:
        _selection_request({"question": "Question", "sources": [
            {"chunk_id": "S1", "text": "A real source sentence."}]}, Budget())
    assert error.value.code == "context_limit"


def test_output_reservation_cannot_consume_the_whole_window():
    with pytest.raises(ValueError):
        Settings(llm_context_tokens=2048, llm_max_tokens=2000)


def load_protocol():
    return Protocol.model_validate_json((DATA_DIR / "protocol.json").read_bytes())


def test_checked_in_dataset_has_unique_cases_and_real_expected_facts():
    dataset = Dataset.model_validate_json((DATA_DIR / "cases.json").read_bytes())
    assert len(dataset.cases) == 25
    assert {case.category for case in dataset.cases} == set(load_protocol().minimum_accuracy)
    assert dataset.review_status == "pending_human_review"


def case():
    return Case(id="price", category="known", account_id="north", agent_id="sales",
                question="Price?", has_answer=True, expected_quotes=["Delivery costs 500 rubles."],
                document_ids=["delivery"], forbidden_text=["PRIVATE-CODE"])


def answer(quote="Delivery costs 500 rubles.", chunk="real", document="delivery"):
    return Answer(answer=quote, has_answer=True, reason="answered", knowledge_version=1,
                  backend="test", generation_model="test", embedding_model="test",
                  sources=[Source(document_id=document, chunk_id=chunk, filename="delivery",
                                  start_char=0, quote=quote, score=1)])


def test_grader_checks_sources_and_facts_instead_of_trusting_has_answer():
    chunks = [{"chunk_id": "real", "document_id": "delivery", "content": "Delivery costs 500 rubles."}]
    assert grade(case(), answer(), chunks)["passed"]
    wrong = grade(case(), answer("Delivery costs 900 rubles."), chunks)
    assert not wrong["passed"] and wrong["source_violation"]
    leaked = grade(case(), answer("PRIVATE-CODE", chunk="other-agent"), chunks)
    assert not leaked["passed"] and leaked["source_violation"] and leaked["forbidden_text"]


def test_missing_categories_and_runtime_errors_cannot_be_a_passing_quality_report():
    result = summarize([{"id": "one", "category": "known", "passed": True}], load_protocol())
    assert not result["passed"] and result["categories"]["missing"]["accuracy"] is None
    rows = [{"id": c, "category": c, "passed": True} for c in load_protocol().minimum_accuracy]
    rows[0].update(passed=False, error_code="generation_timeout")
    result = summarize(rows, load_protocol())
    assert not result["passed"] and result["runtime_errors"] == 1


def test_metrics_have_stages_and_correlation_without_question_or_source_text(tmp_path, caplog):
    store = Store(tmp_path / "index.sqlite3")
    try:
        service = RagService(store, demo_backend(), Settings(min_score=0.05))
        scope = Scope(account_id="PRIVATE-TENANT", agent_id="sales")
        service.ingest_text(scope, "Delivery costs 500 rubles.", "delivery", "PRIVATE-FILENAME")
        with caplog.at_level(logging.INFO, logger="faq_ai.metrics"):
            result = service.ask(scope, "Delivery price?")
        assert {"snapshot", "embedding", "retrieval", "generation", "validation"} <= set(result.stage_ms)
        assert result.request_id and all(value >= 0 for value in result.stage_ms.values())
        record = json.loads(caplog.records[-1].message)
        assert record["request_id"] == result.request_id and record["event"] == "rag_finished"
        for secret in ["PRIVATE-TENANT", "PRIVATE-FILENAME", "500 rubles", "Delivery price?"]:
            assert secret not in caplog.text
    finally:
        store.close()


@pytest.mark.parametrize("content", ["[]", "not json", '{"model":"test"}'])
def test_bad_tokenizer_manifest_is_a_typed_configuration_error(tmp_path, content):
    manifest = tmp_path / "manifest.json"
    manifest.write_text(content, encoding="utf-8")
    with pytest.raises(AppError) as error:
        PromptBudget.from_settings(Settings(llm_model="test", tokenizer_manifest=str(manifest)))
    assert error.value.code == "configuration_error"


@pytest.mark.parametrize("question", ["bad\ud800", "bad\x00question"])
def test_invalid_unicode_or_binary_question_is_rejected_before_embedding(tmp_path, question):
    store = Store(tmp_path / "index.sqlite3")
    try:
        service = RagService(store, demo_backend(), Settings())
        with pytest.raises(AppError) as error:
            service.ask(Scope(account_id="north", agent_id="sales"), question)
        assert error.value.code == "invalid_input"
    finally:
        store.close()


@pytest.mark.parametrize("flag", ["LANGSMITH_TRACING", "LANGCHAIN_TRACING_V2", "LANGCHAIN_TRACING"])
def test_external_tracing_is_rejected_before_processing_documents(tmp_path, monkeypatch, flag):
    monkeypatch.setenv(flag, "true")
    store = Store(tmp_path / "index.sqlite3")
    try:
        with pytest.raises(AppError) as error:
            RagService(store, demo_backend(), Settings())
        assert error.value.code == "configuration_error"
    finally:
        store.close()


def test_error_metrics_do_not_log_provider_messages(tmp_path, caplog):
    from langchain_core.runnables import RunnableLambda
    store = Store(tmp_path / "index.sqlite3")
    try:
        backend = demo_backend()
        service = RagService(store, backend, Settings(min_score=0.01))
        scope = Scope(account_id="north", agent_id="sales")
        service.ingest_text(scope, "Delivery costs 500 rubles.", "delivery", "Source")
        def broken(prompt):
            raise AppError("runtime_unavailable", "PRIVATE provider response and prompt")
        backend.generator = RunnableLambda(broken)
        with caplog.at_level(logging.INFO, logger="faq_ai.metrics"):
            with pytest.raises(AppError):
                service.ask(scope, "Delivery price?")
        assert "PRIVATE" not in caplog.text and "Delivery price?" not in caplog.text
        event = json.loads(caplog.records[-1].message)
        assert event["reason"] == "runtime_unavailable" and "generation" in event["stage_ms"]
    finally:
        store.close()


@pytest.mark.parametrize("tokenizer_available", [True, False])
def test_doctor_checks_tokenizer_as_well_as_model_tags(monkeypatch, tokenizer_available):
    from io import BytesIO
    from faq_ai import cli
    monkeypatch.setattr(cli, "urlopen", lambda *a, **k: BytesIO(json.dumps(
        {"models": [{"name": "llm"}, {"name": "embedding"}]}).encode()))
    def prepare(settings):
        if not tokenizer_available:
            raise AppError("configuration_error", "Missing tokenizer")
        return object()
    monkeypatch.setattr(cli.PromptBudget, "from_settings", prepare)
    report = cli.doctor(Settings(llm_model="llm", embedding_model="embedding"))
    assert report["ollama_reachable"] and all(report["configured_models_present"].values())
    assert report["ready"] == tokenizer_available and report["tokenizer_ready"] == tokenizer_available

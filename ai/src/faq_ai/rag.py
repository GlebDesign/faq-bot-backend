import hashlib
import json
from pathlib import Path

from langchain_core.prompts import ChatPromptTemplate

from faq_ai.backends import Backend, EXTRACTIVE_PROMPT
from faq_ai.config import Settings, require_local_tracing
from faq_ai.embeddings import BoundedEmbeddings
from faq_ai.models import Answer, AnswerDraft, AppError, Scope, Source
from faq_ai.metrics import RequestMetrics
from faq_ai.parsers import ParseError, chunks_for, parse_bytes, parse_isolated
from faq_ai.store import Store, unit_vector


PROMPT = ChatPromptTemplate.from_messages([("system", EXTRACTIVE_PROMPT), ("human", "{payload}")])
PROMPT_VERSION = "faq-extractive-v2"
MAX_DOCUMENT_BYTES = 2_000_000
MAX_BINARY_DOCUMENT_BYTES = 10_000_000


def digest(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def validate_id(value: str):
    if not value.strip() or len(value) > 128 or any(ord(char) < 32 for char in value):
        raise AppError("invalid_input", "ID должен содержать 1–128 символов без управляющих знаков.")


class RagService:
    def __init__(self, store: Store, backend: Backend, settings: Settings, *, snapshot_is_current=None):
        require_local_tracing()
        self.store, self.backend, self.settings = store, backend, settings
        self.snapshot_is_current = snapshot_is_current or (
            lambda scope, revision, chunks: self.store.revision(scope) == revision
        )

    def embed(self, texts: list[str] | str, control=None) -> list[list[float]]:
        try:
            embeddings = self.backend.embeddings
            if not isinstance(texts, str):
                raw = embeddings.embed_documents(texts)
            elif control is not None and isinstance(embeddings, BoundedEmbeddings):
                raw = [embeddings.embed_query_controlled(texts, control)]
            else:
                raw = [embeddings.embed_query(texts)]
        except AppError:
            raise
        except Exception as exc:
            raise AppError("embedding_unavailable", "Не удалось получить embeddings. Проверь runtime и модель.") from exc
        expected = 1 if isinstance(texts, str) else len(texts)
        if len(raw) != expected:
            raise AppError("invalid_embedding", "Число векторов не совпало с числом фрагментов.")
        vectors = [unit_vector(v) for v in raw]
        if len({len(v) for v in vectors}) != 1:
            raise AppError("invalid_embedding", "Модель вернула векторы разных размерностей.")
        return vectors

    def ingest(self, scope: Scope, path: Path, document_id: str) -> dict:
        validate_id(document_id)
        kind = path.suffix.lower().lstrip(".")
        if kind not in {"txt", "md", "pdf", "docx"}:
            raise AppError("unsupported_format", "Supported formats: UTF-8 TXT/MD, text PDF and DOCX.")
        limit = MAX_DOCUMENT_BYTES if kind in {"txt", "md"} else MAX_BINARY_DOCUMENT_BYTES
        try:
            with path.open("rb") as file:
                raw = file.read(limit + 1)
        except OSError as exc:
            raise AppError("file_error", "Cannot read source file.") from exc
        if len(raw) > limit:
            raise AppError("file_too_large", "Source exceeds its format's byte limit.")
        try:
            sections = (parse_isolated(raw, kind) if kind in {"pdf", "docx"}
                        else parse_bytes(raw, kind))
        except ParseError as exc:
            if exc.code == "empty_document":
                raise AppError("invalid_document", "Source text is empty.") from exc
            raise
        return self._index_sections(scope, sections, document_id, path.name)

    def ingest_text(self, scope: Scope, text: str, document_id: str, name: str) -> dict:
        validate_id(document_id)
        name = name.strip()
        if not name or len(name) > 128 or any(ord(char) < 32 for char in name):
            raise AppError("invalid_input", "Укажи название источника: 1–128 символов без управляющих знаков.")
        try:
            size = len(text.encode("utf-8"))
        except UnicodeEncodeError as exc:
            raise AppError("invalid_encoding", "Текст должен кодироваться в UTF-8.") from exc
        if size > MAX_DOCUMENT_BYTES:
            raise AppError("file_too_large", "Текст превышает лимит 2 MB в UTF-8.")
        if not text.strip() or "\x00" in text:
            raise AppError("invalid_document", "Text is empty or contains binary characters.")
        sections = parse_bytes(text.encode("utf-8"), "text")
        return self._index_sections(scope, sections, document_id, name)

    def _index_sections(self, scope, sections, document_id, source_name):
        fingerprint = digest(json.dumps([
            "parser-chunks-v2", [(s.text, s.page, s.heading, s.offset) for s in sections],
            source_name, self.backend.embedding_key, self.settings.chunk_size, self.settings.chunk_overlap,
        ], ensure_ascii=False))
        try:
            chunks = chunks_for(sections, document_id, fingerprint,
                                self.settings.chunk_size, self.settings.chunk_overlap)
        except ParseError as exc:
            if exc.code == "chunk_limit":
                raise AppError("document_limit", "Source exceeds the 1000 chunk limit.") from exc
            raise
        vectors = self.embed([chunk["content"] for chunk in chunks])
        revision = self.store.replace(scope, document_id, source_name, fingerprint,
                                      self.backend.embedding_key, chunks, vectors)
        return {"document_id": document_id, "chunks": len(chunks), "knowledge_version": revision,
                "backend": self.backend.name, "embedding_key": self.backend.embedding_key}

    def ask(self, scope: Scope, question: str, control=None, *, revision=None, history=()) -> Answer:
        metrics = RequestMetrics()
        try:
            if control is not None:
                control.check()
            return self._ask(scope, question, metrics, control, revision, history)
        except AppError as exc:
            metrics.finish(exc.code)
            raise

    def _ask(self, scope, question, metrics, control, expected_revision, history):
        if not question.strip() or len(question) > 2000:
            raise AppError("invalid_input", "Вопрос должен содержать 1–2000 символов.")
        try:
            question.encode("utf-8")
        except UnicodeEncodeError as exc:
            raise AppError("invalid_input", "Question must contain valid UTF-8 text.") from exc
        if "\x00" in question:
            raise AppError("invalid_input", "Question contains a binary character.")
        with metrics.measure("snapshot"):
            revision, chunks = self.store.snapshot(scope)
            if expected_revision is not None and revision != expected_revision:
                raise AppError("knowledge_changed", "Knowledge revision is no longer active.")

        def result(reason, claims=None, sources=None, usage=None):
            if not self.snapshot_is_current(scope, revision, chunks):
                raise AppError("knowledge_changed", "Знания изменились во время запроса. Повтори вопрос.")
            usage = usage or {}
            available = all(type(usage.get(k)) is int and usage[k] >= 0
                            for k in ("input_tokens", "output_tokens"))
            stages, elapsed = metrics.finish(reason, bool(claims))
            return Answer(
                request_id=metrics.request_id, stage_ms=stages,
                prompt_tokens=usage.get("_prompt_tokens"),
                answer="\n".join(f"{c.quote} [{i}]"
                                 for i, c in enumerate(claims, 1))
                       if claims else "В доступных материалах нет подтверждённого ответа на этот вопрос.",
                has_answer=bool(claims), reason=reason, sources=sources or [],
                knowledge_version=revision, backend=self.backend.name,
                generation_model=self.backend.generation_model, embedding_model=self.backend.embedding_key,
                prompt_version=PROMPT_VERSION,
                usage_available=available,
                input_tokens=usage["input_tokens"] if available else None,
                output_tokens=usage["output_tokens"] if available else None,
                elapsed_ms=elapsed,
            )

        if not chunks:
            return result("empty_knowledge")
        if any(c["embedding_key"] != self.backend.embedding_key for c in chunks):
            raise AppError("stale_index", "Индекс построен другой embedding-конфигурацией. Переиндексируй все документы агента.")
        with metrics.measure("embedding"):
            previous = next((message["text"] for message in reversed(history) if message["role"] == "user"), "")
            retrieval_query = f"{question}\n{previous[:500]}" if previous else question
            query = self.embed(retrieval_query, control)[0]
        if control is not None:
            control.check()
        if any(c["dimension"] != len(query) for c in chunks):
            raise AppError("stale_index", "Размерность embeddings изменилась. Нужна переиндексация.")
        with metrics.measure("retrieval"):
            ranked = []
            for chunk in chunks:
                vector = json.loads(chunk["vector"])
                score = sum(a * b for a, b in zip(query, vector, strict=True))
                if score >= self.settings.min_score:
                    ranked.append({**chunk, "score": score})
            ranked.sort(key=lambda c: (-c["score"], c["chunk_id"]))
            selected, budget = [], self.settings.context_chars
            for chunk in ranked[:self.settings.top_k]:
                if len(chunk["content"]) <= budget:
                    selected.append(chunk)
                    budget -= len(chunk["content"])
        if not selected:
            return result("insufficient_evidence")
        # Use short IDs in the prompt; return the original chunk IDs in sources.
        by_id = {f"S{i}": chunk for i, chunk in enumerate(selected, 1)}
        request = {"question": question, "sources": [
            {"chunk_id": reference, "text": chunk["content"]} for reference, chunk in by_id.items()
        ]}
        if history:
            request["history"] = history
        payload = json.dumps(request, ensure_ascii=False)
        with metrics.measure("generation"):
            draft, usage = (PROMPT | self.backend.generator).invoke(
                {"payload": payload}, config={"configurable": {"call_control": control}})
        if control is not None:
            control.check()
        for key in ("queue", "inference"):
            value = usage.get(f"_{key}_ms") if isinstance(usage, dict) else None
            if type(value) in (float, int) and value >= 0:
                metrics.stages[key] = value
        with metrics.measure("validation"):
            reason, claims, sources = self._validate_draft(draft, by_id)
        return result(reason, claims, sources, usage)

    @staticmethod
    def _validate_draft(draft, by_id):
        if not isinstance(draft, AnswerDraft):
            raise AppError("invalid_model_output", "Model returned an invalid answer structure.")
        if not draft.has_answer:
            return "insufficient_evidence", None, []
        sources = []
        for claim in draft.claims:
            chunk = by_id.get(claim.chunk_id)
            if chunk is None or " ".join(claim.quote.split()) not in " ".join(chunk["content"].split()):
                return "invalid_citations", None, []
            sources.append(Source(document_id=chunk["document_id"], chunk_id=chunk["chunk_id"],
                                  filename=chunk["filename"], start_char=chunk["start_char"],
                                  document_version=chunk.get("document_version", 0),
                                  quote=claim.quote, score=round(chunk["score"], 5),
                                  page=chunk.get("page", 0), heading=chunk.get("heading", "")))
        return "answered", draft.claims, sources

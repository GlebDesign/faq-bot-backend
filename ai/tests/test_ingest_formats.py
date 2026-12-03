import sqlite3

import pytest

from faq_ai.backends import demo_backend
from faq_ai.config import Settings
from faq_ai.models import AppError, Scope
from faq_ai.rag import RagService
from faq_ai.store import Store
from test_parsers import docx, pdf


@pytest.mark.parametrize("extension,raw,page,heading", [
    ("txt", b"Delivery costs 500 rubles.", 0, ""),
    ("md", b"# Conditions\n\nDelivery costs 500 rubles.", 0, "Conditions"),
    ("pdf", pdf("Delivery costs 500 rubles."), 1, ""),
    ("docx", docx('<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr>'
                  '<w:r><w:t>Conditions</w:t></w:r></w:p><w:tbl><w:tr><w:tc><w:p>'
                  '<w:r><w:t>Delivery costs 500 rubles.</w:t></w:r></w:p></w:tc></w:tr></w:tbl>'),
     0, "Conditions"),
])
def test_real_file_ingest_keeps_page_heading_and_repeatable_chunk_ids(tmp_path, extension, raw, page, heading):
    store = Store(tmp_path / "index.sqlite3")
    try:
        scope = Scope(account_id="north", agent_id="sales")
        service = RagService(store, demo_backend(), Settings(min_score=0.1))
        path = tmp_path / f"delivery.{extension}"
        path.write_bytes(raw)
        first = service.ingest(scope, path, "delivery")
        before = store.snapshot(scope)[1]
        again = service.ingest(scope, path, "delivery")
        assert first["knowledge_version"] == again["knowledge_version"]
        assert [row["chunk_id"] for row in before] == [row["chunk_id"] for row in store.snapshot(scope)[1]]
        response = service.ask(scope, "Delivery price?")
        assert response.has_answer and "500" in response.answer
        source = response.sources[0]
        assert source.filename == path.name and source.page == page and source.heading == heading
        chunk = next(row for row in before if row["chunk_id"] == source.chunk_id)
        assert source.quote in chunk["content"] and source.start_char == chunk["start_char"]
    finally:
        store.close()


@pytest.mark.parametrize("extension,raw,code", [
    ("pdf", b"bad pdf", "corrupt_pdf"),
    ("pdf", pdf(), "scanned_or_empty_pdf"),
    ("docx", b"bad zip", "corrupt_docx"),
])
def test_parse_failure_keeps_previous_knowledge(tmp_path, extension, raw, code):
    store = Store(tmp_path / "index.sqlite3")
    try:
        scope = Scope(account_id="north", agent_id="sales")
        service = RagService(store, demo_backend(), Settings(min_score=0.1))
        service.ingest_text(scope, "Delivery costs 500 rubles.", "delivery", "Source")
        revision = store.revision(scope)
        path = tmp_path / f"bad.{extension}"
        path.write_bytes(raw)
        with pytest.raises(AppError) as error:
            service.ingest(scope, path, "delivery")
        assert error.value.code == code
        assert store.revision(scope) == revision
        assert "500" in service.ask(scope, "Delivery price?").answer
    finally:
        store.close()


def test_old_sqlite_index_is_upgraded_without_losing_knowledge(tmp_path):
    path = tmp_path / "legacy.sqlite3"
    old = sqlite3.connect(path)
    old.executescript("""
        CREATE TABLE scopes(account TEXT, agent TEXT, revision INTEGER, PRIMARY KEY(account,agent));
        CREATE TABLE documents(account TEXT,agent TEXT,document_id TEXT,filename TEXT,fingerprint TEXT,
          embedding_key TEXT,dimension INTEGER,PRIMARY KEY(account,agent,document_id));
        CREATE TABLE chunks(account TEXT,agent TEXT,document_id TEXT,chunk_id TEXT,content TEXT,start_char INTEGER,
          vector TEXT,PRIMARY KEY(account,agent,chunk_id),
          FOREIGN KEY(account,agent,document_id) REFERENCES documents(account,agent,document_id) ON DELETE CASCADE);
        INSERT INTO scopes VALUES('north','sales',7);
        INSERT INTO documents VALUES('north','sales','delivery','Source','old','legacy',2);
        INSERT INTO chunks VALUES('north','sales','delivery','old-id','Delivery costs 500 rubles.',0,'[1,0]');
    """)
    old.close()
    store = Store(path)
    try:
        scope = Scope(account_id="north", agent_id="sales")
        revision, chunks = store.snapshot(scope)
        assert revision == 7 and len(chunks) == 1 and chunks[0]["chunk_id"] == "old-id"
        assert chunks[0]["page"] == 0 and chunks[0]["heading"] == ""
        service = RagService(store, demo_backend(), Settings(min_score=0.1))
        result = service.ingest_text(scope, "Delivery costs 500 rubles.", "delivery", "Source")
        assert result["knowledge_version"] == 8
        assert "500" in service.ask(scope, "Delivery price?").answer
    finally:
        store.close()

"""Index documents authorized by Go and durably retain results across redelivery."""

import json
import logging
import os
import sqlite3
import time
from contextlib import closing, contextmanager
from pathlib import Path

from faq_ai.index_job import IndexJob, InvalidIndexJob, decode_job, prepare_index
from faq_ai.job_worker import Delivery, TRANSIENT_PARSE
from faq_ai.local_knowledge import canonical, job_key
from faq_ai.models import AppError
from faq_ai.parsers import ParseError
from faq_ai.worker_api import WorkerAPIUnavailable, WorkerJobRejected

LOG = logging.getLogger(__name__)


class IndexJournal:
    """Store prepared embeddings and the exact receipt on a persistent worker volume."""

    def __init__(self, path: Path):
        self.path = path
        path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        try:
            handle = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        except FileExistsError:
            pass
        else:
            os.close(handle)
        with self.transaction(write=True) as db:
            db.execute("""
                CREATE TABLE IF NOT EXISTS backend_index (
                    job TEXT NOT NULL, attempt INTEGER NOT NULL, request TEXT NOT NULL,
                    prepared TEXT, receipt TEXT,
                    PRIMARY KEY (job, attempt)
                )
            """)

    @contextmanager
    def transaction(self, *, write=False):
        with closing(sqlite3.connect(self.path, timeout=5)) as db, db:
            if write:
                db.execute("BEGIN IMMEDIATE")
            yield db

    @staticmethod
    def _load(db, job):
        row = db.execute("SELECT request, prepared, receipt FROM backend_index WHERE job=? AND attempt=?",
                         job_key(job)).fetchone()
        if row is None:
            return None, None
        if row[0] != canonical(job.model_dump()):
            raise WorkerJobRejected("Broker delivery differs from the verified job")
        return tuple(json.loads(value) if value is not None else None for value in row[1:])

    def load(self, job):
        with self.transaction() as db:
            return self._load(db, job)

    def registered_chunks(self, scope, manifest):
        chunks = []
        try:
            with self.transaction() as db:
                db.execute("BEGIN")
                for doc, version, name, job, attempt, chunk_ids in manifest:
                    row = db.execute(
                        "SELECT request, prepared, receipt FROM backend_index WHERE job=? AND attempt=?",
                        (job, attempt),
                    ).fetchone()
                    if row is None or any(value is None for value in row):
                        raise AppError("stale_index", "Active index is missing from this worker volume.")
                    request, prepared, receipt = map(json.loads, row)
                    if (request["account_id"].lower() != scope.account_id.lower()
                            or request["agent_id"].lower() != scope.agent_id.lower()
                            or request["document_id"].lower() != doc or request["document_version"] != version
                            or receipt["status"] != "completed"
                            or {chunk["chunk_id"] for chunk in prepared["chunks"]} != set(chunk_ids)):
                        raise AppError("stale_index", "Stored index does not match the Go chunk registry.")
                    chunks.extend(dict(
                        chunk, document_id=doc, document_version=version, filename=name,
                        vector=canonical(vector), dimension=len(vector), embedding_key=prepared["embedding_key"],
                    ) for chunk, vector in zip(prepared["chunks"], prepared["vectors"], strict=True))
        except sqlite3.Error as exc:
            raise AppError("runtime_unavailable", "Could not read the AI index.") from exc
        return chunks

    def remember_prepared(self, job, value):
        with self.transaction(write=True) as db:
            db.execute("INSERT OR IGNORE INTO backend_index VALUES (?, ?, ?, ?, NULL)",
                       (*job_key(job), canonical(job.model_dump()), canonical(value)))
            return self._load(db, job)

    def remember_failure(self, job):
        with self.transaction(write=True) as db:
            db.execute("INSERT OR IGNORE INTO backend_index VALUES (?, ?, ?, NULL, ?)",
                       (*job_key(job), canonical(job.model_dump()), canonical(job.failed())))
            return self._load(db, job)

    def remember_registration(self, job):
        with self.transaction(write=True) as db:
            prepared, receipt = self._load(db, job)
            if receipt is not None:
                return receipt
            result = job.completed(len(prepared["chunks"]))
            db.execute("UPDATE backend_index SET receipt=? WHERE job=? AND attempt=?",
                       (canonical(result), *job_key(job)))
            return result


class BackendIndexWorker:
    def __init__(self, api, journal: IndexJournal, backend, settings):
        self.api = api
        self.journal = journal
        self.backend = backend
        self.settings = settings

    def _prepare(self, job):
        try:
            raw, kind = self.api.read_original(job)
        except ParseError:
            # The original route already authenticated and verified the job.
            return self.journal.remember_failure(job)
        for attempt in range(3):
            try:
                batch = prepare_index(job, raw, kind, embeddings=self.backend.embeddings, settings=self.settings)
            except AppError as exc:
                LOG.warning("index_processing_error attempt=%s error=%s", attempt + 1, exc.code)
                permanent = (isinstance(exc, ParseError) and exc.code not in TRANSIENT_PARSE
                             or exc.code == "embedding_dimension_mismatch")
                if permanent or attempt == 2:
                    return self.journal.remember_failure(job)
                time.sleep(0.25 * (attempt + 1))
            else:
                return self.journal.remember_prepared(job, {
                    "chunks": batch.chunks, "vectors": batch.vectors,
                    "embedding_key": self.backend.embedding_key,
                })

    def handle(self, body: bytes, routing_key: str) -> Delivery:
        try:
            job = decode_job(body, routing_key)
            if not isinstance(job, IndexJob):
                raise WorkerJobRejected("No Go worker route for this event")
            prepared, receipt = self.journal.load(job)
            if prepared is None and receipt is None:
                prepared, receipt = self._prepare(job)
            if receipt is not None:
                return Delivery(receipt)
            self.api.register_chunks(job, prepared["chunks"])
            return Delivery(self.journal.remember_registration(job))
        except (InvalidIndexJob, WorkerJobRejected) as exc:
            LOG.warning("backend_index_rejected reason=%s", str(exc))
            return Delivery(rejected=True)
        except sqlite3.OperationalError as exc:
            raise WorkerAPIUnavailable("Index journal is unavailable") from exc

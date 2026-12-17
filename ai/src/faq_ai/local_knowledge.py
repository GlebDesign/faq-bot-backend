"""SQLite integration fixture for the worker and revision-scoped RAG."""

import json
import sqlite3
from contextlib import contextmanager, closing
from pathlib import Path

from faq_ai.models import AppError, Scope


class UnknownJob(ValueError):
    pass


class StaleJob(ValueError):
    pass


def canonical(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"), allow_nan=False)


def scope_key(job):
    return job.account_id.lower(), job.agent_id.lower()


def job_key(job):
    return job.job_id.lower(), job.attempt


def resource_key(job):
    return (*scope_key(job), job.document_id.lower() if hasattr(job, "document_id")
            else "coverage:" + job.coverage_run_id.lower())


class LocalKnowledge:
    """Local fixture authority and durable AI store. Uses one transaction per operation."""

    def __init__(self, path: Path):
        self.path = Path(path)
        self.path.parent.mkdir(parents=True, exist_ok=True)
        with closing(self.connect()) as db:
            db.executescript("""
                CREATE TABLE IF NOT EXISTS authorization (
                    job TEXT, attempt INTEGER, account TEXT, agent TEXT, resource TEXT,
                    body TEXT NOT NULL, source TEXT,
                    PRIMARY KEY(job, attempt)
                );
                CREATE TABLE IF NOT EXISTS targets (
                    account TEXT, agent TEXT, resource TEXT, job TEXT NOT NULL, attempt INTEGER NOT NULL,
                    PRIMARY KEY(account, agent, resource),
                    FOREIGN KEY(job, attempt) REFERENCES authorization(job, attempt)
                );
                CREATE TABLE IF NOT EXISTS receipts (
                    job TEXT, attempt INTEGER, payload TEXT NOT NULL,
                    PRIMARY KEY(job, attempt),
                    FOREIGN KEY(job, attempt) REFERENCES authorization(job, attempt)
                );
                CREATE TABLE IF NOT EXISTS indexed_versions (
                    account TEXT, agent TEXT, document TEXT, version INTEGER, filename TEXT NOT NULL,
                    embedding_key TEXT NOT NULL, chunks TEXT NOT NULL,
                    PRIMARY KEY(account, agent, document, version)
                );
                CREATE TABLE IF NOT EXISTS active (
                    account TEXT, agent TEXT, revision INTEGER NOT NULL,
                    PRIMARY KEY(account, agent)
                );
                CREATE TABLE IF NOT EXISTS visible (
                    account TEXT, agent TEXT, document TEXT, version INTEGER NOT NULL,
                    PRIMARY KEY(account, agent, document),
                    FOREIGN KEY(account, agent, document, version) REFERENCES indexed_versions
                );
                CREATE TABLE IF NOT EXISTS coverage_questions (
                    account TEXT, agent TEXT, resource TEXT, revision INTEGER, questions TEXT NOT NULL,
                    PRIMARY KEY(account, agent, resource, revision)
                );
                CREATE TABLE IF NOT EXISTS coverage_progress (
                    account TEXT, agent TEXT, resource TEXT, revision INTEGER, ordinal INTEGER,
                    result TEXT NOT NULL,
                    PRIMARY KEY(account, agent, resource, revision, ordinal)
                );
            """)

    def connect(self):
        db = sqlite3.connect(self.path, timeout=5)
        db.execute("PRAGMA foreign_keys = ON")
        return db

    @contextmanager
    def transaction(self, *, write=False):
        with closing(self.connect()) as db, db:
            db.execute("BEGIN IMMEDIATE" if write else "BEGIN")
            yield db

    def authorize_fixture(self, job, source=None):
        """Register a trusted test job outside the broker input path."""
        body = canonical(job.model_dump())
        key = job_key(job)
        resource = resource_key(job)
        metadata = canonical(source) if source is not None else None
        with self.transaction(write=True) as db:
            existing = db.execute(
                "SELECT body, source FROM authorization WHERE job=? AND attempt=?", key
            ).fetchone()
            if existing is not None:
                if existing != (body, metadata):
                    raise ValueError("Conflicting fixture for the same job")
                return
            current = db.execute(
                """SELECT a.body FROM targets t JOIN authorization a USING(job, attempt)
                   WHERE t.account=? AND t.agent=? AND t.resource=?""", resource
            ).fetchone()
            if current is not None:
                previous = json.loads(current[0])
                if (job.knowledge_revision, job.attempt) <= (previous["knowledge_revision"], previous["attempt"]):
                    raise ValueError("Fixture target must advance")
                if previous["event_type"] == "document.delete" and job.event_type != "document.delete":
                    raise ValueError("Deleted fixture document cannot be indexed again")
            db.execute("INSERT INTO authorization VALUES (?, ?, ?, ?, ?, ?, ?)",
                       (*key, *resource, body, metadata))
            db.execute("""INSERT INTO targets VALUES (?, ?, ?, ?, ?)
                          ON CONFLICT(account, agent, resource) DO UPDATE
                          SET job=excluded.job, attempt=excluded.attempt""", (*resource, *key))
            if job.event_type == "document.delete":
                deleted = db.execute(
                    "DELETE FROM visible WHERE account=? AND agent=? AND document=?", resource
                )
                if deleted.rowcount:
                    db.execute("UPDATE active SET revision=revision+1 WHERE account=? AND agent=?",
                               scope_key(job))

    def _checked_job(self, db, job):
        key = job_key(job)
        row = db.execute("SELECT body, source FROM authorization WHERE job=? AND attempt=?", key).fetchone()
        if row is None or row[0] != canonical(job.model_dump()):
            raise UnknownJob("Job identity is absent or mismatched")
        current = db.execute(
            "SELECT job, attempt FROM targets WHERE account=? AND agent=? AND resource=?", resource_key(job)
        ).fetchone()
        if current != key:
            raise StaleJob("Job has been superseded")
        if job.event_type == "coverage.run" and self._revision(db, scope_key(job)) != job.knowledge_revision:
            raise StaleJob("Coverage revision has been superseded")
        return json.loads(row[1]) if row[1] else None

    def start_job(self, job):
        with self.transaction() as db:
            source = self._checked_job(db, job)
            row = db.execute("SELECT payload FROM receipts WHERE job=? AND attempt=?", job_key(job)).fetchone()
            return (json.loads(row[0]) if row else None), source

    def commit_result(self, job, result, *, batch=None, filename=None, embedding_key=None):
        """Persist the effect and receipt atomically. Recheck authorization after inference."""
        with self.transaction(write=True) as db:
            self._checked_job(db, job)
            row = db.execute("SELECT payload FROM receipts WHERE job=? AND attempt=?", job_key(job)).fetchone()
            if row:
                return json.loads(row[0])
            if batch is not None:
                if batch.job != job:
                    raise ValueError("Batch belongs to a different job")
                rows = [dict(chunk, vector=canonical(vector), dimension=len(vector), embedding_key=embedding_key)
                        for chunk, vector in zip(batch.chunks, batch.vectors, strict=True)]
                version_key = (*resource_key(job), job.document_version)
                payload = canonical(rows)
                old = db.execute(
                    """SELECT filename, embedding_key, chunks FROM indexed_versions
                       WHERE account=? AND agent=? AND document=? AND version=?""", version_key
                ).fetchone()
                if old is not None:
                    if old != (filename, embedding_key, payload):
                        raise ValueError("Indexed document version is immutable")
                else:
                    db.execute("INSERT INTO indexed_versions VALUES (?, ?, ?, ?, ?, ?, ?)",
                               (*version_key, filename, embedding_key, payload))
            elif job.event_type == "document.delete" and result["status"] == "completed":
                db.execute(
                    """DELETE FROM indexed_versions WHERE account=? AND agent=? AND document=? AND version<=?""",
                    (*resource_key(job), job.document_version),
                )
            db.execute("INSERT INTO receipts VALUES (?, ?, ?)", (*job_key(job), canonical(result)))
            return result

    def activate_fixture(self, scope: Scope, revision: int, documents: dict[str, int]):
        """Publish the complete test snapshot. Production activation belongs to Go."""
        key = (scope.account_id.lower(), scope.agent_id.lower())
        with self.transaction(write=True) as db:
            if revision <= self._revision(db, key):
                raise ValueError("Snapshot revision must increase")
            for document in documents:
                row = db.execute(
                    """SELECT a.body FROM targets t JOIN authorization a USING(job, attempt)
                       WHERE t.account=? AND t.agent=? AND t.resource=?""",
                    (*key, document.lower()),
                ).fetchone()
                if row and json.loads(row[0])["event_type"] == "document.delete":
                    raise ValueError("Deleted document cannot be activated")
            db.execute("DELETE FROM visible WHERE account=? AND agent=?", key)
            db.executemany("INSERT INTO visible VALUES (?, ?, ?, ?)",
                           [(*key, doc.lower(), ver) for doc, ver in documents.items()])
            db.executemany(
                "DELETE FROM indexed_versions WHERE account=? AND agent=? AND document=? AND version<?",
                [(*key, doc.lower(), ver) for doc, ver in documents.items()],
            )
            db.execute("""INSERT INTO active VALUES (?, ?, ?) ON CONFLICT(account, agent)
                          DO UPDATE SET revision=excluded.revision""", (*key, revision))

    @staticmethod
    def _revision(db, key):
        row = db.execute("SELECT revision FROM active WHERE account=? AND agent=?", key).fetchone()
        return row[0] if row else 0

    def revision(self, scope: Scope):
        with self.transaction() as db:
            return self._revision(db, (scope.account_id.lower(), scope.agent_id.lower()))

    def snapshot(self, scope: Scope):
        key = (scope.account_id.lower(), scope.agent_id.lower())
        with self.transaction() as db:
            revision = self._revision(db, key)
            records = db.execute(
                """SELECT document, version, filename, chunks
                   FROM visible JOIN indexed_versions USING(account, agent, document, version)
                   WHERE account=? AND agent=? ORDER BY document""", key,
            )
            return revision, [dict(chunk, document_id=doc, document_version=version, filename=name)
                              for doc, version, name, chunks in records for chunk in json.loads(chunks)]

    def coverage_checkpoint(self, job, *, questions=None, item=None):
        key = (*resource_key(job), job.knowledge_revision)
        with self.transaction(write=questions is not None or item is not None) as db:
            self._checked_job(db, job)
            if questions is not None:
                db.execute("INSERT OR IGNORE INTO coverage_questions VALUES (?, ?, ?, ?, ?)",
                           (*key, canonical(questions)))
            if item is not None:
                ordinal, value = item
                db.execute("INSERT OR IGNORE INTO coverage_progress VALUES (?, ?, ?, ?, ?, ?)",
                           (*key, ordinal, canonical(value)))
            row = db.execute(
                """SELECT questions FROM coverage_questions
                   WHERE account=? AND agent=? AND resource=? AND revision=?""", key,
            ).fetchone()
            progress = db.execute(
                """SELECT ordinal, result FROM coverage_progress
                   WHERE account=? AND agent=? AND resource=? AND revision=?""", key,
            )
            return (json.loads(row[0]) if row else None), {n: json.loads(value) for n, value in progress}

    def checked_snapshot(self, scope: Scope, revision: int):
        current, chunks = self.snapshot(scope)
        if current != revision:
            raise AppError("knowledge_changed", "Knowledge revision is no longer active.")
        return chunks

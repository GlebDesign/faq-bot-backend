"""Use Go's published revision and registered chunk IDs as the RAG visibility boundary."""

import psycopg

from faq_ai.models import AppError


# Pick the newest ready version at the active revision, even if current_version
# has already advanced past a pending revision barrier. Match Go's citation rules.
MANIFEST = """
 WITH agent AS (
   SELECT account_id, id, active_knowledge_revision AS revision
   FROM agents WHERE account_id=%s AND id=%s AND status='published' AND deleted_at IS NULL
 )
 SELECT a.revision, v.document_id::text, v.version, v.name,
        j.id::text, j.attempt, ARRAY(SELECT jsonb_object_keys(i.chunks))
 FROM agent a
 LEFT JOIN LATERAL (
   SELECT DISTINCT ON (d.id) d.id AS document_id, d.name, v.version, v.current_job_id
   FROM documents d JOIN document_versions v
     ON (v.account_id,v.agent_id,v.document_id)=(d.account_id,d.agent_id,d.id)
   WHERE (d.account_id,d.agent_id)=(a.account_id,a.id) AND d.tombstoned_at IS NULL
     AND v.version<=d.current_version AND v.status='ready' AND v.knowledge_revision<=a.revision
   ORDER BY d.id, v.version DESC
 ) v ON true
 LEFT JOIN jobs j ON j.id=v.current_job_id AND (j.account_id,j.agent_id)=(a.account_id,a.id)
   AND j.document_id=v.document_id AND j.document_version=v.version
   AND j.knowledge_revision<=a.revision AND j.status='completed'
   AND j.event_type IN ('document.index','document.reindex')
 LEFT JOIN document_index_chunks i ON i.job_id=j.id
 ORDER BY v.document_id
"""


class BackendKnowledge:
    def __init__(self, journal, dsn):
        self.journal = journal
        self.dsn = dsn

    def _manifest(self, scope):
        try:
            with psycopg.connect(
                self.dsn, connect_timeout=3,
                options="-c default_transaction_read_only=on -c statement_timeout=3000",
            ) as conn:
                rows = conn.execute(MANIFEST, (scope.account_id, scope.agent_id)).fetchall()
        except psycopg.Error as exc:
            raise AppError("runtime_unavailable", "Could not read the Go knowledge snapshot.") from exc
        return (rows[0][0], [row[1:] for row in rows if row[1] is not None]) if rows else (0, [])

    def snapshot(self, scope):
        revision, manifest = self._manifest(scope)
        if any(not entry[-1] for entry in manifest):
            raise AppError("stale_index", "An active document has no registered chunks.")
        return revision, self.journal.registered_chunks(scope, manifest)

    def snapshot_is_current(self, scope, revision, chunks):
        current, manifest = self._manifest(scope)
        if current != revision or any(not entry[-1] for entry in manifest):
            return False
        expected = {(doc, version, cid) for doc, version, _, _, _, ids in manifest for cid in ids}
        return expected == {(chunk["document_id"], chunk["document_version"], chunk["chunk_id"])
                            for chunk in chunks}

"""Client for the Go service's private document worker API."""

import ssl
from pathlib import Path
from urllib.parse import urlsplit

import httpx

from faq_ai.index_job import IndexJob
from faq_ai.parsers import MAX_SOURCE_BYTES, ParseError

MIME_KINDS = {
    "text/plain": "txt",
    "application/pdf": "pdf",
    "application/vnd.openxmlformats-officedocument.wordprocessingml.document": "docx",
}
CHUNK_FIELDS = ("chunk_id", "number", "content", "page", "heading", "start_char")


class WorkerAPIUnavailable(RuntimeError):
    """Keep the broker delivery open when the service cannot be contacted."""


class WorkerJobRejected(ValueError):
    """The service rejected the job or its registered chunks."""


class WorkerAPI:
    def __init__(self, base_url: str, tls_dir: Path, *, timeout: float = 10):
        url = urlsplit(base_url)
        if (url.scheme != "https" or not url.hostname or url.username or url.password
                or url.path not in {"", "/"} or url.query or url.fragment):
            raise ValueError("Worker API URL must be an HTTPS origin")
        tls = ssl.create_default_context(cafile=str(tls_dir / "server-ca.crt"))
        tls.minimum_version = ssl.TLSVersion.TLSv1_2
        tls.load_cert_chain(tls_dir / "client.crt", tls_dir / "client.key")
        self.client = httpx.Client(base_url=base_url, verify=tls, timeout=timeout,
                                   follow_redirects=False, trust_env=False)

    def close(self):
        self.client.close()

    @staticmethod
    def _params(job: IndexJob):
        return job.model_dump(exclude={"job_id", "schema_version"})

    @staticmethod
    def _check(status, expected, operation):
        if status == expected:
            return
        if status in {404, 410}:
            raise WorkerJobRejected(f"{operation}: job unknown or superseded (HTTP {status})")
        if status in {400, 409, 413, 415, 422}:
            raise WorkerJobRejected(f"{operation}: Go rejected the request (HTTP {status})")
        # Authentication failures and service outages require operator action or retry.
        raise WorkerAPIUnavailable(f"Worker API unavailable (HTTP {status})")

    def read_original(self, job: IndexJob):
        path = f"/internal/v1/document-jobs/{job.job_id}/original"
        try:
            with self.client.stream("GET", path, params=self._params(job)) as response:
                self._check(response.status_code, 200, "original")
                mime = response.headers.get("content-type", "").split(";", 1)[0].strip().lower()
                kind = MIME_KINDS.get(mime)
                if kind is None:
                    raise ParseError("unsupported_format")
                raw = bytearray()
                for block in response.iter_bytes(chunk_size=65536):
                    if len(raw) + len(block) > MAX_SOURCE_BYTES:
                        raise ParseError("file_size_limit")
                    raw.extend(block)
                return bytes(raw), kind
        except httpx.RequestError as exc:
            raise WorkerAPIUnavailable("Could not read the original from Go") from exc

    def register_chunks(self, job: IndexJob, chunks):
        path = f"/internal/v1/document-jobs/{job.job_id}/chunks"
        # The Go decoder rejects fields belonging only to the AI index, such as vectors.
        body = [{key: chunk[key] for key in CHUNK_FIELDS} for chunk in chunks]
        try:
            with self.client.stream("PUT", path, params=self._params(job), json=body) as response:
                self._check(response.status_code, 204, "chunks")
        except httpx.RequestError as exc:
            raise WorkerAPIUnavailable("Could not register chunks with Go") from exc

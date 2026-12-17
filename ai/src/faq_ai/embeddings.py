import asyncio
import threading
import time
from contextlib import suppress

from langchain_core.embeddings import Embeddings

from faq_ai.generation import CallControl
from faq_ai.models import AppError
from faq_ai.store import unit_vector


class BoundedEmbeddings(Embeddings):
    def __init__(self, inner, dimension=None, batch=16, concurrency=1, timeout=60, *, query_factory=None):
        self.query_factory = query_factory
        self.inner, self.dimension, self.batch = inner, dimension, batch
        self.gate, self.timeout = threading.BoundedSemaphore(concurrency), timeout

    def _invoke(self, texts, query=False):
        if not self.gate.acquire(timeout=self.timeout):
            raise AppError("embedding_busy", "Превышено время ожидания embedding-модели.")
        try:
            raw = [self.inner.embed_query(texts[0])] if query else self.inner.embed_documents(texts)
            if len(raw) != len(texts):
                raise AppError("invalid_embedding_count", "Число векторов не совпало с числом текстов.")
            return [self._validate(vector) for vector in raw]
        except AppError:
            raise
        except Exception as exc:
            raise AppError("embedding_unavailable", "Embedding-модель недоступна.") from exc
        finally:
            self.gate.release()

    def _validate(self, vector):
        if self.dimension is not None and len(vector) != self.dimension:
            raise AppError("embedding_dimension_mismatch", "Размерность вектора не соответствует настройке.")
        try:
            return unit_vector(vector)
        except Exception as exc:
            raise AppError("invalid_embedding", "Модель вернула некорректный вектор.") from exc

    def embed_query_controlled(self, text, control):
        async def run():
            end = time.monotonic() + self.timeout
            deadline = min(end, control.deadline) if control.deadline is not None else end
            call = CallControl(control.cancelled, deadline)
            call.check()
            while not self.gate.acquire(blocking=False):
                control.check()
                if time.monotonic() >= end:
                    raise AppError("embedding_busy", "Превышено время ожидания embedding-модели.")
                await asyncio.sleep(0.02)
            task = None
            try:
                call.check()
                # Ollama's async transport is bound to the current event loop.
                adapter = self.query_factory() if self.query_factory is not None else self.inner
                task = asyncio.create_task(adapter.aembed_query(text))
                while not task.done():
                    call.check()
                    await asyncio.wait({task}, timeout=0.05)
                call.check()
                return self._validate(await task)
            except AppError:
                raise
            except Exception as exc:
                raise AppError("embedding_unavailable", "Embedding-модель недоступна.") from exc
            finally:
                try:
                    if task is not None and not task.done():
                        task.cancel()
                        with suppress(asyncio.CancelledError):
                            await task
                finally:
                    self.gate.release()

        return asyncio.run(run())

    def embed_documents(self, texts):
        vectors = []
        for start in range(0, len(texts), self.batch):
            vectors.extend(self._invoke(texts[start:start + self.batch]))
        return vectors

    def embed_query(self, text):
        return self._invoke([text], query=True)[0]

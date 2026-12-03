"""Measure client cancellation against a real, already warmed Ollama request."""
import asyncio
import json
import time
from pathlib import Path

from faq_ai.backends import ollama_backend
from faq_ai.config import Settings
from faq_ai.generation import CallControl
from faq_ai.models import AppError
from faq_ai.rag import PROMPT


AI = Path(__file__).resolve().parents[1]


def prompt(text):
    return PROMPT.invoke({"payload": json.dumps({"question": "Сколько стоит доставка в Москву?",
        "sources": [{"chunk_id": "S1", "text": text}]}, ensure_ascii=False)})


async def verify():
    settings = Settings.from_env().model_copy(update={"model_keep_alive": 60,
                                                       "generation_concurrency": 1,
                                                       "generation_queue_timeout": 0})
    backend = ollama_backend(settings)
    short = prompt("Доставка в Москву стоит 500 рублей.")
    draft, _ = await backend.generator.ainvoke(short)
    if not draft.has_answer:
        raise RuntimeError("Warmup did not return the known citation")
    # Warm model first, then wait for a fresh processing event: cancellation
    # during connection setup or model loading is not inference-stop evidence.
    await asyncio.sleep(0.2)
    log = AI / ".runtime/logs/server.err.log"
    offset = log.stat().st_size
    long = prompt("Доставка в Москву стоит 500 рублей.\n" + "\n".join(
        f"Товар номер {i} хранится на складе, срок проверки составляет {i + 1} дней." for i in range(100)))
    control = CallControl()
    pending = asyncio.create_task(backend.generator.ainvoke(
        long, config={"configurable": {"call_control": control}}))

    def tail():
        with log.open("rb") as stream:
            stream.seek(offset)
            return stream.read().decode("utf-8", errors="replace")

    try:
        deadline = time.monotonic() + 10
        while "processing task" not in tail():
            if pending.done():
                await pending
                raise RuntimeError("Request finished before the cancellation probe")
            if time.monotonic() >= deadline:
                raise TimeoutError("No fresh runtime processing event was observed")
            await asyncio.sleep(0.05)
        busy_rejected = False
        try:
            await backend.generator.ainvoke(short)
        except AppError as exc:
            busy_rejected = exc.code == "generation_busy"
        cancelled_at = time.monotonic()
        control.cancelled.set()
        try:
            await asyncio.wait_for(pending, 5)
        except AppError as exc:
            if exc.code != "generation_cancelled":
                raise
        else:
            raise RuntimeError("Cancelled model call returned a normal answer")
        client_ms = round((time.monotonic() - cancelled_at) * 1000, 2)
        deadline = time.monotonic() + 30
        while "all slots are idle" not in tail() and time.monotonic() < deadline:
            await asyncio.sleep(0.05)
        runtime = tail()
        idle = "all slots are idle" in runtime
        runtime_ms = round((time.monotonic() - cancelled_at) * 1000, 2)
        relevant = [line for line in runtime.splitlines()
                    if any(term in line.lower() for term in ("cancel", "aborting task", "all slots are idle"))]
        cancelled_in_runtime = any("cancel" in line.lower() or "aborting task" in line.lower() for line in relevant)
        followup, _ = await backend.generator.ainvoke(short)
        report = {"passed": busy_rejected and idle and cancelled_in_runtime and followup.has_answer,
                  "model": settings.llm_model, "warm_model": True,
                  "busy_rejected": busy_rejected, "client_cancel_ms": client_ms,
                  "runtime_cancellation_observed": cancelled_in_runtime, "runtime_idle_observed": idle, "runtime_idle_after_cancel_ms": runtime_ms,
                  "runtime_log_evidence": relevant, "followup_succeeded": followup.has_answer,
                  "note": "Local CPU runtime observation, not a guarantee for other engines or deployments."}
        (AI / ".runtime/generation-check.json").write_text(
            json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
        print(json.dumps(report, ensure_ascii=False, indent=2))
        return 0 if report["passed"] else 1
    finally:
        if not pending.done():
            pending.cancel()
            try:
                await pending
            except asyncio.CancelledError:
                pass


if __name__ == "__main__":
    raise SystemExit(asyncio.run(verify()))

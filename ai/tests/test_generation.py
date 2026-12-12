import asyncio
import threading
import time

import pytest

from faq_ai.generation import BoundedGeneration, CallControl
from faq_ai.models import AppError


def test_busy_call_is_rejected_and_capacity_recovers():
    async def scenario():
        limiter = BoundedGeneration(concurrency=1, queue_timeout=0, timeout=1)
        entered, release = asyncio.Event(), asyncio.Event()
        async def hold():
            entered.set()
            await release.wait()
            return "first"
        active = asyncio.create_task(limiter.invoke(hold))
        await entered.wait()
        with pytest.raises(AppError) as error:
            await limiter.invoke(hold)
        assert error.value.code == "generation_busy"
        release.set()
        assert (await active).value == "first"
        assert (await limiter.invoke(hold)).value == "first"
    asyncio.run(scenario())


@pytest.mark.parametrize("mode", ["cancel", "deadline"])
def test_stopped_request_finishes_transport_before_releasing_capacity(mode):
    async def scenario():
        limiter = BoundedGeneration(timeout=1)
        entered, cleaned = asyncio.Event(), asyncio.Event()
        async def hold():
            try:
                entered.set()
                await asyncio.sleep(10)
            finally:
                cleaned.set()
        control = CallControl(deadline=time.monotonic() + 0.05 if mode == "deadline" else None)
        active = asyncio.create_task(limiter.invoke(hold, control))
        await entered.wait()
        if mode == "cancel":
            control.cancelled.set()
        with pytest.raises(AppError) as error:
            await asyncio.wait_for(active, 1)
        assert error.value.code == f"generation_{'cancelled' if mode == 'cancel' else 'timeout'}"
        assert cleaned.is_set()
        async def ready():
            return "ready"
        assert (await limiter.invoke(ready)).value == "ready"
    asyncio.run(scenario())


def test_finite_queue_expires_without_starting_another_model_call():
    async def scenario():
        limiter = BoundedGeneration(queue_timeout=0.03, timeout=1)
        entered, release = asyncio.Event(), asyncio.Event()
        calls = []
        async def hold():
            calls.append(1)
            entered.set()
            await release.wait()
        first = asyncio.create_task(limiter.invoke(hold))
        await entered.wait()
        with pytest.raises(AppError) as error:
            await asyncio.wait_for(limiter.invoke(hold), 1)
        assert error.value.code == "generation_busy" and len(calls) == 1
        release.set()
        await first
    asyncio.run(scenario())


def test_provider_failure_does_not_consume_capacity():
    async def scenario():
        limiter = BoundedGeneration()
        async def broken():
            raise RuntimeError("provider failed")
        with pytest.raises(RuntimeError):
            await limiter.invoke(broken)
        async def ready():
            return 7
        result = await limiter.invoke(ready)
        assert result.value == 7 and result.queue_ms >= 0 and result.inference_ms >= 0
    asyncio.run(scenario())


def test_already_expired_or_cancelled_control_never_starts_model():
    async def scenario():
        stopped = threading.Event()
        stopped.set()
        async def unexpected():
            pytest.fail("model should not be called")
        for control, code in [(CallControl(deadline=0), "generation_timeout"),
                              (CallControl(cancelled=stopped), "generation_cancelled")]:
            with pytest.raises(AppError) as error:
                await BoundedGeneration().invoke(unexpected, control)
            assert error.value.code == code
    asyncio.run(scenario())


def test_async_caller_cancellation_closes_operation():
    async def scenario():
        entered, closed = asyncio.Event(), asyncio.Event()
        limiter = BoundedGeneration()
        async def operation():
            try:
                entered.set()
                await asyncio.sleep(10)
            finally:
                closed.set()
        task = asyncio.create_task(limiter.invoke(operation))
        await entered.wait()
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert closed.is_set()
    asyncio.run(scenario())


def test_waiter_count_is_bounded_even_when_wait_timeout_is_enabled():
    async def scenario():
        limiter = BoundedGeneration(queue_timeout=1, timeout=2, max_queued=1)
        entered, release = asyncio.Event(), asyncio.Event()
        async def hold():
            entered.set()
            await release.wait()
        first = asyncio.create_task(limiter.invoke(hold))
        await entered.wait()
        second = asyncio.create_task(limiter.invoke(hold))
        await asyncio.sleep(0)
        with pytest.raises(AppError) as error:
            await asyncio.wait_for(limiter.invoke(hold), 0.1)
        assert error.value.code == "generation_busy"
        second.cancel()
        with pytest.raises(asyncio.CancelledError):
            await second
        release.set()
        await first
        assert (await limiter.invoke(hold)).queue_ms >= 0
    asyncio.run(scenario())


@pytest.mark.parametrize("value", [float("nan"), float("inf")])
def test_nonfinite_deadlines_and_queue_limits_are_rejected(value):
    with pytest.raises(ValueError):
        CallControl(deadline=value)
    with pytest.raises(ValueError):
        BoundedGeneration(queue_timeout=value)


@pytest.mark.parametrize("mode", ["cancel", "deadline", "caller"])
def test_cleanup_failure_releases_capacity(mode):
    async def scenario():
        limiter = BoundedGeneration(concurrency=1, queue_timeout=0, timeout=10)
        entered = asyncio.Event()
        control = CallControl(deadline=time.monotonic() + 1 if mode == "deadline" else None)

        async def broken():
            try:
                entered.set()
                await asyncio.Event().wait()
            finally:
                raise RuntimeError("cleanup failed")

        active = asyncio.create_task(limiter.invoke(broken, control))
        await asyncio.wait_for(entered.wait(), 2)
        if mode == "cancel":
            control.cancelled.set()
        elif mode == "caller":
            active.cancel()
        with pytest.raises(RuntimeError, match="^cleanup failed$"):
            await asyncio.wait_for(active, 5)

        async def ready():
            return "ok"

        result = await limiter.invoke(ready, CallControl())
        assert result.value == "ok"

    asyncio.run(scenario())

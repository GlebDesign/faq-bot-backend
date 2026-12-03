import base64
import json

import grpc
import pytest

from faq.ai.v1 import ai_pb2
from faq_ai.grpc_probe import ProbeService
from faq_ai.contracts import FIXTURE, verify_contracts




class Rejected(Exception):
    def __init__(self, code):
        self.code = code


class Context:
    def abort(self, code, message):
        raise Rejected(code)


def fixture_request():
    verify_contracts()
    fixture = json.loads(FIXTURE.read_text(encoding="utf-8"))
    wire = base64.b64decode(fixture["request_base64"], validate=True)
    request = ai_pb2.GenerateAnswerRequest.FromString(wire)
    assert request.question == fixture["question"]
    assert request.SerializeToString() == wire
    return request


def test_shared_fixture_returns_synthetic_no_answer():
    request = fixture_request()
    response = ProbeService().GenerateAnswer(request, Context())
    assert response.request_id == request.request_id
    assert response.reason == "no_answer" and not response.has_answer
    assert not response.sources and response.answer == ""
    assert response.HasField("usage") and not response.usage.available
    assert not response.usage.HasField("input_tokens")
    assert not response.usage.HasField("output_tokens")
    assert response.knowledge_revision == 0  # No active knowledge was read.


@pytest.mark.parametrize("field", ["request_id", "account_id", "agent_id", "question"])
@pytest.mark.parametrize("value", ["", "  \t\n"])
def test_missing_required_field_is_invalid_argument(field, value):
    request = fixture_request()
    setattr(request, field, value)
    with pytest.raises(Rejected) as caught:
        ProbeService().GenerateAnswer(request, Context())
    assert caught.value.code == grpc.StatusCode.INVALID_ARGUMENT


def test_go_probe_can_omit_trace_conversation_and_revision():
    request = ai_pb2.GenerateAnswerRequest(
        request_id="probe-success", account_id="00000000-0000-4000-8000-000000000001",
        agent_id="00000000-0000-4000-8000-000000000003", question="Synthetic question",
    )
    assert ProbeService().GenerateAnswer(request, Context()).request_id == "probe-success"

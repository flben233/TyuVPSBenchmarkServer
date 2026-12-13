import json

import httpx
import pytest

import main
from deals.config import ModelSettings


@pytest.mark.anyio
async def test_submission_only_accepts_task_protocol(monkeypatch):
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "internal")
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        for action in ("screen", "extract", "review"):
            response = await client.post(f"/internal/deals/{action}", json={}, headers={"Authorization": "Bearer internal"})
            assert response.status_code == 404
        response = await client.post("/internal/deals/tasks", headers={"Authorization": "Bearer internal"}, json={
            "task_id": "a" * 32, "type": "discover", "as_of": "2026-12-13T00:00:00Z",
            "source": "sale", "workflow": "", "hosts": [], "items": [{"id": "a", "title": "", "version": "1"}],
            "reasoning_effort": "invalid",
        })
        assert response.status_code == 422 and response.json()["detail"][0]["loc"][-1] == "reasoning_effort"


@pytest.mark.anyio
@pytest.mark.parametrize("effort", ["", "low"])
async def test_deals_private_model_defaults_and_streaming(monkeypatch, effort):
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_REASONING_EFFORT", effort)
    monkeypatch.setenv("DEALS_LLM_STREAM", "1")

    async def reply(self, request, **kwargs):
        assert str(request.url) == "https://model.test/v1/chat/completions"
        assert request.headers["authorization"] == "Bearer test-key"
        body = json.loads(request.content)
        assert body["model"] == "test-model" and body["stream_options"]["include_usage"]
        assert body.get("reasoning_effort") == (effort or None)
        events = [
            {"choices": [{"index": 0, "delta": {"content": "OK"}, "finish_reason": "stop"}]},
            {"choices": [], "usage": {"prompt_tokens": 12, "completion_tokens": 3, "total_tokens": 15}},
        ]
        text = "".join("data: " + json.dumps(e) + "\n\n" for e in events)
        return httpx.Response(200, request=request, headers={"content-type": "text/event-stream"},
                              text=text + "data: [DONE]\n\n")

    monkeypatch.setattr(httpx.AsyncClient, "send", reply)
    msg = await ModelSettings.from_env().chat_model().ainvoke("ping")
    assert msg.content == "OK" and msg.usage_metadata["total_tokens"] == 15

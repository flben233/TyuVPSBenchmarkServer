import json

import httpx
import pytest
from openai import OpenAI

import main
from deals import router as deals_routes


@pytest.mark.anyio
async def test_deals_uses_private_config_and_requires_internal_token(monkeypatch):
    for name in ("DEALS_LLM_BASE_URL", "DEALS_LLM_API_KEY", "DEALS_LLM_MODEL"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "test-internal")
    monkeypatch.setenv("OPENAI_API_KEY", "not-the-deals-key")
    monkeypatch.setenv("APIS_CONFIG_PATH", "not-the-deals-config.json")
    url = "https://store.test/vps"
    request = {
        "as_of": "2026-12-09T01:30:00Z",
        "documents": [{
            "url": url, "text": "VPS $12.99 / year until tomorrow", "links": [],
            "published_at": "2026-12-07T13:30:00Z",
        }],
    }
    auth = {"Authorization": "Bearer test-internal"}
    transport = httpx.ASGITransport(app=main.app)

    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        assert (await client.post("/internal/deals/extract", json=request)).status_code == 401
        assert (await client.post("/internal/deals/extract", json=request, headers=auth)).status_code == 503

        monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://private-model.test/v1")
        monkeypatch.setenv("DEALS_LLM_API_KEY", "test-deals-key")
        monkeypatch.setenv("DEALS_LLM_MODEL", "private-deals-model")

        def respond(outgoing):
            assert str(outgoing.url) == "https://private-model.test/v1/chat/completions"
            assert outgoing.headers["authorization"] == "Bearer test-deals-key"
            completion_request = json.loads(outgoing.content)
            assert completion_request["model"] == "private-deals-model"
            model_input = json.loads(completion_request["messages"][1]["content"])
            assert model_input["as_of"] == request["as_of"]
            assert model_input["documents"][0]["published_at"] == request["documents"][0]["published_at"]
            result = {"offers": [{
                "merchant": "Vendor", "plan": "VPS", "price": "12.99", "currency": "USD",
                "billing_months": 12, "evidence_url": url, "quote": "VPS $12.99 / year",
            }]}
            return httpx.Response(200, json={
                "id": "test-answer", "object": "chat.completion", "created": 1,
                "model": "private-deals-model",
                "choices": [{"index": 0, "message": {"role": "assistant", "content": json.dumps(result)},
                             "finish_reason": "stop"}],
            })

        def private_client(**kwargs):
            return OpenAI(**kwargs, http_client=httpx.Client(transport=httpx.MockTransport(respond)))

        monkeypatch.setattr(deals_routes, "OpenAI", private_client)
        response = await client.post("/internal/deals/extract", json=request, headers=auth)
        assert response.status_code == 200
        assert response.json()["offers"][0]["price"] == "12.99"
        assert response.json()["offers"][0]["renewal_price"] is None
        assert "test-deals-key" not in response.text

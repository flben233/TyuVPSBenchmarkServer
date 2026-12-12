import json

import httpx
import pytest
from openai import OpenAI

import main
from deals import router as deals_routes
from deals.schemas import ExtractionRequest


@pytest.mark.anyio
@pytest.mark.parametrize("finished", [True, False])
async def test_gateway_stream_keeps_usage_and_rejects_truncated_output(monkeypatch, finished):
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "test-internal")
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://private-model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_STREAM", "1")
    monkeypatch.setenv("DEALS_LLM_REASONING_EFFORT", "low")

    def gateway(request):
        body = json.loads(request.content)
        if not body.get("stream"):
            return httpx.Response(504, json={"error": {"message": "gateway timeout"}})
        assert body["stream_options"]["include_usage"]
        assert body.get("reasoning_effort") == "low"
        chunks = []
        for piece in ['```json\n{"off', 'ers": []}\n```']:
            chunks.append({"choices": [{"index": 0, "delta": {"content": piece}, "finish_reason": None}]})
        if finished:
            chunks.append({"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]})
            chunks.append({"choices": [], "usage": {"prompt_tokens": 12, "completion_tokens": 3, "total_tokens": 15}})
        text = "".join("data: " + json.dumps(chunk) + "\n\n" for chunk in chunks)
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, text=text + "data: [DONE]\n\n")

    monkeypatch.setattr(deals_routes, "OpenAI", lambda **kw: OpenAI(
        **kw, http_client=httpx.Client(transport=httpx.MockTransport(gateway))))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        res = await client.post("/internal/deals/extract", headers={"Authorization": "Bearer test-internal"},
                                json={"documents": [{"url": "https://shop.test/", "text": "Maintenance"}]})
    if finished:
        assert res.status_code == 200 and res.json()["offers"] == []
        assert res.headers["X-Deals-Tokens"] == "15"
    else:
        assert res.status_code == 502


@pytest.mark.anyio
async def test_text_only_extraction_requires_independent_text_evidence(monkeypatch):
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "test-internal")
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://private-model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_EXTRACT_TEXT_ONLY", "1")
    monkeypatch.setenv("DEALS_LLM_REASONING_EFFORT", "low")
    url = "https://shop.test/deal"
    text = "Winter VPS sale for $12 per year"
    image = "data:image/png;base64,aGVsbG8="
    calls = []

    def gateway(request):
        body = json.loads(request.content)
        calls.append(body)
        if isinstance(body["messages"][1]["content"], list):
            return httpx.Response(400, json={"error": {"message": "unsupported image"}})
        payload = json.loads(body["messages"][1]["content"])
        assert payload["documents"] == [{"url": url, "text": text}]
        assert body.get("reasoning_effort") == "low"
        offer = {"merchant": "Shop", "plan": "VPS", "quote": text, "evidence_url": url, "image": len(calls) - 1}
        return httpx.Response(200, json={"choices": [{"index": 0, "finish_reason": "stop",
            "message": {"role": "assistant", "content": json.dumps({"offers": [offer]})}}]})

    monkeypatch.setattr(deals_routes, "OpenAI", lambda **kw: OpenAI(
        **kw, http_client=httpx.Client(transport=httpx.MockTransport(gateway))))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        for address, content, status in [(url, text, 200), (url, text, 502), (url, "", 502), ("email:item", text, 502)]:
            res = await client.post("/internal/deals/extract", headers={"Authorization": "Bearer test-internal"},
                                    json={"documents": [{"url": address, "text": content, "images": [image]}]})
            assert res.status_code == status
    assert len(calls) == 2


def test_image_only_evidence_is_a_multimodal_part_not_a_url():
    image = "data:image/png;base64,aGVsbG8="
    request = ExtractionRequest(documents=[{"url": "email:item", "text": "", "images": [image]}])
    parts = deals_routes.model_input(request)
    assert "base64" not in parts[0]["text"]
    assert "email:item image 1" in parts[1]["text"]
    assert parts[2]["image_url"]["url"] == image
    with pytest.raises(ValueError):
        ExtractionRequest(documents=[{"url": "email:item", "text": "", "images": ["https://example.test/pixel"]}])


@pytest.mark.anyio
async def test_review_and_screen_are_private_and_report_usage(monkeypatch):
    monkeypatch.delenv("DEALS_LLM_REASONING_EFFORT", raising=False)
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "test-internal")
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://private-model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")

    def respond(request):
        assert "reasoning_effort" not in json.loads(request.content)
        payload = json.loads(json.loads(request.content)["messages"][1]["content"])
        result = {"decisions": {"1": "skip"}} if "items" in payload else {
            "verdict": "invalid", "reason": "已过期", "url": "https://example.test", "quote": "Sale expired",
        }
        return httpx.Response(200, json={
            "id": "mock", "object": "chat.completion", "created": 1, "model": "test-model",
            "usage": {"prompt_tokens": 40, "completion_tokens": 15, "total_tokens": 55},
            "choices": [{"index": 0, "message": {"role": "assistant", "content": json.dumps(result)},
                         "finish_reason": "stop"}],
        })

    monkeypatch.setattr(deals_routes, "OpenAI", lambda **kw: OpenAI(
        **kw, http_client=httpx.Client(transport=httpx.MockTransport(respond))))
    now = "2026-12-09T00:00:00Z"
    requests = {
        "screen": {"as_of": now, "items": {"1": "maintenance"}},
        "review": {"as_of": now, "id": 1, "first_seen": now, "merchant": "Shop", "campaign": "Sale",
                   "options": [{"id": 1}], "documents": [{"url": "https://example.test", "text": "Sale expired"}]},
    }
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        for endpoint, payload in requests.items():
            url = "/internal/deals/" + endpoint
            assert (await client.post(url, json=payload)).status_code == 401
            res = await client.post(url, json=payload, headers={"Authorization": "Bearer test-internal"})
            assert res.status_code == 200
            assert res.headers["X-Deals-Tokens"] == "55"
            if endpoint == "review":
                assert res.json()["verdict"] == "invalid"
            else:
                assert res.json()["decisions"] == {"1": "skip"}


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

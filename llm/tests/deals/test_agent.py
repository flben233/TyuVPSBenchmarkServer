import asyncio
import json
from contextlib import asynccontextmanager
from types import SimpleNamespace

import httpx
import pytest
import main
from deals import mcp_tools
from deals.agent import execute, initial
from deals.schemas import Batch, BatchResult, Decision
from deals.tasks import Queue, Run, now


def sample():
    return Batch(
        task_id="a" * 32, type="extract", as_of=now(), source="demo", workflow="Identify discount",
        hosts=["shop.test"], browser=True, items=[
            dict(id="one", title="Sale", version="1", document=dict(
                url="https://shop.test/sale", text="promo", images=["data:image/png;base64,AAAA"])),
            dict(id="two", title="Maintenance", version="2"),
        ])


@pytest.mark.anyio
async def test_text_only_agent_retries_unseen_images_and_keeps_readable_items(tmp_path, monkeypatch):
    monkeypatch.setenv("DEALS_EXTRACT_TEXT_ONLY", "1")
    batch = sample()
    batch.items[1].document = batch.items[0].document.model_copy(update={"text": "Winter sale VPS $12 per year"})
    batch.items.append(batch.items[1].model_copy(update={"id": "three"}))

    async def graph(filtered, run):
        assert [i.id for i in filtered.items] == ["two", "three"]
        assert "base64" not in str(initial(filtered))
        return BatchResult(results=[
            Decision(item_id="one", status="skipped"),
            Decision(item_id="two", status="skipped"),
            Decision(item_id="three", status="accepted", offers=[dict(
                merchant="Shop", plan="VPS", image=1, quote="unseen", evidence_url="https://shop.test/sale")]),
        ])

    monkeypatch.setattr("deals.agent.run_graph", graph)
    q = Queue(tmp_path, execute)
    try:
        q.submit(batch)
        await q.process(q.row(batch.task_id))
        out = json.loads(q.row(batch.task_id)["result"])
        assert [item["status"] for item in out["results"]] == ["retry", "skipped", "retry"]
        batch.email = True
        assert not (await execute(batch, None)).results
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_task_api_idempotency_recovery_partial_and_ack(tmp_path, monkeypatch):
    async def execute(batch, run):
        run.charge(80, 10)
        return BatchResult(results=[Decision(item_id="two", status="skipped")])

    batch = sample()
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "test-internal")
    q = Queue(tmp_path, execute)
    monkeypatch.setattr(main.app.state, "deals", q, raising=False)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        url = "/internal/deals/tasks"
        item = url + "/" + batch.task_id
        payload = batch.model_dump(mode="json")
        assert (await client.post(url, json=payload)).status_code == 401
        client.headers["Authorization"] = "Bearer test-internal"
        for _ in range(2):
            assert (await client.post(url, json=payload)).status_code == 202
        assert (await client.post(url, json=payload | {"reasoning_effort": "high"})).status_code == 409
        assert (await client.post(url, json=payload | {"workflow": "different"})).status_code == 409
        first = (await client.get(item)).json()
        assert first["state"] == "queued" and "base64" not in json.dumps(first)
        with q.db:
            q.db.execute("UPDATE jobs SET state='running',started=?", (now(),))
        q.db.close()
        q = Queue(tmp_path, execute)
        main.app.state.deals = q
        await q.process(q.row(batch.task_id))
        res = (await client.get(item, params={"after_seq": first["events"][0]["seq"]})).json()
        assert res["state"] == "partial" and res["usage"]["input_tokens"] == 80
        assert [e["step"] for e in res["events"]] == ["resumed", "model_finished", "partial"]
        for _ in range(2):
            data = (await client.get(item + "/result")).json()
            assert [i["status"] for i in data["results"]] == ["retry", "skipped"]
        assert (await client.post(item + "/ack")).status_code == 200
        assert q.row(batch.task_id)["payload"] is None
        q.db.close()


@pytest.mark.anyio
async def test_running_cancellation_and_timeout(tmp_path, monkeypatch):
    started = asyncio.Event()

    async def hang(batch, run):
        started.set()
        await asyncio.Event().wait()

    q = Queue(tmp_path, hang)
    batch = sample()
    q.submit(batch)
    task = asyncio.create_task(q.process(q.row(batch.task_id)))
    await asyncio.wait_for(started.wait(), timeout=3)
    q.cancel(batch.task_id)
    await task
    assert q.row(batch.task_id)["state"] == "cancelled"
    monkeypatch.setenv("DEALS_AGENT_TIMEOUT", "0")
    batch.task_id = "b" * 32
    q.submit(batch)
    await q.process(q.row(batch.task_id))
    assert q.row(batch.task_id)["state"] == "timed_out"
    q.db.close()


@pytest.mark.anyio
async def test_tools_only_follow_observed_links_and_isolate_browser(tmp_path, monkeypatch):
    config = tmp_path / "mcp.json"
    config.write_text(json.dumps({"mcpServers": {
        "fetch": {"url": "https://fetch.test/mcp", "transport": "streamable_http",
                  "headers": {"Authorization": "Bearer ${DEALS_FETCH_MCP_TOKEN}"}},
        "playwright": {"url": "https://browser.test/sse", "transport": "sse"},
    }}))
    monkeypatch.setenv("DEALS_MCP_CONFIG_PATH", str(config))
    monkeypatch.delenv("DEALS_FETCH_MCP_TOKEN", raising=False)
    assert list(mcp_tools.connections()[0]) == ["playwright"]
    monkeypatch.setenv("DEALS_FETCH_MCP_TOKEN", "test-value")
    batch = sample()
    message = initial(batch)
    assert "base64" not in message["messages"][0]["content"][0]["text"]
    assert list(message["files"])[0].endswith("/SKILL.md")
    q = Queue(tmp_path, None)
    q.submit(batch)
    run = Run(q, batch.task_id)
    calls = []

    @asynccontextmanager
    async def session(self, name):
        async def list_tools():
            return SimpleNamespace(tools=[SimpleNamespace(name=t) for t in (
                "fetch", "browser_navigate", "browser_snapshot", "browser_run_code")])

        async def call_tool(tool, args):
            calls.append(tool)
            return SimpleNamespace(isError=False, content=[
                SimpleNamespace(type="text", text="[plan](/plan) $10 USD yearly")])

        calls.append(name)
        yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    tools = {t.name: t for t in mcp_tools.build_tools(batch, run)}
    assert set(tools) == {"fetch", "browser"}
    for url in ["https://shop.test/plan", "https://shop.test/checkout", "https://outside.test/"]:
        assert "Not an allowed" in await tools["fetch"].ainvoke({"url": url})
    for _ in range(2):
        await tools["fetch"].ainvoke({"url": "https://shop.test/sale"})
    await tools["browser"].ainvoke({"url": "https://shop.test/plan"})
    assert calls == ["fetch", "fetch", "playwright", "browser_navigate", "browser_snapshot"]
    assert "test-value" not in str(q.status(run.id))
    assert list(run.documents.values())[-1]["parent"] == "https://shop.test/sale"
    q.db.close()


def test_cart_rejects_mismatched_term_and_strips_affiliate():
    option = dict(purchase_url="https://shop.test/cart.php?a=add&pid=1&aff=456", coupon="SALE", billing_months=12)
    url = mcp_tools.cart_target(option, {"shop.test"})
    assert "aff" not in url and "billingcycle=annually" in url
    with pytest.raises(ValueError):
        mcp_tools.cart_target(option | {"purchase_url": url, "billing_months": 1}, {"shop.test"})
    with pytest.raises(ValueError):
        mcp_tools.cart_target(option, set())


@pytest.mark.anyio
@pytest.mark.parametrize("state", ["normal", "login", "interrupted", "redirect", "noop"])
async def test_playwright_coupon_controls_and_no_replay(tmp_path, monkeypatch, state):
    batch = sample()
    batch.type = "review"
    batch.items[0].options = [dict(id=7, purchase_url="https://shop.test/cart.php?a=add&pid=1&aff=33",
                                   coupon="SAVE", billing_months=12, region="Tokyo")]
    monkeypatch.setattr(mcp_tools, "connections", lambda: (
        {"playwright": {"url": "https://mcp.test/mcp", "transport": "streamable_http"}}, {"shop.test"}, set()))
    calls = []

    @asynccontextmanager
    async def session(self, name):
        url = ""

        async def list_tools():
            return SimpleNamespace(tools=[SimpleNamespace(name=n, inputSchema={"required": ["target"]})
                                          for n in ("browser_navigate", "browser_snapshot", "browser_type", "browser_click")])

        async def call_tool(name, args):
            nonlocal url
            calls.append(name)
            if name == "browser_navigate":
                url = args["url"]
                assert "aff" not in url and "billingcycle=annually" in url
            if name == "browser_type":
                assert args == {"target": "e4", "text": "SAVE", "submit": False}
            if name == "browser_click":
                assert args == {"target": "e5"}
                if state == "interrupted":
                    raise TimeoutError
            price = "SAVE applied $15" if "browser_click" in calls and state != "noop" else "$20"
            if state == "redirect" and "browser_click" in calls:
                url = "https://other.test/cart.php"
            snapshot = (f'- Page URL: {url}\n- paragraph: Tokyo {price}\n'
                        '- textbox "Promo code" [ref=e4]\n- button "Apply code" [ref=e5]')
            if state == "login" and "browser_type" in calls:
                snapshot += "\n- heading: Login required"
            if state == "noop":
                snapshot = f"### Snapshot r{len(calls)}\n" + snapshot.replace("[ref=e4]", "[ref=e4]: SAVE")
            return SimpleNamespace(isError=False, content=[SimpleNamespace(type="text", text=snapshot)])

        yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    queue = Queue(tmp_path, None)
    queue.submit(batch)
    try:
        for _ in range(2):
            tools = mcp_tools.build_tools(batch, Run(queue, batch.task_id))
            result = await tools[-1].ainvoke({"option_id": 7})
            if state == "normal":
                assert "$20" in json.loads(result)["before_coupon"]
                assert "SAVE applied $15" in json.loads(result)["text"]
            else:
                assert "No evidence" in result
        assert calls.count("browser_click") == (0 if state == "login" else 1)
    finally:
        queue.db.close()


@pytest.mark.anyio
@pytest.mark.parametrize("effort", ["high", "max"])
async def test_deep_agent_resumes_after_skill_without_replaying(tmp_path, monkeypatch, effort):
    """Exercise the actual compiled graph, tool choice compatibility and SQLite saver."""
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_REASONING_EFFORT", "low")
    monkeypatch.setenv("DEALS_MCP_CONFIG_PATH", str(tmp_path / "empty"))
    batch = Batch.model_validate(sample().model_dump() | {"reasoning_effort": effort})
    skill = next(iter(initial(batch)["files"]))
    attempts = []
    second_call = asyncio.Event()

    async def reply(self, request, **kwargs):
        data = json.loads(request.content)
        assert data["reasoning_effort"] == effort
        assert data.get("tool_choice") == "required"
        tools = {t["function"]["name"] for t in data["tools"]}
        assert {"read_file", "BatchResult"} <= tools
        assert not tools.intersection({"task", "execute", "write_file", "edit_file"})
        attempts.append(data["messages"][-1]["role"])
        if len(attempts) == 1:
            name, args = "read_file", {"file_path": skill}
        else:
            assert "Identify discount" in str(data["messages"][-1])
            if len(attempts) == 2:
                second_call.set()
                await asyncio.Event().wait()
            name, args = "BatchResult", {"results": [{"item_id": "two", "status": "skipped"}]}
        call = {"type": "function", "id": "call_" + name,
                "function": {"name": name, "arguments": json.dumps(args)}}
        return httpx.Response(200, request=request, json={
            "id": "mock", "object": "chat.completion", "created": 1, "model": "test-model",
            "usage": {"prompt_tokens": 10, "completion_tokens": 15, "total_tokens": 25},
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "", "tool_calls": [call]},
                         "finish_reason": "tool_calls"}]})

    monkeypatch.setattr(httpx.AsyncClient, "send", reply)
    q = Queue(tmp_path, execute)
    q.submit(batch)
    try:
        running = asyncio.create_task(execute(batch, Run(q, batch.task_id)))
        await asyncio.wait_for(second_call.wait(), timeout=10)
        running.cancel()
        with pytest.raises(asyncio.CancelledError):
            await running
        result = await execute(batch, Run(q, batch.task_id))
        assert result.results[0].status == "skipped"
        assert attempts == ["user", "tool", "tool"]
        status = q.status(batch.task_id)
        assert status["usage"]["input_tokens"] == 20
        assert sum(e["step"] == "read_file" for e in status["events"]) == 1
    finally:
        q.db.close()

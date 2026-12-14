import asyncio
import json
from contextlib import asynccontextmanager
from types import SimpleNamespace

import httpx
import pytest
import main
from mcp.types import CallToolResult, ListToolsResult, TextContent, Tool
from deals import mcp_tools
from deals.agent import execute, initial
from deals.schemas import Batch, BatchResult, Decision
from deals.tasks import Queue, Run, now
from deals import evidence


@pytest.fixture(autouse=True)
def offline_dns(monkeypatch):
    async def resolve(self, host, port, **kwargs):
        assert host.endswith(".test")
        ips = ["93.184.216.34"]
        if host == "private.test":
            ips.append("169.254.169.254")
        return [(None, None, None, None, (ip, port)) for ip in ips]
    monkeypatch.setattr(asyncio.BaseEventLoop, "getaddrinfo", resolve)


def sample():
    return Batch(
        task_id="a" * 32, type="extract", as_of=now(), source="demo", workflow="Identify discount",
        hosts=["shop.test"], browser=True, items=[
            dict(id="one", title="Sale", version="1", document=dict(
                url="https://shop.test/sale", text="promo", images=["data:image/png;base64,AAAA"])),
            dict(id="two", title="Maintenance", version="2"),
        ])


@pytest.mark.anyio
@pytest.mark.parametrize("tool", ["fetch", "browser_navigate"])
async def test_root_location_and_redirects(tmp_path, tool):
    """A transport-added root slash preserves the observed URL, never a different destination."""
    batch = sample()
    batch.max_fetch = 10
    root = "https://shop.test"
    batch.items[0].document.links = [root]
    q = Queue(tmp_path, None)
    q.submit(batch)
    try:
        run = Run(q, batch.task_id)
        for original, actual, allowed in [(root, root + "/", True), (root, root + "/?x", False),
                                          (root, "https://other.test/", False),
                                          (root + "/sale", root + "/sale/", False)]:
            journal = evidence.Evidence(batch, run, set(), set())
            async def read(request):
                text = f"Contents of {actual}:\n$10" if tool == "fetch" else f"- Page URL: {actual}\n$10"
                return CallToolResult(content=[TextContent(type="text", text=text)])
            result = await journal(SimpleNamespace(name=tool, args={"url": original}), read)
            assert result.isError == (not allowed)
            if allowed and tool == "fetch":
                assert list(run.documents.values())[-1]["url"] == original
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_agent_stops_repeated_failed_reads_after_resume(tmp_path, monkeypatch):
    """After three consecutive failed reads the graph may only submit its decisions."""
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_STREAM", "0")
    monkeypatch.setattr(mcp_tools, "connections", lambda: ({}, set(), set()))
    batch = sample()
    q = Queue(tmp_path, execute)
    q.submit(batch)
    run = Run(q, batch.task_id)
    run.event("tool_failed", tool="fetch", error="mcp")
    run.event("tool_finished", tool="browser_snapshot")
    for _ in range(3):
        run.event("tool_failed", tool="fetch", error="PermissionError")
        run.event("model_started")

    async def reply(self, request, **kwargs):
        tools = [t["function"]["name"] for t in json.loads(request.content)["tools"]]
        assert tools == ["BatchResult"]
        call = dict(type="function", id="final", function=dict(name="BatchResult", arguments='{"results":[]}'))
        return httpx.Response(200, request=request, json={
            "id": "mock", "object": "chat.completion", "created": 1, "model": "test-model",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "", "tool_calls": [call]},
                         "finish_reason": "tool_calls"}]})

    monkeypatch.setattr(httpx.AsyncClient, "send", reply)
    try:
        await q.process(q.row(batch.task_id))
        assert q.row(batch.task_id)["state"] == "partial"
        assert q.status(batch.task_id)["usage"]["model_calls"] == 1
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_dynamic_observed_links_resume_and_denials(tmp_path):
    batch = sample()
    batch.hosts = []
    batch.max_fetch = 20
    urls = [f"https://vendor{i}.test/promo" for i in range(1, 6)]
    batch.items[0].document.links = [urls[0], "https://private.test/", "https://intranet.local/",
                                     "https://127.0.0.1/", "https://vendor1.test/cart"]
    q = Queue(tmp_path, None)
    q.submit(batch)
    calls = []

    async def fetch(request):
        url = request.args["url"]
        calls.append(url)
        return CallToolResult(content=[TextContent(type="text", text=f"[next]({urls[urls.index(url)+1]})")])

    try:
        # Each resumed execution must derive the next exact link from the saved snapshots.
        for i in range(4):
            journal = evidence.Evidence(batch, Run(q, batch.task_id), set(), set())
            async def visit(url):
                return await journal(SimpleNamespace(name="fetch", args={"url": url}), fetch)
            for invalid in [*batch.items[0].document.links[1:], urls[i]+"?madeup=1", urls[i+1]]:
                assert (await visit(invalid)).isError
            assert not (await visit(urls[i])).isError
        assert (await visit(urls[4])).isError
        assert calls == urls[:4] and not journal.options
        batch.email = True
        journal = evidence.Evidence(batch, Run(q, batch.task_id), set(), set())
        assert (await visit(urls[0])).isError
    finally:
        q.db.close()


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


def native_tools(*names):
    return ListToolsResult(tools=[Tool(name=name, description=f"Native {name}", inputSchema={
        "type": "object", "properties": {"url": {"type": "string"}, "max_length": {"type": "integer"}}
    }) for name in names])


@pytest.mark.anyio
async def test_native_tools_follow_observed_links_and_share_one_session(tmp_path, monkeypatch):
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
    monkeypatch.setenv("DEALS_EXTRACT_TEXT_ONLY", "1")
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
        async def list_tools(cursor=None):
            if name == "fetch":
                return native_tools("fetch")
            return native_tools("browser_navigate", "browser_snapshot", "browser_select_option",
                                "browser_take_screenshot", "browser_run_code_unsafe", "browser_type")

        async def call_tool(tool, args, **kwargs):
            calls.append((tool, args))
            return CallToolResult(content=[TextContent(type="text", text='[plan](/plan) $10 USD yearly\n- combobox "Region" [ref=e3]')])

        calls.append(name)
        try:
            yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)
        finally:
            calls.append("closed " + name)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    async with mcp_tools.task_tools(batch, run) as (native, carts):
        tools = {t.name: t for t in native}
        assert set(tools) == {"fetch", "browser_navigate", "browser_snapshot", "browser_select_option"}
        assert tools["fetch"].description == "Native fetch"
        assert "max_length" in tools["fetch"].args_schema["properties"]
        for url in ["https://shop.test/plan", "https://shop.test/checkout", "https://outside.test/"]:
            assert "observed public" in str(await tools["fetch"].ainvoke({"url": url}))
        args = {"url": "https://shop.test/sale", "max_length": 3210}
        result = await tools["fetch"].ainvoke(args)
        assert result[0]["text"].startswith("[plan](/plan)")
        await tools["browser_navigate"].ainvoke({"url": "https://shop.test/plan"})
        assert calls == ["fetch", "playwright", ("fetch", args), ("browser_navigate", {"url": "https://shop.test/plan"})]
        await tools["browser_snapshot"].ainvoke({})
        select = {"target": "e3", "values": ["Tokyo"]}
        await tools["browser_select_option"].ainvoke(select)
        assert calls[-1] == ("browser_select_option", select)
    assert calls[-2:] == ["closed playwright", "closed fetch"]
    assert run.usage["browser_calls"] == 3 and run.usage["fetch_calls"] == 1
    assert "test-value" not in str(q.status(run.id))
    assert list(run.documents.values())[-1]["parent"] == "https://shop.test/sale"
    q.db.close()


def test_cart_requires_authorized_review_and_isolation():
    batch = sample()
    batch.type = "review"
    option = dict(id=7, plan="KVM", purchase_url="https://shop.test/cart.php?a=add&pid=1", coupon="SALE",
                  currency="USD", billing_months=12)
    batch.items[0].options = [option]
    run = SimpleNamespace(documents={})
    assert not mcp_tools.Evidence(batch, run, {"shop.test"}, set()).options
    batch.cart = True
    assert not mcp_tools.Evidence(batch, run, set(), set()).options
    assert list(mcp_tools.Evidence(batch, run, {"shop.test"}, set()).options.values()) == [option]
    for url in ["https://shop.test/payment", "https://other.test/plan", "https://shop.test/plan?aff=33",
                "https://shop.test/login", "https://shop.test/plan?action=submit"]:
        batch.items[0].options = [option | {"purchase_url": url}]
        assert not mcp_tools.Evidence(batch, run, {"shop.test"}, set()).options
    assert not mcp_tools.supports_cart({"browser_tabs": SimpleNamespace(args_schema={"properties": {"url": {}}}),
                                       "browser_type": None, "browser_click": None, "browser_snapshot": None})


@pytest.mark.anyio
@pytest.mark.parametrize("state", ["normal", "login", "interrupted", "redirect", "noop", "chinese", "multistep", "shared"])
async def test_playwright_coupon_controls_and_no_replay(tmp_path, monkeypatch, state):
    batch = sample()
    batch.type = "review"
    batch.cart = True
    product = "https://shop.test/plans/kvm-2gb"
    batch.items[0].options = [dict(id=7, plan="KVM", purchase_url=product, currency="USD",
                                   coupon="SAVE", billing_months=12, region="Tokyo")]
    monkeypatch.setattr(mcp_tools, "connections", lambda: (
        {"playwright": {"url": "https://mcp.test/mcp", "transport": "streamable_http"}}, {"shop.test"}, set()))
    calls = []

    @asynccontextmanager
    async def session(self, name):
        url = ""
        context = ""

        async def list_tools(cursor=None):
            native = native_tools("browser_tabs", "browser_navigate", "browser_snapshot", "browser_type",
                                  "browser_click", "browser_fill_form", "browser_select_option")
            native.tools[0].inputSchema["properties"]["isolatedContext"] = {"type": "string"}
            native.tools[0].inputSchema["properties"]["action"] = {"type": "string", "enum": ["new", "select"]}
            return native

        async def call_tool(name, args, **kwargs):
            nonlocal url, context
            calls.append(name)
            if name == "browser_tabs":
                url = args["url"]
                assert url == product and args["isolatedContext"] != "default"
                context = "default" if state == "shared" else args["isolatedContext"]
            if name == "browser_type":
                assert args == {"target": "e4", "text": "SAVE", "submit": False}
            if name == "browser_click" and args["target"] == "e3":
                url = "https://shop.test/basket"
            if name == "browser_click" and args["target"] != "e3":
                assert args == {"target": "e5"}
                if state == "interrupted":
                    raise TimeoutError
            price = "SAVE applied $15" if calls.count("browser_click") > int(state == "multistep") and state != "noop" else "$20"
            if state == "redirect" and "browser_click" in calls:
                url = "https://other.test/cart.php"
            snapshot = (f'- Page URL: {url}\n- Isolated context: {context}\n### Snapshot r1\n- paragraph: Tokyo {price}\n'
                        '- combobox "Period" [ref=e2]\n- button "Add to basket" [ref=e3]\n'
                        '- textbox "Voucher" [ref=e4]\n- button "Redeem Voucher" [ref=e5]\n'
                        '- button "Apply and place order" [ref=e6]\n- textbox "Email" [ref=e7]')
            if state == "chinese":
                snapshot = snapshot.replace("Redeem Voucher", "应用优惠码").replace("Voucher", "折扣码")
            if state == "login" and "browser_type" in calls:
                snapshot += "\n- heading: Login required"
            if state == "noop":
                snapshot = snapshot.replace("[ref=e4]", "[ref=e4]: SAVE")
            return CallToolResult(content=[TextContent(type="text", text=snapshot)])

        yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    queue = Queue(tmp_path, None)
    queue.submit(batch)
    try:
        for _ in range(2):
            run = Run(queue, batch.task_id)
            async with mcp_tools.task_tools(batch, run) as (native, carts):
                tools = {t.name: t for t in native}
                assert carts[7] in str(initial(batch, carts))
                await tools["browser_tabs"].ainvoke({"action": "new", "url": product, "isolatedContext": carts[7]})
                await tools["browser_snapshot"].ainvoke({})
                if state == "multistep":
                    await tools["browser_select_option"].ainvoke({"target": "e2", "values": ["Annual"]})
                    await tools["browser_snapshot"].ainvoke({})
                    await tools["browser_click"].ainvoke({"target": "e3"})
                    await tools["browser_snapshot"].ainvoke({})
                count = len(calls)
                await tools["browser_type"].ainvoke({"target": "e7", "text": "SAVE"})
                await tools["browser_type"].ainvoke({"target": "e4", "text": "SAVE", "submit": True})
                assert len(calls) == count
                if state == "chinese":
                    await tools["browser_fill_form"].ainvoke({"fields": [{"target": "e4", "value": "SAVE", "type": "textbox"}]})
                else:
                    await tools["browser_type"].ainvoke({"target": "e4", "text": "SAVE", "submit": False})
                await tools["browser_snapshot"].ainvoke({})
                await tools["browser_click"].ainvoke({"target": "e6", "element": "Apply"})
                await tools["browser_click"].ainvoke({"target": "e5"})
                await tools["browser_snapshot"].ainvoke({})
            after = [doc for doc in run.documents.values() if doc["phase"] == "after"]
            if state in ("normal", "chinese", "multistep", "noop"):
                doc, = after
                before = run.documents[doc["before_id"]]
                assert "$20" in before["text"] and doc["session_id"] == before["session_id"]
                assert doc["task_id"] == batch.task_id and doc["id"] != before["id"]
                assert ("SAVE applied $15" in doc["text"]) == (state != "noop")
                assert "textbox" not in doc["text"] and doc["product_url"] == product
                assert doc["option_id"] == 7 and doc["url"] == ("https://shop.test/basket" if state == "multistep" else product)
            else:
                assert not after
        assert calls.count("browser_tabs") == 1
        assert calls.count("browser_click") == (0 if state in ("login", "shared") else 2 if state == "multistep" else 1)
        assert calls.count("browser_type") + calls.count("browser_fill_form") == int(state != "shared")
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
    monkeypatch.setattr(mcp_tools, "connections", lambda: (
        {"fetch": {"url": "https://fetch.test/mcp", "transport": "streamable_http"}}, set(), set()))

    @asynccontextmanager
    async def session(self, name):
        async def list_tools(cursor=None):
            return native_tools("fetch")

        async def call_tool(name, args, **kwargs):
            assert name == "fetch" and args == {"url": "https://shop.test/sale", "max_length": 1234}
            return CallToolResult(content=[TextContent(type="text", text="Current public sale")])

        yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    batch = Batch.model_validate(sample().model_dump() | {"reasoning_effort": effort})
    skill = next(iter(initial(batch)["files"]))
    attempts = []
    second_call = asyncio.Event()

    async def reply(self, request, **kwargs):
        data = json.loads(request.content)
        assert data["reasoning_effort"] == effort
        assert data.get("tool_choice") == "required"
        tools = {t["function"]["name"]: t["function"] for t in data["tools"]}
        assert {"read_file", "BatchResult", "fetch"} <= tools.keys()
        assert tools["fetch"]["description"] == "Native fetch"
        assert set(tools["fetch"]["parameters"]["properties"]) == {"url", "max_length"}
        assert not tools.keys() & {"task", "execute", "write_file", "edit_file", "browser", "check_coupon"}
        attempts.append(data["messages"][-1]["role"])
        if len(attempts) == 1:
            name, args = "read_file", {"file_path": skill}
        elif len(attempts) <= 3:
            assert "Identify discount" in str(data["messages"][-1])
            if len(attempts) == 2:
                second_call.set()
                await asyncio.Event().wait()
            name, args = "fetch", {"url": "https://shop.test/sale", "max_length": 1234}
        else:
            assert "Current public sale" in str(data["messages"][-1])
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
        assert attempts == ["user", "tool", "tool", "tool"]
        status = q.status(batch.task_id)
        assert status["usage"]["input_tokens"] == 30
        assert status["usage"]["fetch_calls"] == 1
        assert next(iter(Run(q, batch.task_id).documents.values()))["text"] == "Current public sale"
        assert sum(e["step"] == "read_file" for e in status["events"]) == 1
    finally:
        q.db.close()

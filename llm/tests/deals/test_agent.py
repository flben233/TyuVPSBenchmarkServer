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
from deals.schemas import Batch, BatchResult, Decision, Review
from deals.tasks import BudgetExceeded, Queue, Run, now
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
    """Public HTTPS paths, queries and redirects are allowed; non-HTTPS targets are not."""
    batch = sample()
    batch.max_fetch = 10
    root = "https://shop.test"
    batch.items[0].document.links = [root]
    q = Queue(tmp_path, None)
    q.submit(batch)
    try:
        run = Run(q, batch.task_id)
        for original, actual, allowed in [(root, root + "/", True), (root, root + "/?x", True),
                                          (root, "https://other.test/", True),
                                          (root, "http://other.test/", False),
                                          (root + "/sale", root + "/sale/", True)]:
            journal = evidence.Evidence(batch, run)
            async def read(request):
                text = f"Contents of {actual}:\n$10" if tool == "fetch" else f"- Page URL: {actual}\n$10"
                return CallToolResult(content=[TextContent(type="text", text=text)])
            result = await journal(SimpleNamespace(name=tool, args={"url": original}), read)
            if tool == "fetch":
                assert result.isError == (not allowed)
                if allowed:
                    assert list(run.documents.values())[-1]["url"] == actual
            else:
                assert not result.isError
                if not allowed:
                    assert "non-public or error page" in result.content[-1].text
    finally:
        q.db.close()


@pytest.mark.anyio
@pytest.mark.parametrize("mode", ["consecutive", "alternating", "stalled"])
async def test_agent_stops_repeated_failed_reads_after_resume(tmp_path, monkeypatch, mode):
    """After a restart, repeated failures and no-progress rounds still force a decision."""
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_STREAM", "0")
    monkeypatch.setattr(mcp_tools, "connections", lambda: {})
    batch = sample()
    q = Queue(tmp_path, execute)
    q.submit(batch)
    run = Run(q, batch.task_id)
    for n in range(3 if mode == "consecutive" else 7 if mode == "stalled" else 6):
        if mode == "stalled":
            run.usage["model_calls"] += 1
            run.event("model_started")
            run.snapshot(str(n), {"id": str(n), "url": "https://shop.test/sale", "text": "same"})
        else:
            run.event("tool_failed", tool="fetch", error="PermissionError")
            if mode == "alternating":
                run.event("tool_finished", tool="browser_snapshot")
    previous = run.usage["model_calls"]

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
        assert q.status(batch.task_id)["usage"]["model_calls"] == previous + 1
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_dynamic_observed_links_resume_and_denials(tmp_path):
    """Public HTTPS destinations are allowed without domain whitelists; private/local targets stay blocked."""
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
        for i in range(4):
            journal = evidence.Evidence(batch, Run(q, batch.task_id))
            async def visit(url):
                return await journal(SimpleNamespace(name="fetch", args={"url": url}), fetch)
            # 私有 IP、内网后缀和字面 IP 仍然禁止访问。
            for invalid in batch.items[0].document.links[1:4]:
                assert (await visit(invalid)).isError
            assert not (await visit(urls[i])).isError
        assert journal.destination(urls[4]) == urls[4]
        assert calls == urls[:4]
        assert Run(q, batch.task_id).page_calls == 4
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_only_inline_browser_snapshots_receive_evidence_ids(tmp_path):
    batch = sample()
    queue = Queue(tmp_path, None)
    queue.submit(batch)
    journal = evidence.Evidence(batch, Run(queue, batch.task_id))
    try:
        url = "https://shop.test/sale"
        link = CallToolResult(content=[TextContent(type="text", text=(
            f"- Page URL: {url}\n### Snapshot\n- [Snapshot](./page-123.yml)"))])
        journal.record("browser_navigate", url, link)
        assert not journal.run.documents
        inline = CallToolResult(content=[TextContent(type="text", text="### Snapshot\n- $10 annual plan")])
        journal.record("browser_snapshot", url, inline)
        assert journal.run.documents["evidence-1"]["text"] == "- $10 annual plan"
        action = CallToolResult(content=[TextContent(type="text", text="### Result\n1")])
        journal.record("browser_evaluate", url, action)
        assert list(journal.run.documents) == ["evidence-1"]
        assert "evidence-1" in action.content[-1].text
    finally:
        queue.db.close()


@pytest.mark.anyio
async def test_page_budget_survives_restart_and_browser_actions(tmp_path):
    """Fetch and navigation share all 64 pages, with a separate action budget."""
    batch = sample()
    assert batch.max_fetch == 64
    with pytest.raises(ValueError):
        Batch.model_validate(batch.model_dump() | {"max_fetch": 65})
    queue = Queue(tmp_path, None)
    queue.submit(batch)
    calls = []

    async def read(request):
        calls.append(request.name)
        return CallToolResult(content=[TextContent(type="text", text=f"page {len(calls)}")])

    try:
        for n in range(64):
            # Restore after reaching the old 48-tool ceiling.
            if n in (0, 48):
                journal = evidence.Evidence(batch, Run(queue, batch.task_id))
            name = "fetch" if n % 2 else "browser_navigate"
            req = SimpleNamespace(name=name, args={"url": f"https://shop.test/{n}"})
            assert not (await journal(req, read)).isError
            if n == 0:
                assert not (await journal(SimpleNamespace(name="browser_click", args={}), read)).isError
        journal = evidence.Evidence(batch, Run(queue, batch.task_id))
        assert (await journal(req, read)).isError
        assert len(calls) == 65 and journal.run.page_calls == 64
        action = SimpleNamespace(name="browser_click", args={})
        for _ in range(47):
            assert not (await journal(action, read)).isError
        assert (await journal(action, read)).isError
        assert calls.count("browser_click") == 48
    finally:
        queue.db.close()


@pytest.mark.anyio
async def test_mail_and_unconfigured_review_avoid_unnecessary_calls(tmp_path, monkeypatch):
    """A review without any configured tools or saved evidence can skip the model."""
    batch = sample()
    batch.email = True
    async with mcp_tools.task_tools(batch, None) as tools:
        assert not tools
    batch.email, batch.cart, batch.type = False, True, "review"
    batch.items[0].document = None
    batch.items[0].options = [dict(id=1, plan="VPS", purchase_url="https://shop.test/cart", coupon="SAVE",
                                   currency="USD", billing_months=12)]
    monkeypatch.setattr(mcp_tools, "connections", lambda: {})
    q = Queue(tmp_path, execute)
    try:
        q.submit(batch)
        await q.process(q.row(batch.task_id))
        status = q.status(batch.task_id)
        assert status["state"] == "partial" and status["usage"]["model_calls"] == 0
        assert "connecting" not in [e["step"] for e in status["events"]]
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
        batch.items[0].document.text = ""
        assert [d.item_id for d in (await execute(batch, None)).results] == ["two"]
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_task_api_idempotency_recovery_partial_and_ack(tmp_path, monkeypatch):
    async def execute(batch, run):
        run.charge(80, 10)
        run.snapshot("evidence-10", {"id": "evidence-10", "text": "new"})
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
            # Reopen an old database mid-task. Link order is not lexical key order.
            q.db.execute("ALTER TABLE jobs ADD COLUMN documents TEXT DEFAULT '{}'")
            q.db.execute("UPDATE jobs SET documents=?", (json.dumps({"evidence-9": {"id": "evidence-9", "text": "old"}}),))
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
            assert [d["text"] for d in data["documents"]] == ["old", "new"]
        assert (await client.post(item + "/ack")).status_code == 200
        assert q.row(batch.task_id)["payload"] is None
        assert not Run(q, batch.task_id).documents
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
async def test_catalog_is_scoped_read_only_and_recovered(tmp_path, monkeypatch):
    """Native lookups survive a restart without granting navigation or trusting model IDs."""
    monkeypatch.setenv("DEALS_INTERNAL_TOKEN", "internal")
    monkeypatch.setenv("DEALS_MCP_CONFIG_PATH", str(tmp_path / "none"))
    batch = sample()
    batch.email = True
    calls = []
    page = {"domain": "shop.test", "latest": 9, "campaigns": [
        {"campaign_id": 9, "revision": 5, "options": [{"offer_id": 17}], "title": "old sale"}]}

    @asynccontextmanager
    async def session(self, name):
        assert name == "deals"

        async def list_tools(cursor=None):
            return ListToolsResult(tools=[Tool(name=n, description=n, inputSchema={
                "type": "object", "properties": {"domain": {"type": "string"}}})
                for n in ("search_campaigns", "get_campaign", "unexpected")])

        async def call_tool(tool, args, **kwargs):
            calls.append(args)
            return CallToolResult(content=[TextContent(type="text", text=json.dumps(page))], structuredContent=page)

        yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)

    async def answer(batch, run):
        return BatchResult(results=[Decision(item_id=item.id, status="accepted", offers=[dict(
            merchant="Shop", plan="Storage", campaign_id=9, offer_id=oid, unchanged=True,
            evidence_url="email:source")]) for item, oid in zip(batch.items, (17, 99))])

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    q = Queue(tmp_path, answer)
    try:
        q.submit(batch)
        run = Run(q, batch.task_id)
        async with mcp_tools.task_tools(batch, run) as native:
            tools = {t.name: t for t in native}
            assert set(tools) == mcp_tools.CATALOG_TOOLS
            assert "failed" in str(await tools["search_campaigns"].ainvoke({"domain": "127.0.0.1"}))
            assert "old sale" in str(await tools["search_campaigns"].ainvoke({"domain": "billing.shop.test"}))
        assert calls == [{"domain": "billing.shop.test"}]
        assert not run.documents and not run.page_calls and not run.usage["browser_calls"]
        assert "old sale" not in str(q.status(run.id))
        await q.process(q.row(run.id))
        data = json.loads(q.row(run.id)["result"])
        assert data["catalog"] == {"shop.test": 9}
        assert data["results"][0]["offers"][0]["campaign_revision"] == 5
        assert [i["status"] for i in data["results"]] == ["accepted", "retry"]
        q.ack(run.id)
        assert not q.db.execute("SELECT * FROM catalog_reads").fetchall()
        batch.type, batch.email = "review", False
        async with mcp_tools.task_tools(batch, run) as native:
            assert not native
    finally:
        q.db.close()


def test_large_review_keeps_all_options_and_coupon_results():
    """A large sale has one campaign revision even when more than 100 plans change."""
    data = sample().model_dump()
    data["type"] = "review"
    plans = [{"id": i} for i in range(1, 141)]
    data["items"][0]["options"] = plans
    batch = Batch.model_validate(data)
    result = Review(verdict="valid", reason="sale", options=plans, coupons=[
        {"option_id": p["id"], "status": "applied", "coupon": "SALE"} for p in batch.items[0].options
    ])
    assert len(result.options) == len(result.coupons) == 140
    extracted = Decision(item_id="sale", status="accepted", offers=[
        {"merchant": "Shop", "plan": f"Plan {p['id']}", "evidence_url": "https://shop.test/sale"}
        for p in plans
    ])
    assert len(extracted.offers) == 140


def test_usage_without_task_limit_and_independent_daily_limit(tmp_path, monkeypatch):
    """Measure beyond the old cutoff while keeping both opt-in limits effective."""
    monkeypatch.delenv("DEALS_AGENT_TOKENS", raising=False)
    monkeypatch.setenv("DEALS_DAILY_TOKENS", "0")
    q = Queue(tmp_path, None)
    batch = sample()
    q.submit(batch)
    run = Run(q, batch.task_id)
    try:
        run.charge(190000, 10000)
        run.check_budget()
        monkeypatch.setenv("DEALS_AGENT_TOKENS", "200000")
        with pytest.raises(BudgetExceeded):
            run.check_budget()
        monkeypatch.setenv("DEALS_AGENT_TOKENS", "0")
        run.check_budget()
        assert q.status(batch.task_id)["usage"]["input_tokens"] == 190000
        monkeypatch.setenv("DEALS_DAILY_TOKENS", "200000")
        with pytest.raises(BudgetExceeded):
            run.check_budget()
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_parallel_fair_queue_isolates_sessions_checkpoints_and_cancellation(tmp_path, monkeypatch):
    """An old backlog cannot starve new work; cancellation and ACK touch only one graph."""
    entered = asyncio.Queue()
    release = asyncio.Event()
    sessions = set()
    monkeypatch.setattr(mcp_tools, "connections", lambda: {"playwright": {}})

    @asynccontextmanager
    async def session(self, name):
        async def list_tools(cursor=None):
            return native_tools("browser_snapshot")
        sessions.add(self)
        try:
            yield SimpleNamespace(list_tools=list_tools)
        finally:
            sessions.remove(self)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)

    async def run_batch(batch, run):
        async with mcp_tools.task_tools(batch, run):
            run.checkpoint.write_text(run.id)
            run.snapshot("same-id", {"text": run.id})
            await entered.put(run.id[0])
            await release.wait()
            return BatchResult(results=[Decision(item_id=i.id, status="skipped") for i in batch.items])

    q = Queue(tmp_path, run_batch)
    for name, kind in (("a", "review"), ("b", "review"), ("c", "discover"), ("d", "extract")):
        q.submit(sample().model_copy(update={"task_id": name * 32, "type": kind}))
    with q.db:
        q.db.execute("UPDATE jobs SET created='2026-01-01T00:00:00+00:00'")
    workers = [asyncio.create_task(q.worker()) for _ in range(2)]
    try:
        async with asyncio.timeout(5):
            assert [await entered.get(), await entered.get()] == ["c", "a"]
            assert len(sessions) == 2
            q.cancel("a" * 32)
            assert await entered.get() == "d"
            assert q.row("a" * 32)["state"] == "cancelled"
            q.ack("a" * 32)
            other = Run(q, "c" * 32)
            assert other.checkpoint.read_text() == other.id
            assert other.documents["same-id"]["text"] == other.id
            assert len(sessions) == 2
            release.set()
            assert await entered.get() == "b"
            while q.current:
                await asyncio.sleep(0)
            assert all(q.row(name * 32)["state"] == "succeeded" for name in "bcd")
            assert not sessions
    finally:
        for worker in workers:
            worker.cancel()
        await asyncio.gather(*workers, return_exceptions=True)
        q.db.close()


@pytest.mark.anyio
async def test_browser_handoff_after_cancellation_does_not_block_fetch(tmp_path, monkeypatch):
    """Profiles stay owned until session cleanup, even if cancellation interrupts navigation."""
    q = Queue(tmp_path, None)
    ready, waiting = asyncio.Event(), asyncio.Event()
    events = []
    monkeypatch.setattr(mcp_tools, "connections", lambda: {"playwright": {}, "fetch": {}})

    @asynccontextmanager
    async def session(self, name):
        async def list_tools(cursor=None):
            return native_tools("fetch" if name == "fetch" else "browser_navigate")

        async def call_tool(tool, args, **kwargs):
            events.append(tool)
            if events == ["browser_navigate"]:
                ready.set()
                await asyncio.Event().wait()
            return CallToolResult(content=[TextContent(type="text", text="### Snapshot\nAvailable")])
        try:
            yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)
        finally:
            events.append("closed " + name)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)

    class ObservedRun(Run):
        """Synchronize on the actual lock wait rather than tool scheduling."""
        def event(self, step, **fields):
            super().event(step, **fields)
            if step == "waiting_browser":
                waiting.set()

    async def visit(name):
        batch = sample().model_copy(update={"task_id": name * 32})
        q.submit(batch)
        async with mcp_tools.task_tools(batch, ObservedRun(q, batch.task_id)) as native:
            tools = {tool.name: tool for tool in native}
            args = {"url": "https://shop.test/plan"}
            if name == "b":
                await tools["fetch"].ainvoke(args)
            await tools["browser_navigate"].ainvoke(args)

    tasks = []
    try:
        async with asyncio.timeout(5):
            tasks.append(asyncio.create_task(visit("a")))
            await ready.wait()
            tasks.append(asyncio.create_task(visit("b")))
            await waiting.wait()
            assert events == ["browser_navigate", "fetch"]
            tasks[0].cancel()
            await tasks[1]
            assert events[2:5] == ["closed fetch", "closed playwright", "browser_navigate"]
            assert not q.browser_lock.locked()
    finally:
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        q.db.close()


@pytest.mark.anyio
@pytest.mark.parametrize(("status", "expected"), [
    (400, "model_invalid:unsupported_parameter"), (429, "model_rate_limit:429"),
    (504, "model_timeout"), (503, "model_http:503"),
])
async def test_task_error_does_not_disclose_provider_payload(tmp_path, status, expected):
    """Store only stable HTTP/SDK error labels, never free-form provider content."""
    async def fail(batch, run):
        error = RuntimeError("private response text")
        error.status_code = status
        error.code = "unsupported_parameter" if status == 400 else "private code"
        raise error

    q = Queue(tmp_path, fail)
    batch = sample()
    try:
        q.submit(batch)
        await q.process(q.row(batch.task_id))
        report = q.status(batch.task_id)
        assert report["error"] == expected and "private" not in json.dumps(report)
    finally:
        q.db.close()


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
    assert list(mcp_tools.connections()) == ["playwright"]
    monkeypatch.setenv("DEALS_FETCH_MCP_TOKEN", "test-value")
    monkeypatch.setenv("DEALS_EXTRACT_TEXT_ONLY", "1")
    batch = sample()
    message = initial(batch)
    assert "base64" not in message["messages"][0]["content"][0]["text"]
    assert "files" not in message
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
                                "browser_take_screenshot", "browser_run_code_unsafe", "browser_tabs",
                                "browser_close", "browser_type")

        async def call_tool(tool, args, **kwargs):
            calls.append((tool, args))
            return CallToolResult(content=[TextContent(type="text", text='[plan](/plan) $10 USD yearly\n- combobox "Region" [ref=e3]')])

        calls.append(name)
        try:
            yield SimpleNamespace(list_tools=list_tools, call_tool=call_tool)
        finally:
            calls.append("closed " + name)

    monkeypatch.setattr(mcp_tools.MultiServerMCPClient, "session", session)
    async with mcp_tools.task_tools(batch, run) as native:
        tools = {t.name: t for t in native}
        assert set(tools) == {"fetch", "browser_navigate", "browser_snapshot", "browser_select_option", "browser_type"}
        assert tools["fetch"].description == "Native fetch"
        assert "max_length" in tools["fetch"].args_schema["properties"]
        assert "public HTTPS" in str(await tools["fetch"].ainvoke({"url": "http://outside.test/"}))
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
    assert list(run.documents.values())[-1]["url"] == "https://shop.test/plan"
    q.db.close()


def test_registrable_sites():
    """Use public suffix boundaries, not string suffix matching."""
    assert evidence.site("https://www.billing.vendor.co.uk/cart?a=add") == "vendor.co.uk"
    assert evidence.site("https://a.github.io") != evidence.site("https://b.github.io")
    assert not evidence.site("https://127.0.0.1")


@pytest.mark.anyio
@pytest.mark.parametrize("action", ["browser_click", "browser_fill_form", "browser_type", "browser_select_option"])
async def test_native_coupon_actions_on_same_site(tmp_path, action):
    """A new subdomain and localized controls work without cart flags or isolation extensions."""
    batch = sample()
    batch.type, batch.browser, batch.cart = "review", False, False
    q = Queue(tmp_path, None)
    q.submit(batch)
    journal = evidence.Evidence(batch, Run(q, batch.task_id))
    url = "https://billing.shop.test/cart.php?a=add&pid=1"
    calls = []
    async def browser(request):
        calls.append(request.name)
        return CallToolResult(content=[TextContent(type="text", text=f"- Page URL: {url}\n### Snapshot\n- 割引適用済み")])
    try:
        for name, args in [("browser_navigate", {"url": url}), (action, {"target": "e7"}), ("browser_snapshot", {})]:
            assert not (await journal(SimpleNamespace(name=name, args=args), browser)).isError
        assert calls == ["browser_navigate", action, "browser_snapshot"]
        assert list(journal.run.documents.values())[-1]["text"] == "- 割引適用済み"
        with pytest.raises(PermissionError):
            journal.destination("https://127.0.0.1/")
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_fetch_robots_and_4xx_short_circuit_and_ttl(tmp_path):
    """Blocked fetch hosts guide to browser_navigate, short-circuit repeats and do not trigger finish_only."""
    batch1 = sample()
    batch2 = sample()
    batch2.task_id = "b" * 32
    q = Queue(tmp_path, None)
    q.submit(batch1)
    q.submit(batch2)
    fetch_calls = []

    async def blocked_fetch(request):
        fetch_calls.append(request.args["url"])
        return CallToolResult(isError=True, content=[TextContent(
            type="text",
            text="The sites robots.txt (https://shop.test/robots.txt), specifies that autonomous fetching is not allowed",
        )])

    async def ok_browser(request):
        return CallToolResult(content=[TextContent(
            type="text",
            text="- Page URL: https://shop.test/cart.php\n### Snapshot\n- $10/yr",
        )])

    try:
        run1 = Run(q, batch1.task_id)
        journal1 = evidence.Evidence(batch1, run1)
        first = await journal1(SimpleNamespace(name="fetch", args={"url": "https://shop.test/cart.php?a=1"}), blocked_fetch)
        assert first.isError
        assert "browser_navigate" in first.content[-1].text
        # 同任务再次 fetch 同域名直接短路，不再调用外部 MCP。
        second = await journal1(SimpleNamespace(name="fetch", args={"url": "https://shop.test/cart.php?a=2"}), blocked_fetch)
        assert second.isError
        assert "browser_navigate" in second.content[0].text
        assert len(fetch_calls) == 1
        assert run1.tool_failures == 0 and run1.total_failures == 0 and not run1.finish_only
        # 切换浏览器不受 fetch 短路影响。
        nav = await journal1(SimpleNamespace(name="browser_navigate", args={"url": "https://shop.test/cart.php"}), ok_browser)
        assert not nav.isError
        # 跨任务通过 Queue TTL 缓存直接短路，避免重复撞 robots.txt。
        run2 = Run(q, batch2.task_id)
        journal2 = evidence.Evidence(batch2, run2)
        third = await journal2(SimpleNamespace(name="fetch", args={"url": "https://shop.test/cart.php?a=3"}), blocked_fetch)
        assert third.isError and "robots_disallowed" in third.content[0].text
        assert len(fetch_calls) == 1
        # http_403 仅在当前任务内短路，不写入跨任务缓存，避免偶发风控误伤后续任务。
        async def transient_403(request):
            fetch_calls.append(request.args["url"])
            return CallToolResult(isError=True, content=[TextContent(type="text", text="Failed to fetch: status code 403")])

        r403_first = await journal1(SimpleNamespace(name="fetch", args={"url": "https://forum.test/1"}), transient_403)
        assert r403_first.isError and "browser_navigate" in r403_first.content[-1].text
        r403_same_task = await journal1(SimpleNamespace(name="fetch", args={"url": "https://forum.test/2"}), transient_403)
        assert r403_same_task.isError and "http_403" in r403_same_task.content[0].text
        assert len(fetch_calls) == 2
        assert not q.is_fetch_blocked("forum.test")
        events = [e["error"] for e in q.status(batch1.task_id)["events"] if e["step"] == "tool_failed"]
        assert events == ["robots_disallowed", "fetch_short_circuit", "http_403", "fetch_short_circuit"]
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_browser_error_page_resets_url_without_failing(tmp_path):
    """Landing on chrome-error:// clears current URL and asks the model to navigate instead of failing."""
    batch = sample()
    q = Queue(tmp_path, None)
    q.submit(batch)
    run = Run(q, batch.task_id)
    journal = evidence.Evidence(batch, run)
    journal.url = "https://shop.test/sale"

    async def err_page(request):
        return CallToolResult(content=[TextContent(type="text", text="- Page URL: chrome-error://chromewebdata/\n### Snapshot\n- Error")])

    try:
        res = await journal(SimpleNamespace(name="browser_click", args={"ref": "e1"}), err_page)
        assert not res.isError
        assert journal.url == ""
        assert "non-public or error page" in res.content[-1].text
        assert run.tool_failures == 0
    finally:
        q.db.close()


def test_finish_only_scales_with_batch_size(tmp_path):
    """Larger batches scale cumulative hard failure allowance while keeping consecutive limit at 3."""
    data = sample().model_dump()
    data["items"] = [dict(data["items"][0], id=f"item-{i}") for i in range(5)]
    batch = Batch.model_validate(data)
    q = Queue(tmp_path, None)
    q.submit(batch)
    try:
        run = Run(q, batch.task_id)
        for _ in range(9):
            run.event("tool_failed", tool="browser_click", error="mcp")
            run.event("tool_finished", tool="browser_snapshot")
        assert not run.finish_only
        run.event("tool_failed", tool="browser_click", error="mcp")
        assert run.finish_only
    finally:
        q.db.close()


@pytest.mark.anyio
@pytest.mark.parametrize("effort", ["high", "max"])
async def test_deep_agent_resumes_after_skill_without_replaying(tmp_path, monkeypatch, effort):
    """Exercise the actual compiled graph, tool choice compatibility and SQLite saver."""
    monkeypatch.setenv("DEALS_LLM_BASE_URL", "https://model.test/v1")
    monkeypatch.setenv("DEALS_LLM_API_KEY", "test-key")
    monkeypatch.setenv("DEALS_LLM_MODEL", "test-model")
    monkeypatch.setenv("DEALS_LLM_REASONING_EFFORT", "low")
    monkeypatch.setattr(mcp_tools, "connections", lambda: (
        {"fetch": {"url": "https://fetch.test/mcp", "transport": "streamable_http"}}))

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
    attempts = []
    second_call = asyncio.Event()

    async def reply(self, request, **kwargs):
        data = json.loads(request.content)
        assert data["reasoning_effort"] == effort
        assert data.get("tool_choice") == "required"
        tools = {t["function"]["name"]: t["function"] for t in data["tools"]}
        assert {"BatchResult", "fetch"} <= tools.keys()
        assert "read_file" not in tools
        assert tools["fetch"]["description"] == "Native fetch"
        assert set(tools["fetch"]["parameters"]["properties"]) == {"url", "max_length"}
        assert not tools.keys() & {"task", "execute", "write_file", "edit_file", "browser", "check_coupon", "ls", "write_todos"}
        assert "cart_context" not in data["messages"][0]["content"]
        assert "Identify discount" in data["messages"][0]["content"]
        attempts.append(data["messages"][-1]["role"])
        if len(attempts) == 1:
            name, args = "fetch", {"url": "https://shop.test/sale", "max_length": 1234}
        elif len(attempts) == 2:
            assert "Current public sale" in str(data["messages"][-1])
            second_call.set()
            await asyncio.Event().wait()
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
        assert attempts == ["user", "tool", "tool"]
        status = q.status(batch.task_id)
        assert status["usage"]["input_tokens"] == 20
        assert status["usage"]["fetch_calls"] == 1
        assert next(iter(Run(q, batch.task_id).documents.values()))["text"] == "Current public sale"
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_parallel_fetch_calls_run_concurrently(tmp_path):
    """Multiple fetch calls in one turn must run concurrently outside Evidence.lock."""
    batch = sample()
    q = Queue(tmp_path, None)
    q.submit(batch)
    run = Run(q, batch.task_id)
    journal = evidence.Evidence(batch, run)
    entered = 0
    both_entered = asyncio.Event()

    async def slow_fetch(request):
        nonlocal entered
        entered += 1
        if entered == 2:
            both_entered.set()
        await asyncio.wait_for(both_entered.wait(), timeout=2)
        return CallToolResult(content=[TextContent(type="text", text=f"Contents of {request.args['url']}:\n$10")])

    try:
        r1, r2 = await asyncio.gather(
            journal(SimpleNamespace(name="fetch", args={"url": "https://shop.test/a"}), slow_fetch),
            journal(SimpleNamespace(name="fetch", args={"url": "https://shop.test/b"}), slow_fetch),
        )
        assert not r1.isError and not r2.isError
        assert run.usage["fetch_calls"] == 2 and len(run.documents) == 2
    finally:
        q.db.close()


@pytest.mark.anyio
async def test_review_prefetch_injects_evidence_and_skips_short_shell(tmp_path, monkeypatch):
    """Review prefetch fetches URLs concurrently, cleans HTML, skips short/403 pages and logs no tool failures."""
    data = sample().model_dump()
    data["type"] = "review"
    data["items"][0]["urls"] = [
        "https://shop.test/good",
        "https://shop.test/shell",
        "https://shop.test/forbidden",
    ]
    batch = Batch.model_validate(data)
    q = Queue(tmp_path, None)
    q.submit(batch)
    run = Run(q, batch.task_id)

    async def fake_public(host):
        return host == "shop.test"

    good_html = (
        "<html><body><script>var secret='x';</script><main><h1>KVM-4G Promo</h1>"
        "<p>4 vCPU, 4GB RAM, 80GB NVMe, Tokyo DC, $19.99/year, In Stock and ready for instant activation.</p>"
        "<a href='/cart?pid=4'>Order</a></main></body></html>"
    )

    async def fake_send(self, request, **kwargs):
        url = str(request.url)
        if url.endswith("/good"):
            return httpx.Response(200, request=request, headers={"content-type": "text/html"}, text=good_html)
        if url.endswith("/shell"):
            return httpx.Response(200, request=request, headers={"content-type": "text/html"}, text="<html><body>Just a moment...</body></html>")
        return httpx.Response(403, request=request, headers={"content-type": "text/html"}, text="Forbidden")

    monkeypatch.setattr(evidence, "public_destination", fake_public)
    monkeypatch.setattr(httpx.AsyncClient, "send", fake_send)
    try:
        prefetched = await evidence.prefetch_review(batch, run)
        assert len(prefetched) == 1
        assert prefetched[0]["evidence_id"] == "evidence-1"
        assert prefetched[0]["url"] == "https://shop.test/good"
        assert "KVM-4G Promo" in prefetched[0]["text"] and "secret" not in prefetched[0]["text"]
        assert "evidence-1" in run.documents
        assert run.documents["evidence-1"]["links"] == ["https://shop.test/cart?pid=4"]
        assert run.tool_failures == 0 and run.total_failures == 0
    finally:
        q.db.close()


def test_check_urls_schema_validation():
    """Offer and Review accept up to 5 check_urls and reject more than 5."""
    from deals.schemas import Offer, Review
    from pydantic import ValidationError

    urls = [f"https://shop.test/p/{i}" for i in range(5)]
    offer = Offer(merchant="Shop", plan="KVM", evidence_url="https://shop.test/sale", check_urls=urls)
    review = Review(verdict="valid", reason="ok", check_urls=urls)
    assert len(offer.check_urls) == 5 and len(review.check_urls) == 5
    with pytest.raises(ValidationError):
        Review(verdict="valid", reason="ok", check_urls=[*urls, "https://shop.test/p/6"])

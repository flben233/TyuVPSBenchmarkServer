"""Connect native MCP tools directly to a task-local Deep Agent."""

import asyncio
import json
import os
import re
from contextlib import AsyncExitStack, asynccontextmanager
from pathlib import Path
from urllib.parse import urlsplit

from langchain_mcp_adapters.client import MultiServerMCPClient
from langchain_mcp_adapters.tools import load_mcp_tools

from .evidence import Evidence

CATALOG_TOOLS = {"search_campaigns", "get_campaign"}


def connections():
    """Resolve only Deals MCP credentials and isolate errors between providers."""
    path = Path(os.getenv("DEALS_MCP_CONFIG_PATH", "deals-mcp.json"))
    config = json.loads(path.read_text("utf-8-sig")) if path.is_file() else {}
    servers = {}
    for name, entry in config.get("mcpServers", {}).items():
        # A mounted external provider must never receive the internal bearer token.
        if name == "deals":
            continue
        def expand(text):
            allowed = {f"DEALS_{name.upper()}_MCP_{suffix}" for suffix in ("URL", "TOKEN")}

            def replace(match):
                key = match[1]
                if key not in allowed or not os.getenv(key, "").strip():
                    raise ValueError("unconfigured")
                return os.environ[key].strip()

            return re.sub(r"\$\{([^}]*)}", replace, text)

        try:
            url = expand(entry["url"])
            parsed = urlsplit(url)
            transport = entry["transport"]
            if (parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username
                    or transport not in ("sse", "streamable_http")):
                raise ValueError("invalid configuration")
            headers = {key: expand(value) for key, value in entry.get("headers", {}).items()}
            servers[name] = dict(transport=transport, url=url, headers=headers)
        except (KeyError, ValueError, TypeError, AttributeError):
            continue
    if token := os.getenv("DEALS_INTERNAL_TOKEN", "").strip():
        servers["deals"] = dict(transport="streamable_http",
                                url=os.getenv("DEALS_CATALOG_MCP_URL") or "http://backend:12345/internal/deals/mcp",
                                headers={"Authorization": f"Bearer {token}"})
    return servers


async def health():
    """Probe discovery without exposing endpoint URLs, headers or response bodies."""
    try:
        servers = connections()
    except (OSError, ValueError, AttributeError):
        return {"fetch": "invalid_config", "playwright": "invalid_config"}
    client = MultiServerMCPClient(servers)

    async def probe(name):
        if name not in servers:
            return "unconfigured"
        try:
            async with asyncio.timeout(7), client.session(name) as session:
                tools = await load_mcp_tools(session)
                if name == "deals" and {t.name for t in tools} != CATALOG_TOOLS:
                    return "invalid_config"
                return "ready"
        except Exception as exc:
            while isinstance(exc, BaseExceptionGroup):
                exc = exc.exceptions[0]
            if getattr(getattr(exc, "response", None), "status_code", 0) in (401, 403):
                return "auth"
            return "timeout" if isinstance(exc, TimeoutError) else "unavailable"
    status = {}
    for name in servers.keys():
        status[name] = await probe(name)
    return status


@asynccontextmanager
async def task_tools(batch, run):
    """Only publication can read history; email never gets external navigation."""
    servers = connections()
    if not batch.uses_catalog:
        servers.pop("deals", None)
    if batch.email and batch.type == "extract":
        servers = {k: v for k, v in servers.items() if k == "deals"}
    if not servers:
        yield []
        return
    client = MultiServerMCPClient(servers)
    evidence = Evidence(batch, run, run.queue.browser_lock)
    tools = []
    stack = AsyncExitStack()
    # AsyncExitStack unwinds sessions before releasing the shared browser profile.
    stack.callback(evidence.release_browser)
    try:
        for name in servers.keys():
            run.event("connecting", tool=name)
            try:
                async with asyncio.timeout(45):
                    session = await stack.enter_async_context(client.session(name))
                    interceptor = evidence.lookup if name == "deals" else evidence
                    native = await load_mcp_tools(session, server_name=name, tool_interceptors=[interceptor])
                # Browser interaction uses the native schemas; host-side code execution, tab switching and closing are excluded.
                tools.extend(t for t in native if (t.name in CATALOG_TOOLS) == (name == "deals")
                             and not t.name.startswith("browser_run_code")
                             and t.name not in ("browser_tabs", "browser_close")
                             and not (evidence.text_only and t.name == "browser_take_screenshot"))
            except Exception as exc:
                run.event("tool_failed", tool=name, error=type(exc).__name__)
        yield tools
    finally:
        # Keep graph/model exceptions out of MCP's nested AnyIO task groups.
        await stack.aclose()

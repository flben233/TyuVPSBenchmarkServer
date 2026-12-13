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


def connections():
    """Resolve only Deals MCP credentials and isolate errors between providers."""
    path = Path(os.getenv("DEALS_MCP_CONFIG_PATH", "deals-mcp.json"))
    config = json.loads(path.read_text("utf-8-sig")) if path.is_file() else {}
    servers = {}
    for name in ("fetch", "playwright"):
        def expand(text):
            allowed = {f"DEALS_{name.upper()}_MCP_{suffix}" for suffix in ("URL", "TOKEN")}

            def replace(match):
                key = match[1]
                if key not in allowed or not os.getenv(key, "").strip():
                    raise ValueError("unconfigured")
                return os.environ[key].strip()

            return re.sub(r"\$\{([^}]*)}", replace, text)

        try:
            entry = config["mcpServers"][name]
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
    return servers, set(config.get("cart_hosts", [])), set(config.get("browser_only_hosts", []))


def supports_cart(tools):
    """No cross-product reuse of a default browser context."""
    if not {"browser_tabs", "browser_click", "browser_snapshot"} <= tools.keys():
        return False
    params = tools["browser_tabs"].args_schema.get("properties", {})
    return (bool({"browser_type", "browser_fill_form"} & tools.keys())
            and params.get("isolatedContext", {}).get("type") == "string"
            and "url" in params and "new" in params.get("action", {}).get("enum", []))


async def health():
    """Probe discovery without exposing endpoint URLs, headers or response bodies."""
    try:
        servers, cart_hosts, _ = connections()
    except (OSError, ValueError, AttributeError):
        return {"fetch": "invalid_config", "playwright": "invalid_config"}
    client = MultiServerMCPClient(servers)

    async def probe(name, required):
        if name not in servers:
            return "unconfigured"
        try:
            async with asyncio.timeout(7), client.session(name) as session:
                tools = {t.name: t for t in await load_mcp_tools(session)}
                if name == "playwright" and cart_hosts and not supports_cart(tools):
                    return "missing_tool"
                return "ready" if required <= tools.keys() else "missing_tool"
        except Exception as exc:
            while isinstance(exc, BaseExceptionGroup):
                exc = exc.exceptions[0]
            if getattr(getattr(exc, "response", None), "status_code", 0) in (401, 403):
                return "auth"
            return "timeout" if isinstance(exc, TimeoutError) else "unavailable"

    browser_tools = {"browser_navigate", "browser_snapshot"}
    if os.getenv("DEALS_EXTRACT_TEXT_ONLY") != "1":
        browser_tools.add("browser_take_screenshot")
    fetch, playwright = await asyncio.gather(probe("fetch", {"fetch"}), probe("playwright", browser_tools))
    return {"fetch": fetch, "playwright": playwright}


@asynccontextmanager
async def task_tools(batch, run):
    """Only select tools. Keep server descriptions, parameter schemas and live sessions intact."""
    servers, cart_hosts, browser_only = connections()
    client = MultiServerMCPClient(servers)
    evidence = Evidence(batch, run, cart_hosts, browser_only)
    allowed = {"fetch": {"fetch"}}
    if batch.browser:
        allowed["playwright"] = {"browser_navigate", "browser_navigate_back", "browser_snapshot",
                                 "browser_wait_for", "browser_hover", "browser_find",
                                 "browser_select_option", "browser_click"}
        if not evidence.text_only:
            allowed["playwright"].add("browser_take_screenshot")
    tools, contexts = [], {}
    stack = AsyncExitStack()
    try:
        for name, names in allowed.items():
            if name not in servers:
                continue
            run.event("connecting", tool=name)
            try:
                async with asyncio.timeout(45):
                    session = await stack.enter_async_context(client.session(name))
                    native = await load_mcp_tools(session, server_name=name, tool_interceptors=[evidence])
                if name == "playwright" and evidence.options and supports_cart({t.name: t for t in native}):
                    names.update({"browser_type", "browser_fill_form", "browser_tabs"})
                    contexts = {option["id"]: key for key, option in evidence.options.items()}
                tools.extend(tool for tool in native if tool.name in names)
            except Exception as exc:
                run.event("tool_failed", tool=name, error=type(exc).__name__)
        yield tools, contexts
    finally:
        # Keep graph/model exceptions out of MCP's nested AnyIO task groups.
        await stack.aclose()

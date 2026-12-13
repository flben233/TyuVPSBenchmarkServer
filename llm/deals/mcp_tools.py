"""Task-local MCP capabilities. Raw Playwright tools never reach the model."""

import asyncio
import json
import os
import re
import time
from pathlib import Path
from urllib.parse import parse_qs, unquote, urlencode, urljoin, urlsplit

from bs4 import BeautifulSoup
from langchain_core.tools import tool
from langchain_mcp_adapters.client import MultiServerMCPClient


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


def permitted(url, hosts):
    try:
        parsed = urlsplit(url)
        path = unquote(parsed.path).lower()
        return (parsed.scheme == "https" and parsed.hostname in hosts and not parsed.username
                and not parsed.port and "\\" not in url and len(url) <= 4096
                and not re.search(r"aff\.php|checkout|cart\.php|logout|unsubscribe|payment|/login|/register|/order/submit", path)
                and not set(parse_qs(parsed.query.lower(), keep_blank_values=True)).intersection(
                    {"action", "a", "aff", "affiliate", "token", "session", "password"}))
    except ValueError:
        return False


def cart_target(option, allowed):
    u = urlsplit(option.get("purchase_url", ""))
    q = parse_qs(u.query)
    if (u.scheme != "https" or u.netloc not in allowed or not u.path.endswith("/cart.php")
            or len(q.get("pid", [])) != 1 or not re.fullmatch(r"[0-9]+", q["pid"][0])
            or not re.fullmatch(r"[\w.-]{1,80}", option.get("coupon", ""))):
        raise ValueError("not an authorized coupon product")
    cycle = {1: "monthly", 3: "quarterly", 6: "semiannually", 12: "annually",
             24: "biennially", 36: "triennially"}.get(option.get("billing_months"))
    if not cycle or q.get("billingcycle", [cycle]) != [cycle]:
        raise ValueError("unconfirmed billing period")
    params = {k: v[0] for k, v in q.items() if k in ("pid", "region", "location", "currency")}
    return u._replace(query=urlencode(dict(params, a="add", billingcycle=cycle)), fragment="").geturl()


async def invoke(session, name, args, run, host):
    key = "fetch_calls" if name == "fetch" else "browser_calls"
    if run.usage["fetch_calls"] + run.usage["browser_calls"] >= 48:
        raise ValueError("tool limit")
    run.usage[key] += 1
    run.event("tool_started", tool=name, host=host)
    start = time.monotonic()
    result = await session.call_tool(name, args)
    if result.isError:
        raise ValueError("tool rejected")
    run.event("tool_finished", tool=name, host=host, ms=int(1000 * (time.monotonic() - start)))
    return result.content


def text(parts):
    return "\n".join(part.text for part in parts if part.type == "text")[:16000]


def cart_control(snapshot, role, label):
    if re.search(r"login|log in|sign in|checkout|place order|登录|提交订单|支付", snapshot, re.I):
        raise ValueError("restricted cart")
    refs = re.findall(rf'^\s*- {role} "{label}"(?: \[active\])? \[ref=(e\d+)\]', snapshot, re.I | re.M)
    if len(refs) != 1:
        raise ValueError("ambiguous controls")
    return {"ref": refs[0], "element": role}


async def browse(call, url, screenshot, option):
    def check_cart(snapshot):
        # Do not type into a redirected form or credit another product's confirmation.
        if re.findall(r"(?m)^- Page URL: (.+)$", snapshot) != [url]:
            raise ValueError("cart changed")
        if re.search(r"login|log in|sign in|登录", snapshot, re.I):
            raise ValueError("restricted cart")

    await call("browser_navigate", {"url": url})
    before = text(await call("browser_snapshot", {}))
    actual = re.search(r"(?m)^- Page URL: (.+)$", before)
    if actual and urlsplit(actual[1]).netloc != urlsplit(url).netloc:
        raise ValueError("redirected browser")
    doc = {"url": url, "text": before, "view": "browser"}
    if option:
        # Only explicitly approved, isolated cart deployments with known non-order controls.
        check_cart(before)
        field = cart_control(before, "textbox", r"(?:promo|coupon|discount) code")
        button = r"(?:apply|validate)(?: (?:promo|coupon|discount))?(?: code)?"
        cart_control(before, "button", button)
        await call("browser_type", dict(field, text=option["coupon"], submit=False))
        # Filling a field may cause the page to change or prompt for login.
        filled = text(await call("browser_snapshot", {}))
        check_cart(filled)
        await call("browser_click", cart_control(filled, "button", button))
        after = text(await call("browser_snapshot", {}))
        check_cart(after)
        # A new snapshot number, focus change or the input echo is not confirmation.
        def cart_text(snapshot):
            lines = [line for line in snapshot.splitlines() if "- textbox " not in line and not line.startswith("###")]
            return re.sub(r" \[(?:ref=e\d+|active)\]", "", "\n".join(lines))

        if (option.get("region", "").lower() not in (before + after).lower()
                or cart_text(after) == cart_text(filled) or option["coupon"].lower() not in after.lower()):
            raise ValueError("unconfirmed cart")
        doc.update(url=url + "#cart", view="cart", text=after, before_coupon=before[:4000], option_id=option["id"])
    elif screenshot:
        parts = await call("browser_take_screenshot", {"type": "jpeg"})
        doc["images"] = [f"data:{p.mimeType};base64,{p.data}" for p in parts
                         if p.type == "image" and p.mimeType in ("image/jpeg", "image/png") and len(p.data) <= 2800000][:1]
    return doc


def selected_content(body, selector):
    """Parse only a configured source selector, retaining observed link targets."""
    soup = BeautifulSoup(body, "html.parser")
    for tag in soup.select("script, style, template"):
        tag.decompose()
    cards = []
    for node in soup.select(selector, limit=50):
        links = [f"[{a.get_text(' ', strip=True)}]({a['href']})" for a in node.select("a[href]")[:10]]
        cards.append("\n".join([node.get_text(" ", strip=True), *links]))
    if not cards:
        raise LookupError("selector mismatch")
    return "\n\n".join(cards)[:16000]


async def health():
    """Probe discovery on demand. Do not expose endpoint URLs, headers or response bodies."""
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
                tools = {t.name for t in (await session.list_tools()).tools}
                return "ready" if required <= tools else "missing_tool"
        except Exception as exc:
            while isinstance(exc, BaseExceptionGroup):
                exc = exc.exceptions[0]
            if getattr(getattr(exc, "response", None), "status_code", 0) in (401, 403):
                return "auth"
            return "timeout" if isinstance(exc, TimeoutError) else "unavailable"

    browser_tools = {"browser_navigate", "browser_snapshot", "browser_take_screenshot"}
    if cart_hosts:
        browser_tools.update({"browser_type", "browser_click"})
    fetch, playwright = await asyncio.gather(probe("fetch", {"fetch"}), probe("playwright", browser_tools))
    return {"fetch": fetch, "playwright": playwright}


def build_tools(batch, run):
    servers, cart_hosts, browser_only = connections()
    client = MultiServerMCPClient(servers)
    parents = {}
    for item in batch.items:
        for url in item.urls:
            parents[url] = ""
        if item.document and not batch.email:
            parents[item.document.url] = ""
            for link in item.document.links:
                parents.setdefault(link, item.document.url)
    for doc in run.documents.values():
        for link in doc.get("links", []):
            parents.setdefault(link, doc["url"])
    lock = asyncio.Lock()

    async def read(server, url, offset=0, screenshot=False, option=None, use_selector=False):
        if not option and (url not in parents or not permitted(url, batch.hosts)):
            return "Not an allowed, observed public link."
        host = urlsplit(url).hostname
        if server == "fetch" and host in browser_only:
            return "Use the desktop browser."
        if server not in servers:
            run.event("tool_failed", tool=server, error="unconfigured")
            return "Tool unavailable. Retry later."
        key = json.dumps([server, url, offset, screenshot, option and option["id"], use_selector])
        async with lock:
            if key not in run.documents:
                if len(run.documents) >= batch.max_fetch * 2 + 2 or not 0 <= offset <= 100000:
                    return "Page limit reached."
                try:
                    run.event("connecting", tool=server, host=host)
                    async with asyncio.timeout(45), client.session(server) as session:
                        available = {t.name: t for t in (await session.list_tools()).tools}

                        async def call(name, args):
                            if name not in available:
                                raise LookupError
                            if name == "browser_click" and not run.claim_cart(option["id"]):
                                raise ValueError("cart interaction already attempted")
                            # Playwright MCP 0.0.87 uses target instead of the older ref/element pair.
                            if "ref" in args and "target" in available[name].inputSchema.get("required", []):
                                args["target"] = args.pop("ref")
                                args.pop("element")
                            return await invoke(session, name, args, run, host)

                        if server == "fetch":
                            if use_selector and batch.selector:
                                parts = await call("fetch", dict(url=url, start_index=offset, max_length=180000, raw=True))
                                raw = "\n".join(p.text for p in parts if p.type == "text")[:180000]
                                body = selected_content(raw, batch.selector)
                            else:
                                body = text(await call("fetch", dict(url=url, start_index=offset, max_length=14500, raw=False)))
                            doc = {"url": url, "text": body}
                        else:
                            doc = await browse(call, url, screenshot, option)
                    if not doc["text"].strip():
                        raise ValueError
                    doc["parent"] = parents.get(url, "")
                    links = re.findall(r"\]\(([^)\s]+)|/url:\s*(\S+)", doc["text"])
                    doc["links"] = list(dict.fromkeys(urljoin(url, a or b) for a, b in links))[:100]
                    for link in doc["links"]:
                        parents.setdefault(link, url)
                    run.snapshot(key, doc)
                except Exception as exc:
                    while isinstance(exc, BaseExceptionGroup):
                        exc = exc.exceptions[0]
                    status = getattr(getattr(exc, "response", None), "status_code", 0)
                    error = "auth" if status in (401, 403) else type(exc).__name__
                    run.event("tool_failed", tool=server, host=host, error=error)
                    return "No evidence. Tool failed: " + error
            doc = run.documents[key]
            body = json.dumps({k: v for k, v in doc.items() if k != "images"}, ensure_ascii=False)
            if doc.get("images"):
                return [{"type": "text", "text": body},
                        {"type": "image_url", "image_url": {"url": doc["images"][0]}}]
            return body

    @tool
    async def fetch(url: str, start_index: int = 0, use_selector: bool = False):
        """Read a known URL via Fetch MCP. Continue with start_index or use_selector for configured HTML cards."""
        return await read("fetch", url, start_index, use_selector=use_selector)

    @tool
    async def browser(url: str, screenshot: bool = False):
        """Read a dynamic public page in an isolated desktop browser. Capture a poster if needed."""
        return await read("playwright", url, screenshot=screenshot and os.getenv("DEALS_EXTRACT_TEXT_ONLY") != "1")

    @tool
    async def check_coupon(option_id: int):
        """Check a known public coupon for this exact option in an isolated anonymous cart."""
        for item in batch.items:
            for option in item.options:
                if option.get("id") == option_id:
                    try:
                        url = cart_target(option, cart_hosts.intersection(batch.hosts))
                    except ValueError:
                        break
                    return await read("playwright", url, option=option)
        return "No authorized cart. Do not infer expiration."

    tools = [fetch]
    if batch.browser and "playwright" in servers:
        tools.append(browser)
        if cart_hosts and batch.type == "review":
            tools.append(check_coupon)
    return tools

"""Authorize native MCP calls and journal observations independently of model output."""

import asyncio
import ipaddress
import os
import re
import socket
import time
from urllib.parse import urljoin, urlsplit

import tldextract
from mcp.types import CallToolResult, TextContent

from .tasks import BROWSER_ACTION_BUDGET, CATALOG_BUDGET, PAGE_TOOLS, now


# Use the bundled suffix list, including shared-hosting tenants, without network updates.
_suffix = tldextract.TLDExtract(suffix_list_urls=(), include_psl_private_domains=True, cache_dir=None)
_FETCH_HTTP_STATUS = re.compile(r"\b(?:status(?:\s+code)?|http(?:/\d(?:\.\d)?)?)\D{0,10}(401|403|404|409|429|5\d\d)\b", re.I)
_FETCH_FALLBACK_ERRORS = {"robots_disallowed", "http_401", "http_403", "http_409"}


def classify_fetch_error(text):
    """Classify sanitized fetch MCP error text into a stable category."""
    lower = text.lower()
    if "robots.txt" in lower:
        return "robots_disallowed"
    match = _FETCH_HTTP_STATUS.search(text)
    if match:
        return f"http_{match.group(1)}"
    return "mcp"


def site(url):
    """Return the public HTTPS registrable domain; unknown suffixes use the last two labels."""
    try:
        u = urlsplit(url)
        host = (u.hostname or "").rstrip(".")
        if (u.scheme != "https" or u.username is not None or u.port not in (None, 443)
                or "\\" in url or "." not in host or not host[-1].isalpha()
                or host.endswith((".localhost", ".local", ".internal", ".home.arpa", ".lan", ".onion"))):
            return ""
        parts = _suffix(host)
        return parts.top_domain_under_public_suffix if parts.suffix else ".".join(host.split(".")[-2:])
    except (ValueError, TypeError):
        return ""


async def public_destination(host):
    """Preflight external links; the MCP network must independently enforce this on every hop."""
    async with asyncio.timeout(5):
        addresses = await asyncio.get_running_loop().getaddrinfo(host, 443, type=socket.SOCK_STREAM)
    for _, _, _, _, dest in addresses:
        ip = ipaddress.ip_address(dest[0])
        if (not ip.is_global or ip.is_multicast or ip.is_reserved or
                ip.version == 6 and (ip.ipv4_mapped or ip.sixtofour or ip.teredo)):
            return False
    return bool(addresses)


class Evidence:
    """Track public destinations, tool usage and snapshots for one graph."""

    def __init__(self, batch, run, browser_lock=None):
        """Initialize task-local evidence tracking without a live browser."""
        self.batch, self.run = batch, run
        self.lock = asyncio.Lock()
        self.browser_lock = browser_lock
        self.using_browser = False
        self.text_only = os.getenv("DEALS_EXTRACT_TEXT_ONLY") == "1"
        self.url = self.snapshot = ""
        # 单任务内记住已被 robots/4xx 拒绝 fetch 的主机，避免重复调用。
        self.fetch_blocked = {}

    def release_browser(self):
        """Release the profile after the owning MCP session has closed, even on cancellation."""
        if self.using_browser:
            self.browser_lock.release()
            self.using_browser = False

    def destination(self, url):
        """Allow any public HTTPS URL; SSRF protection is enforced by site() and public_destination()."""
        if not site(url):
            raise PermissionError("Only public HTTPS URLs are allowed.")
        return url

    async def lookup(self, request, handler):
        """Read merchant catalog history. History grants neither navigation nor evidence."""
        name = request.name
        domain = request.args.get("domain", "")
        try:
            if not isinstance(domain, str) or any(c in domain for c in "/?#@:"):
                raise PermissionError
            root = site("https://" + domain)
            if not root or self.batch.type == "review" or self.run.catalog_calls >= CATALOG_BUDGET:
                raise PermissionError
            self.run.event("tool_started", tool=name, host=root)
            start = time.monotonic()
            async with asyncio.timeout(12):
                result = await handler(request)
            if result.isError or not result.structuredContent or result.structuredContent.get("domain") != root:
                raise ValueError
            progress = self.run.catalog_read(name, result.structuredContent)
            self.run.event("tool_finished", tool=name, host=root, catalog_progress=progress,
                           ms=int(1000 * (time.monotonic() - start)))
            return result
        except Exception as exc:
            self.run.event("tool_failed", tool=name, error=type(exc).__name__)
            return CallToolResult(isError=True, content=[TextContent(
                type="text", text="Catalog lookup failed. Use a valid public merchant domain or retry the item.")])

    def record(self, name, url, result):
        """Journal page data separately from the model's final interpretation."""
        body = "\n".join(p.text for p in result.content if p.type == "text")
        doc = {}
        if name == "fetch":
            location = re.match(r"Contents of ([^\s]+):\s", body)
            if location:
                url = self.destination(location[1])
        else:
            actual = re.search(r"(?m)^- Page URL: (.+)$", body)
            if actual:
                actual_url = actual[1].strip()
                # 浏览器跳到 chrome-error:// 或 about:blank 等非公开页时清空当前地址并提示恢复。
                if not site(actual_url):
                    self.url = self.snapshot = ""
                    result.content.append(TextContent(type="text", text=(
                        "No new evidence. Browser landed on a non-public or error page. "
                        "Use browser_navigate to open a valid HTTPS URL.")))
                    return
                url = actual_url
            if url != self.url:
                self.snapshot = ""
            self.url = url
            doc["view"] = "browser"
            if name == "browser_take_screenshot":
                doc["images"] = [f"data:{p.mimeType};base64,{p.data}" for p in result.content
                                 if p.type == "image" and p.mimeType in ("image/jpeg", "image/png")
                                 and len(p.data) <= 2800000][:1]
                body = self.snapshot
            else:
                _, marker, snapshot = body.partition("### Snapshot")
                body = snapshot.partition("\n")[2].split("\n### ", 1)[0] if marker else body
                # Playwright may return only a server-local YAML link after navigation.
                if (not marker and name != "browser_snapshot") or re.fullmatch(r"- \[Snapshot\]\(.+\)", body.strip()):
                    self.snapshot = ""
                    ids = [key for key, doc in self.run.documents.items() if doc["url"] == url]
                    result.content.append(TextContent(type="text", text=(
                        "No new evidence. Use browser_snapshot without a filename for inline text. "
                        "Previous evidence IDs for this URL: " + (", ".join(ids) or "none"))))
                    return
                self.snapshot = body
        if not url or not body.strip() and not doc.get("images"):
            raise ValueError("empty page")
        key = f"evidence-{len(self.run.documents) + 1}"
        doc.update(id=key, task_id=self.batch.task_id, captured_at=now(), tool=name, url=url, text=body[:180000])
        links = re.findall(r"""\]\(([^)\s]+)|/url:\s*(\S+)|\bhref=["']([^"']+)""", doc["text"])
        doc["links"] = list(dict.fromkeys(urljoin(url, a or b or c) for a, b, c in links))[:100]
        self.run.snapshot(key, doc)
        result.content.append(TextContent(type="text", text=f"evidence_id={key}"))

    async def _call_fetch(self, request, handler):
        """Run fetch network I/O outside self.lock so parallel fetch calls execute concurrently."""
        name, usage, host = request.name, self.run.usage, ""
        try:
            url = self.destination(request.args.get("url", ""))
            host = urlsplit(url).hostname or ""
            async with self.lock:
                # 已知被 robots/4xx 阻止 fetch 的主机直接短路，引导改用浏览器，不消耗抓取预算。
                blocked = self.fetch_blocked.get(host) or self.run.queue.is_fetch_blocked(host)
                if blocked:
                    self.run.event("tool_failed", tool=name, host=host, error="fetch_short_circuit")
                    return CallToolResult(isError=True, content=[TextContent(
                        type="text",
                        text=(f"Fetch is blocked on {host} ({blocked}). "
                              "Do not call fetch on this host; use browser_navigate instead."),
                    )])
                if self.run.page_calls >= self.batch.max_fetch:
                    raise PermissionError("Page budget reached.")
            if not await public_destination(host):
                raise PermissionError("Only public destinations are allowed.")
            async with self.lock:
                if self.run.page_calls >= self.batch.max_fetch:
                    raise PermissionError("Page budget reached.")
                usage["fetch_calls"] += 1
                self.run.event("tool_started", tool=name, host=host)
            start = time.monotonic()
            async with asyncio.timeout(45):
                result = await handler(request)
            async with self.lock:
                if self.text_only:
                    result = result.model_copy(update={"content": [p for p in result.content if p.type == "text"]})
                if result.isError:
                    text = "\n".join(p.text for p in result.content if p.type == "text")
                    category = classify_fetch_error(text)
                    self.run.event("tool_failed", tool=name, host=host, error=category)
                    if category in _FETCH_FALLBACK_ERRORS:
                        self.fetch_blocked[host] = category
                        # 仅对确定性的 robots.txt 拒绝写入跨任务缓存；401/403/409 可能为偶发风控，仅在当前任务内短路。
                        if category == "robots_disallowed":
                            self.run.queue.mark_fetch_blocked(host, category)
                        hint = TextContent(
                            type="text",
                            text=(f"Fetch is blocked on {host} ({category}). "
                                  "Do not retry fetch on this host; switch to browser_navigate instead."),
                        )
                        result = result.model_copy(update={"content": [*result.content, hint]})
                    return result
                self.record(name, url, result)
                self.run.event("tool_finished", tool=name, host=host, ms=int(1000 * (time.monotonic() - start)))
                return result
        except Exception as exc:
            async with self.lock:
                self.run.event("tool_failed", tool=name, host=host, error=type(exc).__name__)
            message = str(exc) if isinstance(exc, PermissionError) else "No evidence. Tool failed: " + type(exc).__name__
            return CallToolResult(isError=True, content=[TextContent(type="text", text=message)])

    async def __call__(self, request, handler):
        if request.name == "fetch":
            return await self._call_fetch(request, handler)
        name, usage = request.name, self.run.usage
        async with self.lock:
            host = ""
            try:
                # 快照、点击等操作独立计数，避免旧的 48 次总上限先耗尽页面预算。
                if name in PAGE_TOOLS:
                    if self.run.page_calls >= self.batch.max_fetch:
                        raise PermissionError("Page budget reached.")
                elif usage["fetch_calls"] + usage["browser_calls"] - self.run.page_calls >= BROWSER_ACTION_BUDGET:
                    raise PermissionError("Browser action budget reached.")
                url = self.url
                if "url" in request.args or name == "browser_navigate":
                    url = self.destination(request.args.get("url", ""))
                    if not await public_destination(urlsplit(url).hostname):
                        raise PermissionError("Only public destinations are allowed.")
                host = urlsplit(url).hostname or ""
                # Acquire on first actual browser use. Fetch and model-only tasks never queue here.
                if name.startswith("browser_") and self.browser_lock and not self.using_browser:
                    if self.browser_lock.locked():
                        self.run.event("waiting_browser", tool=name)
                    await self.browser_lock.acquire()
                    self.using_browser = True
                usage["browser_calls"] += 1
                self.run.event("tool_started", tool=name, host=host)
                start = time.monotonic()
                async with asyncio.timeout(45):
                    result = await handler(request)
                if self.text_only:
                    result = result.model_copy(update={"content": [p for p in result.content if p.type == "text"]})
                if result.isError:
                    self.run.event("tool_failed", tool=name, host=host, error="mcp")
                    self.url = ""
                    return result
                self.record(name, url, result)
                self.run.event("tool_finished", tool=name, host=host, ms=int(1000 * (time.monotonic() - start)))
                return result
            except Exception as exc:
                if not isinstance(exc, PermissionError):
                    self.url = ""
                self.run.event("tool_failed", tool=name, host=host, error=type(exc).__name__)
                message = str(exc) if isinstance(exc, PermissionError) else "No evidence. Tool failed: " + type(exc).__name__
                return CallToolResult(isError=True, content=[TextContent(type="text", text=message)])

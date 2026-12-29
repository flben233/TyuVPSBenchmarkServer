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
    """Track accessible sites, tool usage and snapshots for one graph."""

    def __init__(self, batch, run, browser_lock=None):
        """Restore reachable sites from the input and saved pages, not a live browser."""
        self.batch, self.run = batch, run
        self.lock = asyncio.Lock()
        self.browser_lock = browser_lock
        self.using_browser = False
        self.text_only = os.getenv("DEALS_EXTRACT_TEXT_ONLY") == "1"
        self.url = self.snapshot = ""
        self.roots = set()
        self.observe("https://" + host for host in batch.hosts)
        for item in batch.items:
            self.observe(item.urls)
            self.observe(o.get("purchase_url", "") for o in item.options)
            if item.document and not batch.email:
                self.observe([item.document.url, *item.document.links])
        for doc in run.documents.values():
            if site(doc["url"]) in self.roots:
                self.observe(doc.get("links", []))

    def release_browser(self):
        """Release the profile after the owning MCP session has closed, even on cancellation."""
        if self.using_browser:
            self.browser_lock.release()
            self.using_browser = False

    def observe(self, links):
        """A link grants all paths and subdomains on the same registrable site."""
        self.roots.update(root for url in links if (root := site(url)))

    def destination(self, url):
        """Keep navigation within the input or a site linked by a real page."""
        if site(url) not in self.roots:
            raise PermissionError("Use an entry site or a site linked from an observed page.")
        return url

    async def lookup(self, request, handler):
        """Read only observed merchants. History grants neither navigation nor evidence."""
        name = request.name
        domain = request.args.get("domain", "")
        try:
            if not isinstance(domain, str) or any(c in domain for c in "/?#@:"):
                raise PermissionError
            root = site("https://" + domain)
            if root not in self.roots or self.batch.type == "review" or self.run.catalog_calls >= CATALOG_BUDGET:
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
                type="text", text="Catalog lookup failed. Use an observed merchant domain or retry the item.")])

    def record(self, name, url, result):
        """Journal page data separately from the model's final interpretation."""
        body = "\n".join(p.text for p in result.content if p.type == "text")
        doc = {}
        if name == "fetch":
            location = re.match(r"Contents of (https://[^\s]+):\s", body)
            if location:
                url = self.destination(location[1])
        else:
            actual = re.search(r"(?m)^- Page URL: (.+)$", body)
            if actual:
                url = self.destination(actual[1].strip())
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
        self.observe(doc["links"])
        result.content.append(TextContent(type="text", text=f"evidence_id={key}"))

    async def __call__(self, request, handler):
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
                if "url" in request.args or name in ("fetch", "browser_navigate"):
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
                usage["fetch_calls" if name == "fetch" else "browser_calls"] += 1
                self.run.event("tool_started", tool=name, host=host)
                start = time.monotonic()
                async with asyncio.timeout(45):
                    result = await handler(request)
                if self.text_only:
                    result = result.model_copy(update={"content": [p for p in result.content if p.type == "text"]})
                if result.isError:
                    self.run.event("tool_failed", tool=name, host=host, error="mcp")
                    if name != "fetch":
                        self.url = ""
                    return result
                self.record(name, url, result)
                self.run.event("tool_finished", tool=name, host=host, ms=int(1000 * (time.monotonic() - start)))
                return result
            except Exception as exc:
                if name != "fetch" and not isinstance(exc, PermissionError):
                    self.url = ""
                self.run.event("tool_failed", tool=name, host=host, error=type(exc).__name__)
                message = str(exc) if isinstance(exc, PermissionError) else "No evidence. Tool failed: " + type(exc).__name__
                return CallToolResult(isError=True, content=[TextContent(type="text", text=message)])

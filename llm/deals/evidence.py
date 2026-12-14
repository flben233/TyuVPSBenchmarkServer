"""Authorize native MCP calls and journal observations independently of model output."""

import asyncio
import ipaddress
import os
import re
import socket
import time
from urllib.parse import parse_qs, unquote, urljoin, urlsplit
from uuid import uuid4

from mcp.types import CallToolResult, TextContent

from .tasks import now


# Match action categories in the live accessibility tree, never a model-supplied element description.
RESTRICTED = re.compile(
    r"check[\s-]?out|(?:place|submit|complete|confirm|finish|create) (?:my |your |the )?order|"
    r"\bbuy\b|subscribe|\bpay\b|payment|purchase|download|upload|add[- ]?on|extra fee|"
    r"sign ?in|log ?in|register|password|address|e-?mail|credit card|phone|"
    r"支付|付款|购买|结算|下单|提交订单|订阅|注册|登录|密码|邮箱|电话|地址|增值服务|附加费", re.I)
LOGIN = re.compile(r"login required|must (?:log ?in|sign ?in)|sign in to|textbox [\"'](?:password|密码)|请先登录|登录后|需要登录", re.I)
COUPON = re.compile(r"coupon|discount|promo|voucher|redeem|优惠|折扣|促销|兑换|抵扣|折價|優惠", re.I)
APPLY = re.compile(r"\b(?:apply|redeem|validate|activate|use)\b|应用|核销|兑换|使用|验证|套用", re.I)
BASKET = re.compile(r"(?:add to|view|open|go to|show) (?:my |the )?(?:cart|basket|bag)|购物车|購物車|加入购物袋", re.I)
BLOCKED_PATH = re.compile(
    r"/(?:aff[./]|check-?out|logout|unsubscribe|payment|pay(?:[./]|$)|login|sign-?in|register|"
    r"order/(?:submit|confirm|complete)|place-order|subscribe|download)", re.I)


def root_path(url):
    """Add only the implicit HTTPS root slash; keep query, fragment and escaped bytes intact."""
    return re.sub(r"^(https://[^/?#]+)(?=[?#]|$)", r"\1/", url)


def permitted(url, hosts=None, cart=False):
    """Ordinary fetches never get the permissions of an isolated shopping session."""
    try:
        u = urlsplit(url)
        path = unquote(u.path + "/" + u.fragment).lower()
        query = parse_qs(u.query.lower(), keep_blank_values=True)
        host = u.hostname or ""
        if (u.scheme != "https" or hosts is not None and host not in hosts
                or not re.fullmatch(r"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}", host)
                or host.endswith((".localhost", ".local", ".internal", ".home.arpa", ".lan", ".onion"))
                or u.username is not None or u.port not in (None, 443)
                or "\\" in url or len(url) > 4096 or BLOCKED_PATH.search(path) or re.search(r"[\x00-\x20]", url)
                or any(re.search(r"token|session|password|email|^aff(?:iliate)?$|^ref$|^utm_", k) for k in query)):
            return False
        if not cart and re.search(r"/(?:cart|basket)", path):
            return False
        for key in ("action", "a"):
            if key in query and (not cart or query[key] not in (["add"], ["view"], ["configure"])):
                return False
        return not any(RESTRICTED.search(v) for values in query.values() for v in values)
    except (ValueError, TypeError):
        return False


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
    """One journal per graph. A browser session is never inferred from a URL alone."""

    def __init__(self, batch, run, cart_hosts, browser_only):
        self.batch, self.run, self.browser_only = batch, run, browser_only
        self.lock = asyncio.Lock()
        self.text_only = os.getenv("DEALS_EXTRACT_TEXT_ONLY") == "1"
        self.parents = {url: "" for item in batch.items for url in item.urls}
        self.depth = dict.fromkeys(self.parents, 0)
        self.hosts = cart_hosts.intersection(batch.hosts)
        self.options = {}
        self.history = []
        self.session = uuid4().hex
        self.url = self.snapshot = self.last = self.before = ""
        self.option = None
        self.applied = False
        for item in batch.items:
            if item.document and not batch.email:
                self.parents[item.document.url] = ""
                self.depth[item.document.url] = 0
                self.observe(item.document.url, item.document.links)
            if batch.cart and batch.browser and batch.type == "review" and not batch.email:
                for o in item.options:
                    if (o.get("id") and o.get("plan") and o.get("billing_months") and o.get("currency")
                            and re.fullmatch(r"[\w.-]{1,80}", o.get("coupon", ""))
                            and permitted(o.get("purchase_url", ""), self.hosts, cart=True)):
                        self.options[f"cart-{batch.task_id[:12]}-{o['id']}"] = o
        # Resume public links, never live element references or cart cookies.
        for doc in run.documents.values():
            if doc.get("view") != "cart" and doc["url"] in self.depth:
                self.observe(doc["url"], doc.get("links", []))

    def observe(self, parent, links):
        """Grant only exact URLs reached in this task, not their whole domain."""
        depth = self.depth[parent] + 1
        if depth > 4:
            return
        for link in links:
            if permitted(link) and depth < self.depth.get(link, 5):
                self.parents[link], self.depth[link] = parent, depth

    def control(self, args):
        """Use the exact role/name associated with a unique reference in the last snapshot."""
        ref = args.get("target", args.get("ref"))
        if ("ref" in args and "target" in args or not re.fullmatch(r"e\d+", ref or "")
                or args.get("doubleClick") or args.get("modifiers") or args.get("button", "left") != "left"):
            raise PermissionError("Use one current snapshot ref.")
        matches = [line.strip() for line in self.snapshot.splitlines() if f"[ref={ref}]" in line]
        match = re.match(r'^- (\w+)\b(.*)', matches[0]) if len(matches) == 1 else None
        if not match or RESTRICTED.search(matches[0]) or "[disabled]" in matches[0]:
            raise PermissionError("Missing, ambiguous or restricted control.")
        return match.groups()

    def interaction(self, name, args):
        if name == "browser_fill_form":
            fields = args["fields"]
            if len(fields) != 1 or fields[0].get("type") != "textbox":
                raise PermissionError("Only a single public coupon field may be filled.")
            args = fields[0]
        role, label = self.control(args)
        if name == "browser_hover":
            return
        if name == "browser_select_option" and (len(args["values"]) != 1 or RESTRICTED.search(args["values"][0])):
            raise PermissionError("Select one public product option.")
        if not self.before and ((name == "browser_select_option" and role in ("combobox", "listbox"))
                                or (name == "browser_click" and role in ("radio", "tab", "option"))):
            return
        if not self.option or self.applied:
            raise PermissionError("No authorized coupon session.")
        # A claim is committed before dispatch. A timeout is not proof that the action failed.
        if name in ("browser_type", "browser_fill_form") and role == "textbox" and COUPON.search(label):
            value = args.get("value" if name == "browser_fill_form" else "text")
            if args.get("submit") or value != self.option["coupon"] or self.before:
                raise PermissionError("Only the public coupon, without submit.")
            action = "fill"
        elif name == "browser_click" and role in ("button", "link"):
            if not self.before and BASKET.search(label):
                action = "add" if re.search("add|加入|添加", label, re.I) else "view"
            elif self.before and role == "button":
                # An unlabeled action or a generic action for another form is ambiguous.
                title = label.partition('"')[2].partition('"')[0].strip().lower()
                specific = COUPON.search(title) and (APPLY.search(title) or re.search(r"\badd\b|添加", title))
                if not specific and not APPLY.fullmatch(title.removesuffix(" code")):
                    raise PermissionError("Unconfirmed coupon action.")
                action = "apply"
            elif not self.before and COUPON.search(label) and not APPLY.search(label):
                return
            else:
                raise PermissionError("Unconfirmed basket or coupon action.")
        else:
            raise PermissionError("Unsupported interaction.")
        if action != "view" and not self.run.claim_cart(self.option["id"], action):
            raise PermissionError("Already attempted for this option. Do not repeat.")
        if action == "fill":
            self.before = self.last
        if action == "apply":
            self.applied = True

    def authorize(self, name, args):
        if "filename" in args:
            raise PermissionError("File output is disabled.")
        if name in ("fetch", "browser_navigate", "browser_tabs", "browser_navigate_back") and self.run.page_calls >= self.batch.max_fetch:
            raise PermissionError("Page budget reached.")
        if name in ("fetch", "browser_navigate", "browser_tabs"):
            url = args["url"]
            if name == "browser_tabs":
                key = args.get("isolatedContext")
                option = self.options.get(key)
                if (args.get("action") != "new" or not option or option["purchase_url"] != url
                        or not self.run.claim_cart(option["id"], "open")):
                    raise PermissionError("Open the supplied product in its own new cart_context.")
                # The product URL itself may add a line item. Never replay it after a crash.
                self.session, self.option = key, option
                self.snapshot = self.last = self.before = ""
                self.applied = False
                self.history.clear()
                self.run.event("cart_open", host=urlsplit(url).hostname)
            else:
                # The browser may spell an observed bare origin with a slash. Journal the input
                # spelling so Go can independently reconstruct the exact observed parent chain.
                if url not in self.parents:
                    target = root_path(url)
                    url = next((link for link in self.parents if root_path(link) == target), url)
                if url not in self.parents or not permitted(url) or (self.batch.email and self.batch.type != "review"):
                    raise PermissionError("Only observed public links are allowed.")
            if name == "fetch":
                if urlsplit(url).hostname in self.browser_only:
                    raise PermissionError("Use the desktop browser.")
                if not 0 <= args.get("start_index", 0) <= 180000 or not 0 < args.get("max_length", 5000) <= 180000:
                    raise PermissionError("Fetch a smaller page segment.")
            elif name == "browser_navigate" and self.option:
                raise PermissionError("Do not reuse a basket session for public navigation.")
            elif name == "browser_navigate" and self.url:
                self.history.append(self.url)
            self.run.page_calls += 1
            return url
        if not self.url:
            raise PermissionError("Navigate to an authorized URL first.")
        if name == "browser_navigate_back":
            if self.option or not self.history:
                raise PermissionError("No authorized public history.")
            self.run.page_calls += 1
            return self.history.pop()
        if name in ("browser_click", "browser_type", "browser_fill_form", "browser_select_option", "browser_hover"):
            self.interaction(name, args)
        return self.url

    def record(self, name, url, result):
        body = "\n".join(p.text for p in result.content if p.type == "text")
        doc = {}
        if name == "fetch":
            location = re.match(r"Contents of (https://[^\s]+):\s", body)
            if location and root_path(location[1]) != root_path(url):
                raise ValueError("redirect")
        if name != "fetch":
            actual = re.findall(r"(?m)^- Page URL: (.+)$", body)
            if len(actual) > 1:
                raise ValueError("ambiguous browser location")
            if self.option:
                # A cart may redirect between authorized merchant hosts or update one SPA route in place.
                if actual:
                    url = actual[0].strip()
                if LOGIN.search(body):
                    self.url = self.snapshot = ""
                    raise PermissionError("Login required. Stop and report login_required.")
                if not permitted(url, self.hosts, cart=True):
                    raise ValueError("restricted cart")
                if name == "browser_snapshot":
                    contexts = re.findall(r"(?m)^- Isolated context: (.+)$", body)
                    if not actual or contexts != [self.session]:
                        raise ValueError("unconfirmed isolated context")
                    # Other tabs, generated code and console messages are not this product's evidence.
                    _, marker, snapshot = body.partition("### Snapshot")
                    if not marker:
                        raise ValueError("missing snapshot")
                    body = snapshot.partition("\n")[2].split("\n### ", 1)[0]
            else:
                if actual and root_path(actual[0].strip()) != root_path(url):
                    raise ValueError("redirect")
                if name == "browser_snapshot":
                    _, marker, snapshot = body.partition("### Snapshot")
                    if marker:
                        body = snapshot.partition("\n")[2].split("\n### ", 1)[0]
            self.url = url
            if name == "browser_take_screenshot":
                doc["images"] = [f"data:{p.mimeType};base64,{p.data}" for p in result.content
                                 if p.type == "image" and p.mimeType in ("image/jpeg", "image/png")
                                 and len(p.data) <= 2800000][:1]
                if not doc["images"]:
                    raise ValueError("missing screenshot")
                body = self.snapshot
            elif name == "browser_snapshot":
                self.snapshot = body
            else:
                self.snapshot = ""
                return
            doc.update(view="browser", session_id=self.session, parent_id=self.last)
            if self.option:
                phase = "after" if self.applied else "filled" if self.before else "before"
                doc.update(view="cart", option_id=self.option["id"], product_url=self.option["purchase_url"],
                           phase=phase, before_id=self.before)
                # Reflected input and generated Playwright code are not merchant evidence.
                body = "\n".join(line for line in body.splitlines() if "- textbox " not in line)
        if not body.strip() and not doc.get("images"):
            raise ValueError("empty page")
        key = f"evidence-{len(self.run.documents) + 1}"
        doc.update(id=key, task_id=self.batch.task_id, captured_at=now(), tool=name, url=url,
                   parent=self.parents.get(url, ""), text=body[:180000])
        if doc.get("view") != "cart":
            links = re.findall(r"""\]\(([^)\s]+)|/url:\s*(\S+)|\bhref=["']([^"']+)""", doc["text"])
            doc["links"] = list(dict.fromkeys(urljoin(url, a or b or c) for a, b, c in links))[:100]
            self.observe(url, doc["links"])
        self.run.snapshot(key, doc)
        if name == "browser_snapshot":
            self.last = key
        note = f"evidence_id={key}"
        if doc.get("phase"):
            note += f" option_id={doc['option_id']} phase={doc['phase']} before_evidence_id={self.before}"
            self.run.event("cart_" + doc["phase"], tool=name, host=urlsplit(url).hostname)
        elif name == "browser_snapshot" and self.batch.type != "review":
            note += (" For each available priced offer copy just the price text from ONE node as quote. "
                     "Never join nodes. Include currency and billing_months separately. "
                     "For zero stock quote the exact plan and count together, including intervening snapshot text.")
        result.content.append(TextContent(type="text", text=note))

    async def __call__(self, request, handler):
        name, usage = request.name, self.run.usage
        async with self.lock:
            host = ""
            try:
                if usage["fetch_calls"] + usage["browser_calls"] >= 48:
                    raise PermissionError("Tool budget reached.")
                url = self.authorize(name, request.args)
                host = urlsplit(url).hostname
                if name in ("browser_navigate", "browser_tabs", "browser_navigate_back", "fetch"):
                    if not await public_destination(host):
                        raise PermissionError("Only public destinations are allowed.")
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

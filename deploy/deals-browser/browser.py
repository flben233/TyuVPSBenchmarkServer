"""Disposable, unauthenticated browser contexts for the Go Deals worker."""
import asyncio
import hmac
import ipaddress
import os
import re
import socket
from urllib.parse import parse_qs, unquote_plus, urlsplit

from fastapi import FastAPI, Header, HTTPException
from playwright.async_api import async_playwright
from pydantic import BaseModel, Field

app = FastAPI(openapi_url=None)
slots = asyncio.Semaphore(2)
blocked = re.compile(r"checkout|payment|completeorder|placeorder|login|register|logout|unsubscribe|aff\.php", re.I)
requires_login = re.compile(r"login required|sign in to|must (?:login|log in)|请先登录|登录后使用", re.I)


@app.get("/healthz")
async def healthz():
    return {"ok": True}


class Task(BaseModel):
    url: str
    hosts: list[str] = Field(min_length=1, max_length=16)
    selector: str = Field(default="", max_length=300)
    coupon: str = Field(default="", max_length=80)


async def public_rules(hosts):
    rules = []
    for host in hosts:
        if not re.fullmatch(r"[a-z0-9.-]+", host):
            raise ValueError("invalid host")
        try:
            records = await asyncio.get_running_loop().getaddrinfo(host, 443, family=socket.AF_INET)
        except socket.gaierror:
            continue
        ips = [r[4][0] for r in records]
        if ips and all(ipaddress.ip_address(ip).is_global for ip in ips):
            rules.append(f"MAP {host} {ips[0]}")
    return ",".join([*rules, "MAP * ~NOTFOUND"])


async def visit(task):
    rules = await public_rules(task.hosts)
    async with async_playwright() as pw:
        browser = await pw.chromium.launch(args=["--no-proxy-server", "--disable-quic", "--disable-background-networking",
                                                 f"--host-resolver-rules={rules}"])
        try:
            context = await browser.new_context(service_workers="block", user_agent=(
                "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
                "(KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"))
            page = await context.new_page()
            page.set_default_timeout(6000)
            applying = False
            before = ""

            async def restrict(route):
                nonlocal applying
                request = route.request
                u = urlsplit(request.url)
                permitted = (u.scheme == "https" and u.hostname in task.hosts and u.port in (443, None)
                             and not blocked.search(unquote_plus(request.url)) and request.resource_type not in ("media", "font"))
                if request.method != "GET":
                    fields = parse_qs(request.post_data or "", keep_blank_values=True)
                    permitted = (permitted and applying and request.method == "POST"
                                 and u.hostname == urlsplit(task.url).hostname and u.path.endswith("/cart.php")
                                 and u.query in ("", "a=view", "a=applypromo")
                                 and fields.keys() <= {"token", "promocode", "coupon", "applypromo", "apply"}
                                 and (fields.get("promocode") or fields.get("coupon")) == [task.coupon])
                    if permitted:
                        applying = False
                if not task.coupon and ("cart.php" in u.path or "action=" in u.query):
                    permitted = False
                if permitted:
                    await route.continue_()
                else:
                    await route.abort()

            await context.route("**/*", restrict)
            await context.route_web_socket("**/*", lambda ws: ws.close())
            response = await page.goto(task.url, wait_until="domcontentloaded", timeout=15000)
            if not response or not response.ok:
                raise ValueError("unavailable")
            await page.wait_for_load_state("load")
            if task.coupon:
                before = (await page.locator("body").inner_text())[:4000]
                if requires_login.search(before) or await page.locator('input[type="password"]:visible').count():
                    raise ValueError("login required")
                code = page.locator('input[name="promocode"],input[name="coupon"]').first
                await code.fill(task.coupon)
                form = code.locator("xpath=ancestor::form[1]")
                apply = form.get_by_role("button", name=re.compile(r"apply|validate code|redeem|应用|使用优惠", re.I))
                async with page.expect_response(lambda r: r.request.method == "POST" and "cart.php" in r.url):
                    applying = True
                    await apply.first.click()
                await page.wait_for_load_state("load")
            elif task.selector:
                # Only selectors from operator-maintained source profiles.
                await page.locator(task.selector).first.click()
            await page.wait_for_timeout(750)
            root = page.locator("main, article, #products").first
            if not await root.count():
                root = page.locator("body")
            text = (await root.inner_text())[:16000]
            if task.coupon:
                if applying or requires_login.search(text):
                    raise ValueError("unconfirmed")
                return {"url": task.url, "text": text, "before_coupon": before, "links": []}
            links = await root.locator("a[href]").evaluate_all(
                "nodes => nodes.map(n=>n.href).filter(h=>h.startsWith('https://')).slice(0,100)")
            images = await root.locator("img").evaluate_all(
                "nodes => nodes.filter(n=>n.width>=150 && n.height>=80).map(n=>n.currentSrc)"
                ".filter(h=>h.startsWith('https://')).slice(0,3)")
            return {"url": page.url, "text": text, "links": links, "images": images}
        finally:
            await browser.close()


@app.post("/internal/deals/render")
async def render(task: Task, authorization: str = Header("")):
    token = os.getenv("DEALS_INTERNAL_TOKEN")
    if not token or not hmac.compare_digest(authorization, "Bearer " + token):
        raise HTTPException(401)
    try:
        async with slots:
            return await asyncio.wait_for(visit(task), 40)
    except Exception:
        raise HTTPException(502, "Cannot verify this public view") from None

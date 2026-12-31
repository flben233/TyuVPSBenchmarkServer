"""One persistent Deals queue with independent async workers in a single process."""

import asyncio
import hashlib
import json
import logging
import os
import sqlite3
import time
from contextlib import asynccontextmanager
from datetime import datetime, timezone
from pathlib import Path

from fastapi import APIRouter, Depends, HTTPException, Request

from .router import require_internal_access
from .schemas import Batch, BatchResult, Decision

log = logging.getLogger("uvicorn.error")
router = APIRouter(prefix="/internal/deals/tasks", dependencies=[Depends(require_internal_access)],
                   include_in_schema=False)
ACTIVE = {"queued", "running", "cancelling"}
PAGE_TOOLS = {"fetch", "browser_navigate"}
BROWSER_ACTION_BUDGET = 48
CATALOG_BUDGET = 48
FETCH_BLOCKED_TTL = 12 * 3600
# 可直接降级到浏览器的 fetch 拦截不计入熔断硬失败。
SOFT_TOOL_ERRORS = {"robots_disallowed", "http_401", "http_403", "http_409", "fetch_short_circuit"}


def now():
    return datetime.now(timezone.utc).isoformat()


class Run:
    """Journal only real operations and sanitized counters, never prompts or MCP bodies."""

    def __init__(self, queue, task_id):
        self.queue, self.id = queue, task_id
        self.checkpoint = queue.path / f"{task_id}.db"
        row = queue.db.execute(
            "SELECT usage, COALESCE(json_array_length(payload, '$.items'), 1) FROM jobs WHERE id=?",
            (task_id,),
        ).fetchone()
        self.usage = json.loads(row[0])
        self.item_count = max(1, int(row[1] or 1))
        self.documents = {}
        self.last_evidence = 0
        self.page_calls = self.tool_failures = self.total_failures = 0
        self.catalog_calls = 0
        self.catalog_progress = 0
        # Recovery uses the same counters as live execution, including denied calls.
        for (entry,) in queue.db.execute("SELECT event FROM events WHERE id=? ORDER BY seq", (task_id,)):
            self._count(**json.loads(entry))
        for key, body, calls in queue.db.execute(
                "SELECT key,body,calls FROM snapshots WHERE id=? ORDER BY rowid", (task_id,)):
            self.documents[key] = json.loads(body)
            self.last_evidence = calls

    @property
    def finish_only(self):
        """Reserve the next model turn for BatchResult when tools stop making progress."""
        return (self.tool_failures >= 3 or self.total_failures >= max(6, 2 * self.item_count) or
                self.usage["model_calls"] - max(self.last_evidence, self.catalog_progress) >= 6)

    def _count(self, step, tool="", error="", catalog_progress=0, **_):
        if step == "tool_failed":
            if error not in SOFT_TOOL_ERRORS:
                self.tool_failures += 1
                self.total_failures += 1
        elif step == "tool_finished":
            self.tool_failures = 0
            self.catalog_progress = max(self.catalog_progress, catalog_progress)
        elif step == "tool_started" and tool in PAGE_TOOLS:
            self.page_calls += 1
        elif step == "tool_started" and tool in ("search_campaigns", "get_campaign"):
            self.catalog_calls += 1

    def catalog_read(self, tool, page):
        """Persist just the IDs actually returned by MCP, never its text or checkout links."""
        refs = [[c["campaign_id"], c["revision"], [o["offer_id"] for o in c["options"]]]
                for c in page["campaigns"]]
        latest = page["latest"] if tool == "search_campaigns" else None
        with self.queue.db as db:
            # New pages of a large campaign are progress, repeated reads are not.
            encoded = json.dumps(refs)
            if db.execute("SELECT 1 FROM catalog_reads WHERE id=? AND domain=? AND latest IS ? AND refs=?",
                          (self.id, page["domain"], latest, encoded)).fetchone():
                return 0
            db.execute("INSERT INTO catalog_reads VALUES (?,?,?,?)",
                       (self.id, page["domain"], latest, encoded))
            return self.usage["model_calls"]

    def bind_catalog(self, decisions):
        """Attach journaled versions after inference; invented IDs cannot become inserts."""
        domains, revisions, options = {}, {}, set()
        for domain, latest, refs in self.queue.db.execute(
                "SELECT domain,latest,refs FROM catalog_reads WHERE id=? ORDER BY rowid", (self.id,)):
            if latest is not None:
                domains.setdefault(domain, latest)
            for cid, version, ids in json.loads(refs):
                revisions.setdefault(cid, version)
                options.update((cid, oid) for oid in ids)
        for decision in decisions:
            if decision["status"] != "accepted":
                continue
            for offer in decision["offers"]:
                cid, oid = offer["campaign_id"], offer["offer_id"]
                if (not domains or (cid and cid not in revisions) or (oid and (cid, oid) not in options)
                        or (offer["unchanged"] and not oid)):
                    decision["status"] = "retry"
                    break
                if cid:
                    offer["campaign_revision"] = revisions[cid]
        return domains

    def event(self, step, **fields):
        self._count(step, **fields)
        at = now()
        entry = {"at": at, "step": step, **fields}
        db = self.queue.db
        with db:
            db.execute("INSERT INTO events(id,event) VALUES (?,?)", (self.id, json.dumps(entry)))
            db.execute("UPDATE jobs SET progress=?,usage=? WHERE id=?",
                       (at, json.dumps(self.usage), self.id))
        log.info("deals task=%s step=%s", self.id, step)

    def snapshot(self, key, document):
        # Bound evidence separately from model context; the Go reader caps results at 32 MiB.
        if document.get("images") and sum(bool(d.get("images")) for d in self.documents.values()) >= 4:
            raise ValueError("screenshot budget")
        # Preserve every observation for provenance, but identical reads are not progress.
        duplicate = any(all(d.get(k) == document.get(k) for k in ("url", "text", "images", "option_id", "phase"))
                        for d in self.documents.values())
        progress = self.last_evidence if duplicate else self.usage["model_calls"]
        with self.queue.db as db:
            db.execute("INSERT INTO snapshots VALUES (?,?,?,?)",
                       (self.id, key, json.dumps(document, ensure_ascii=False), progress))
        self.last_evidence = progress
        self.documents[key] = document

    def charge(self, input_tokens, output_tokens, ms=0):
        self.usage["input_tokens"] += input_tokens
        self.usage["output_tokens"] += output_tokens
        with self.queue.db as db:
            db.execute("INSERT INTO daily VALUES (?,?) ON CONFLICT(day) DO UPDATE SET tokens=tokens+excluded.tokens",
                       (now()[:10], input_tokens + output_tokens))
        self.event("model_finished", input_tokens=input_tokens, output_tokens=output_tokens, ms=ms)

    def check_budget(self):
        """Zero disables the corresponding limit, never the usage journal."""
        per_task = int(os.getenv("DEALS_AGENT_TOKENS") or 0)
        if per_task > 0 and self.usage["input_tokens"] + self.usage["output_tokens"] >= per_task:
            raise BudgetExceeded
        limit = int(os.getenv("DEALS_DAILY_TOKENS") or 0)
        if limit <= 0:
            return
        used = self.queue.db.execute("SELECT tokens FROM daily WHERE day=?", (now()[:10],)).fetchone()
        if used and used[0] >= limit:
            raise BudgetExceeded


class BudgetExceeded(Exception):
    pass


def error_category(exc):
    """Return a safe category, never upstream messages, request arguments or headers."""
    status = getattr(exc, "status_code", None)
    code = getattr(exc, "code", None)
    if status == 429:
        return "model_rate_limit:429"
    if status in (408, 504) or type(exc).__name__ in ("APITimeoutError", "ReadTimeout", "ConnectTimeout"):
        return "model_timeout"
    if status in (401, 403):
        return f"model_auth:{status}"
    if status in (400, 413, 422):
        # Only stable SDK codes may appear in the administrator timeline.
        if code in ("context_length_exceeded", "invalid_parameter", "unsupported_parameter", "unsupported_value"):
            return f"model_invalid:{code}"
        return f"model_invalid:{status}"
    if isinstance(status, int):
        return f"model_http:{status}"
    return type(exc).__name__


class Queue:
    def __init__(self, path, execute):
        self.path, self.execute = path, execute
        path.mkdir(parents=True, exist_ok=True)
        self.db = sqlite3.connect(path / "queue.db")
        self.db.row_factory = sqlite3.Row
        self.db.executescript("""
            PRAGMA journal_mode=WAL;
            CREATE TABLE IF NOT EXISTS jobs(
                id TEXT PRIMARY KEY, digest TEXT, payload TEXT, state TEXT, created TEXT,
                started TEXT, heartbeat TEXT, progress TEXT, usage TEXT,
                result TEXT, error TEXT DEFAULT '', acknowledged TEXT);
            CREATE TABLE IF NOT EXISTS snapshots(id TEXT, key TEXT, body TEXT, calls INTEGER, PRIMARY KEY(id,key));
            CREATE TABLE IF NOT EXISTS catalog_reads(id TEXT, domain TEXT, latest INTEGER, refs TEXT);
            CREATE INDEX IF NOT EXISTS catalog_task ON catalog_reads(id);
            CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT,event TEXT);
            CREATE INDEX IF NOT EXISTS event_cursor ON events(id,seq);
            CREATE TABLE IF NOT EXISTS daily(day TEXT PRIMARY KEY,tokens INTEGER);
            CREATE INDEX IF NOT EXISTS queue_lane ON jobs((json_extract(payload,'$.type')='review'),created)
                WHERE state='queued';
            UPDATE jobs SET state='queued' WHERE state='running';
            UPDATE jobs SET state='cancelled' WHERE state='cancelling';
        """)
        # Convert old inline journals once, preserving traversal order across a restart.
        if any(r["name"] == "documents" for r in self.db.execute("PRAGMA table_info(jobs)")):
            with self.db:
                self.db.execute("""INSERT INTO snapshots SELECT j.id,d.key,d.value,json_extract(j.usage,'$.model_calls')
                                   FROM jobs j,json_each(j.documents) d ORDER BY j.rowid,d.id""")
                self.db.execute("ALTER TABLE jobs DROP COLUMN documents")
        self.wake = asyncio.Event()
        # The hosted Playwright server shares one profile across MCP sessions.
        self.browser_lock = asyncio.Lock()
        self.current = {}
        self.prefer_review = False
        # 运行时动态记录近期被 robots/4xx 拒绝 fetch 的域名，到期自动重探。
        self.fetch_blocked = {}

    def is_fetch_blocked(self, host):
        """Return the cached fetch block reason for host if still within TTL."""
        entry = self.fetch_blocked.get(host)
        if not entry:
            return ""
        expires_at, reason = entry
        if time.monotonic() >= expires_at:
            self.fetch_blocked.pop(host, None)
            return ""
        return reason

    def mark_fetch_blocked(self, host, reason):
        """Cache a host-level fetch block for FETCH_BLOCKED_TTL seconds."""
        if host:
            self.fetch_blocked[host] = (time.monotonic() + FETCH_BLOCKED_TTL, reason)

    def row(self, task_id, columns="*"):
        """Read only the requested internal columns; large payloads are needed solely for execution."""
        row = self.db.execute(f"SELECT {columns} FROM jobs WHERE id=?", (task_id,)).fetchone()
        if not row:
            raise HTTPException(404, "unknown task")
        return row

    def submit(self, batch):
        if len(set(i.id for i in batch.items)) != len(batch.items):
            raise HTTPException(422, "duplicate item")
        # Preserve idempotency for tasks submitted before reasoning overrides existed.
        data = batch.model_dump(mode="json")
        if not batch.reasoning_effort:
            data.pop("reasoning_effort")
        if not batch.affiliates:
            data.pop("affiliates")
        if not batch.cart:
            data.pop("cart")
        payload = json.dumps(data, sort_keys=True, ensure_ascii=False)
        digest = hashlib.sha256(payload.encode()).hexdigest()
        old = self.db.execute("SELECT digest FROM jobs WHERE id=?", (batch.task_id,)).fetchone()
        if old:
            if old[0] != digest:
                # Before snapshot IDs, every input document had an empty before_coupon field.
                for item in data["items"]:
                    if item["document"] is not None:
                        item["document"]["before_coupon"] = ""
                legacy = json.dumps(data, sort_keys=True, ensure_ascii=False)
                if old[0] != hashlib.sha256(legacy.encode()).hexdigest():
                    raise HTTPException(409, "different task input")
            return
        if self.db.execute("SELECT count(*) FROM jobs WHERE state='queued'").fetchone()[0] >= 64:
            raise HTTPException(429, "queue full")
        usage = dict(model_calls=0, fetch_calls=0, browser_calls=0, input_tokens=0, output_tokens=0)
        with self.db:
            self.db.execute("INSERT INTO jobs(id,digest,payload,state,created,usage) VALUES (?,?,?,'queued',?,?)",
                            (batch.task_id, digest, payload, now(), json.dumps(usage)))
        Run(self, batch.task_id).event("queued")
        self.wake.set()

    def status(self, task_id, after=0):
        data = dict(self.row(task_id, "id,state,created,started,heartbeat,progress,error,usage"))
        data["usage"] = json.loads(data["usage"])
        events = [dict(seq=r[0], **json.loads(r[1])) for r in self.db.execute(
            "SELECT seq,event FROM events WHERE id=? AND seq>? ORDER BY seq LIMIT 128", (task_id, after))]
        return data | {"events": events}

    def cancel(self, task_id):
        state = self.row(task_id, "state")["state"]
        if state not in ("running", "queued"):
            return
        target = "cancelled" if state == "queued" else "cancelling"
        with self.db:
            self.db.execute("UPDATE jobs SET state=? WHERE id=?", (target, task_id))
        Run(self, task_id).event(target)
        if task_id in self.current:
            self.current[task_id].cancel()

    def ack(self, task_id):
        if self.row(task_id, "state")["state"] in ACTIVE:
            raise HTTPException(409, "task still running")
        with self.db:
            self.db.execute("""UPDATE jobs SET acknowledged=coalesce(acknowledged,?),payload=NULL,
                            result=NULL WHERE id=?""", (now(), task_id))
            self.db.execute("DELETE FROM snapshots WHERE id=?", (task_id,))
            self.db.execute("DELETE FROM catalog_reads WHERE id=?", (task_id,))
        for suffix in (".db", ".db-wal", ".db-shm"):
            (self.path / (task_id + suffix)).unlink(missing_ok=True)

    async def worker(self):
        """Alternate publication and review when both lanes have work, FIFO within each."""
        while True:
            # Selection and the queued -> running transition have no intervening await.
            for review in (self.prefer_review, not self.prefer_review):
                row = self.db.execute("""SELECT * FROM jobs WHERE state='queued'
                    AND (json_extract(payload,'$.type')='review')=? ORDER BY created,rowid LIMIT 1""",
                    (review,)).fetchone()
                if row:
                    self.prefer_review = not review
                    break
            if not row:
                self.wake.clear()
                with self.db:
                    self.db.execute("DELETE FROM jobs WHERE julianday('now')-julianday(acknowledged)>7")
                    self.db.execute("DELETE FROM events WHERE id NOT IN (SELECT id FROM jobs)")
                await self.wake.wait()
                continue
            await self.process(row)

    async def process(self, row):
        task_id = row["id"]
        started = row["started"] or now()
        with self.db:
            # A cancelled or already claimed row may never start a graph.
            if not self.db.execute("""UPDATE jobs SET started=?,heartbeat=?,state='running'
                                      WHERE id=? AND state='queued'""", (started, now(), task_id)).rowcount:
                return
        run = Run(self, task_id)
        run.event("resumed" if row["started"] else "started")
        error, result = "", None
        try:
            try:
                batch = Batch.model_validate_json(row["payload"])
                if batch.task_id != task_id:
                    raise ValueError
            except ValueError:
                with self.db:
                    self.db.execute("UPDATE jobs SET state='failed',error='invalid task' WHERE id=?", (task_id,))
                run.event("failed", error="invalid task")
                return
            elapsed = (datetime.now(timezone.utc) - datetime.fromisoformat(started)).total_seconds()
            # Queue age does not consume the execution budget. Restarts retain the original start.
            remaining = int(os.getenv("DEALS_AGENT_TIMEOUT") or 600) - elapsed
            if remaining <= 0:
                raise TimeoutError
            run.check_budget()
            async with asyncio.timeout(remaining):
                task = self.current[task_id] = asyncio.create_task(self.execute(batch, run))
                while not task.done():
                    await asyncio.wait([task], timeout=10)
                    with self.db:
                        self.db.execute("UPDATE jobs SET heartbeat=? WHERE id=?", (now(), task_id))
                output: BatchResult = task.result()
            decisions = []
            for item in batch.items:
                matches = [d for d in output.results if d.item_id == item.id]
                decision = matches[0] if len(matches) == 1 else Decision(item_id=item.id, status="retry")
                if decision.status == "accepted" and not (
                    decision.review if batch.type == "review" else decision.offers
                ):
                    decision.status = "retry"
                decisions.append(decision.model_dump(mode="json"))
            payload = {"results": decisions}
            if batch.uses_catalog and os.getenv("DEALS_INTERNAL_TOKEN", "").strip():
                payload["catalog"] = run.bind_catalog(decisions)
            state = "partial" if any(d["status"] in ("failed", "retry") for d in decisions) else "succeeded"
            result = json.dumps(payload, ensure_ascii=False)
        except asyncio.CancelledError:
            if asyncio.current_task().cancelling():
                raise  # shutdown: preserve running state and graph checkpoint
            state, error = "failed", "execution_interrupted"
        except TimeoutError:
            state, error = "timed_out", "deadline"
        except Exception as exc:
            state, error = "failed", error_category(exc)
        finally:
            task = self.current.pop(task_id, None)
            if task and not task.done():
                task.cancel()
                await asyncio.gather(task, return_exceptions=True)
        if self.row(task_id, "state")["state"] == "cancelling":
            state, result, error = "cancelled", None, ""
        with self.db:
            self.db.execute("UPDATE jobs SET state=?,result=?,error=? WHERE id=?", (state, result, error, task_id))
        run.event(state, error=error)


@asynccontextmanager
async def lifespan(app):
    if not os.getenv("DEALS_INTERNAL_TOKEN", "").strip():
        yield
        return
    from .agent import execute

    queue = Queue(Path(os.getenv("DEALS_TASK_DIR", "data/deals")), execute)
    app.state.deals = queue
    concurrency = max(1, int(os.getenv("DEALS_AGENT_CONCURRENCY") or 2))
    try:
        # One SQLite owner, independent task IDs, checkpoints and MCP sessions.
        async with asyncio.TaskGroup() as group:
            workers = [group.create_task(queue.worker()) for _ in range(concurrency)]
            try:
                yield
            finally:
                for worker in workers:
                    worker.cancel()
    finally:
        queue.db.close()


@router.post("", status_code=202)
async def submit(request: Request, batch: Batch):
    request.app.state.deals.submit(batch)
    return {"task_id": batch.task_id}


@router.get("/mcp-health")
async def mcp_health():
    from .mcp_tools import health
    return await health()


@router.get("/{task_id}")
async def status(request: Request, task_id: str, after_seq: int = 0):
    return request.app.state.deals.status(task_id, after_seq)


@router.get("/{task_id}/result")
async def result(request: Request, task_id: str):
    queue = request.app.state.deals
    row = queue.row(task_id, "result")
    if not row["result"]:
        raise HTTPException(409, "no result available")
    data = json.loads(row["result"])
    if "documents" not in data:
        data["documents"] = [json.loads(body) for (body,) in queue.db.execute(
            "SELECT body FROM snapshots WHERE id=? ORDER BY rowid", (task_id,))]
    return data


@router.post("/{task_id}/cancel")
async def cancel(request: Request, task_id: str):
    request.app.state.deals.cancel(task_id)
    return {}


@router.post("/{task_id}/ack")
async def ack(request: Request, task_id: str):
    request.app.state.deals.ack(task_id)
    return {}

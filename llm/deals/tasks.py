"""Single-process persistent Deals queue. Only the worker owns graph execution."""

import asyncio
import hashlib
import json
import logging
import os
import sqlite3
from contextlib import asynccontextmanager, suppress
from datetime import datetime, timezone
from pathlib import Path

from fastapi import APIRouter, Depends, HTTPException, Request

from .router import require_internal_access
from .schemas import Batch, BatchResult, Decision

log = logging.getLogger("uvicorn.error")
router = APIRouter(prefix="/internal/deals/tasks", dependencies=[Depends(require_internal_access)],
                   include_in_schema=False)
ACTIVE = {"queued", "running", "cancelling"}


def now():
    return datetime.now(timezone.utc).isoformat()


class Run:
    """Journal only real operations and sanitized counters, never prompts or MCP bodies."""

    def __init__(self, queue, task_id):
        self.queue, self.id = queue, task_id
        self.checkpoint = queue.path / f"{task_id}.db"
        row = queue.db.execute("SELECT usage,documents FROM jobs WHERE id=?", (task_id,)).fetchone()
        self.usage = json.loads(row["usage"])
        self.documents = json.loads(row["documents"])
        # Resume the navigation budget even when the previous request failed before a snapshot.
        self.page_calls = queue.db.execute("""
            SELECT count(*) FROM events WHERE id=? AND json_extract(event,'$.step')='tool_started'
              AND json_extract(event,'$.tool') IN ('fetch','browser_navigate','browser_tabs','browser_navigate_back')
        """, (task_id,)).fetchone()[0]
        # Model/heartbeat events between retries do not constitute a successful tool call.
        self.tool_failures = 0
        for (step,) in queue.db.execute("""
            SELECT json_extract(event,'$.step') AS step FROM events
            WHERE id=? AND step IN ('tool_finished','tool_failed') ORDER BY seq DESC LIMIT 3
        """, (task_id,)):
            if step == "tool_finished":
                break
            self.tool_failures += 1

    def event(self, step, **fields):
        if step == "tool_failed":
            self.tool_failures += 1
        elif step == "tool_finished":
            self.tool_failures = 0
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
        self.documents[key] = document
        with self.queue.db as db:
            db.execute("UPDATE jobs SET documents=? WHERE id=?", (json.dumps(self.documents), self.id))

    def claim_cart(self, option_id, action):
        # Claim before sending a non-idempotent action, even if the response is lost.
        with self.queue.db as db:
            return db.execute("INSERT OR IGNORE INTO cart_actions VALUES (?,?,?)",
                              (self.id, option_id, action)).rowcount == 1

    def charge(self, input_tokens, output_tokens, ms=0):
        self.usage["input_tokens"] += input_tokens
        self.usage["output_tokens"] += output_tokens
        with self.queue.db as db:
            db.execute("INSERT INTO daily VALUES (?,?) ON CONFLICT(day) DO UPDATE SET tokens=tokens+excluded.tokens",
                       (now()[:10], input_tokens + output_tokens))
        self.event("model_finished", input_tokens=input_tokens, output_tokens=output_tokens, ms=ms)

    def check_budget(self):
        limit = int(os.getenv("DEALS_DAILY_TOKENS") or 0)
        used = self.queue.db.execute("SELECT tokens FROM daily WHERE day=?", (now()[:10],)).fetchone()
        if (limit > 0 and used and used[0] >= limit) or (
            self.usage["input_tokens"] + self.usage["output_tokens"] >= int(os.getenv("DEALS_AGENT_TOKENS") or 120000)
        ):
            raise BudgetExceeded


class BudgetExceeded(Exception):
    pass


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
                documents TEXT DEFAULT '{}', result TEXT, error TEXT DEFAULT '', acknowledged TEXT);
            CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT,event TEXT);
            CREATE INDEX IF NOT EXISTS event_cursor ON events(id,seq);
            CREATE TABLE IF NOT EXISTS daily(day TEXT PRIMARY KEY,tokens INTEGER);
            CREATE TABLE IF NOT EXISTS cart_actions(id TEXT, option_id INTEGER, action TEXT,
                PRIMARY KEY(id,option_id,action));
            UPDATE jobs SET state='queued' WHERE state='running';
            UPDATE jobs SET state='cancelled' WHERE state='cancelling';
        """)
        # The old one-shot claim covers the whole attempt, including navigating to the product.
        if self.db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='carts'").fetchone():
            with self.db:
                self.db.execute("INSERT OR IGNORE INTO cart_actions SELECT id,option_id,'open' FROM carts")
                self.db.execute("DROP TABLE carts")
        self.wake = asyncio.Event()
        self.current = None

    def row(self, task_id):
        row = self.db.execute("SELECT * FROM jobs WHERE id=?", (task_id,)).fetchone()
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
        row = self.db.execute("""SELECT id,state,created,started,heartbeat,progress,error,usage
                                 FROM jobs WHERE id=?""", (task_id,)).fetchone()
        if not row:
            raise HTTPException(404, "unknown task")
        events = [dict(seq=r[0], **json.loads(r[1])) for r in self.db.execute(
            "SELECT seq,event FROM events WHERE id=? AND seq>? ORDER BY seq LIMIT 128", (task_id, after))]
        return {k: row[k] for k in ("id", "state", "created", "started", "heartbeat", "progress", "error")} | {
            "usage": json.loads(row["usage"]), "events": events}

    def cancel(self, task_id):
        state = self.row(task_id)["state"]
        if state not in ("running", "queued"):
            return
        target = "cancelled" if state == "queued" else "cancelling"
        with self.db:
            self.db.execute("UPDATE jobs SET state=? WHERE id=?", (target, task_id))
        Run(self, task_id).event(target)
        if state == "running":
            self.current.cancel()

    def ack(self, task_id):
        if self.row(task_id)["state"] in ACTIVE:
            raise HTTPException(409, "task still running")
        with self.db:
            self.db.execute("""UPDATE jobs SET acknowledged=coalesce(acknowledged,?),payload=NULL,
                            documents='{}',result=NULL WHERE id=?""", (now(), task_id))
            self.db.execute("DELETE FROM cart_actions WHERE id=?", (task_id,))
        for suffix in (".db", ".db-wal", ".db-shm"):
            (self.path / (task_id + suffix)).unlink(missing_ok=True)

    async def worker(self):
        while True:
            row = self.db.execute("SELECT * FROM jobs WHERE state='queued' ORDER BY created LIMIT 1").fetchone()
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
        run = Run(self, task_id)
        started = row["started"] or now()
        with self.db:
            self.db.execute("UPDATE jobs SET started=?,heartbeat=?,state='running' WHERE id=?",
                            (started, now(), task_id))
        run.event("resumed" if row["started"] else "started")
        error, result = "", None
        try:
            batch = Batch.model_validate_json(row["payload"])
            elapsed = (datetime.now(timezone.utc) - datetime.fromisoformat(started)).total_seconds()
            if (datetime.fromisoformat(started) - datetime.fromisoformat(row["created"])).total_seconds() > 1800:
                raise TimeoutError
            run.check_budget()
            async with asyncio.timeout(int(os.getenv("DEALS_AGENT_TIMEOUT") or 600) - elapsed):
                self.current = asyncio.create_task(self.execute(batch, run))
                while not self.current.done():
                    await asyncio.wait([self.current], timeout=10)
                    with self.db:
                        self.db.execute("UPDATE jobs SET heartbeat=? WHERE id=?", (now(), task_id))
                output: BatchResult = self.current.result()
            decisions = []
            for item in batch.items:
                matches = [d for d in output.results if d.item_id == item.id]
                decision = matches[0] if len(matches) == 1 else Decision(item_id=item.id, status="retry")
                if decision.status == "accepted" and not (
                    decision.review if batch.type == "review" else decision.offers
                ):
                    decision.status = "retry"
                decisions.append(decision.model_dump(mode="json"))
            state = "partial" if any(d["status"] in ("failed", "retry") for d in decisions) else "succeeded"
            result = json.dumps({"results": decisions, "documents": list(run.documents.values())}, ensure_ascii=False)
        except asyncio.CancelledError:
            if asyncio.current_task().cancelling():
                raise  # shutdown: preserve running state and graph checkpoint
            if self.row(task_id)["state"] == "cancelling":
                state = "cancelled"
            else:
                state, error = "failed", "execution_interrupted"
        except TimeoutError:
            state, error = "timed_out", "deadline"
        except Exception as exc:
            state, error = "failed", type(exc).__name__
        finally:
            if self.current and not self.current.done():
                self.current.cancel()
                await asyncio.gather(self.current, return_exceptions=True)
            self.current = None
        if self.row(task_id)["state"] == "cancelling":
            state, result = "cancelled", None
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
    worker = asyncio.create_task(queue.worker())
    try:
        yield
    finally:
        worker.cancel()
        with suppress(asyncio.CancelledError):
            await worker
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
    row = request.app.state.deals.row(task_id)
    if not row["result"]:
        raise HTTPException(409, "no result available")
    return json.loads(row["result"])


@router.post("/{task_id}/cancel")
async def cancel(request: Request, task_id: str):
    request.app.state.deals.cancel(task_id)
    return {}


@router.post("/{task_id}/ack")
async def ack(request: Request, task_id: str):
    request.app.state.deals.ack(task_id)
    return {}

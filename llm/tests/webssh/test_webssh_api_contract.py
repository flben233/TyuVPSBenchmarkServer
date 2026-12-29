import asyncio
import json
import threading

import httpx
import pytest
from langchain_core.tools import StructuredTool
from openai import OpenAI

import main
from webssh import free_api_pool
from webssh import router as webssh_routes


def completion_delta(**delta):
    chunk = {
        "id": "chunk-test",
        "object": "chat.completion.chunk",
        "created": 1,
        "model": "test-model",
        "choices": [{"index": 0, "delta": delta, "finish_reason": None}],
    }
    return f"data: {json.dumps(chunk)}\n\n".encode()


def test_relative_api_pool_config_resolves_to_application_root(monkeypatch, tmp_path):
    (tmp_path / "apis.json").write_text(
        json.dumps([{"apiBase": "https://model.test/v1", "apiKey": "test-only", "model": "test-model"}]),
        encoding="utf-8",
    )
    monkeypatch.setattr(free_api_pool, "__file__", str(tmp_path / "webssh" / "free_api_pool.py"))
    monkeypatch.setenv("APIS_CONFIG_PATH", "apis.json")
    assert free_api_pool.FreeAPIPool().has_endpoints


class ModelStream(httpx.SyncByteStream):
    def __init__(self, chunks):
        self.chunks = chunks

    def __iter__(self):
        yield from self.chunks
        yield b"data: [DONE]\n\n"


@pytest.fixture
def model_api(monkeypatch, tmp_path):
    turns = []
    tool_calls = []
    model_clients = []

    def command_executor(command: str) -> str:
        tool_calls.append(command)
        return "tool output"

    async def load_tools(_url):
        return [StructuredTool.from_function(
            command_executor,
            description="Return a canned response for a terminal command.",
            args_schema={
                "type": "object",
                "properties": {"command": {"type": "string"}},
                "required": ["command"],
            },
        )]

    def respond(request):
        assert request.url.path == "/v1/chat/completions"
        assert json.loads(request.content)["stream"] is True
        return httpx.Response(
            200, headers={"Content-Type": "text/event-stream"},
            stream=ModelStream(turns.pop(0)),
        )

    def make_client(**kwargs):
        client = OpenAI(**kwargs, http_client=httpx.Client(transport=httpx.MockTransport(respond)))
        model_clients.append(client)
        return client

    monkeypatch.setenv("MCP_SERVER_URL", "http://mcp.test")
    monkeypatch.setenv("APIS_CONFIG_PATH", str(tmp_path / "empty.json"))
    monkeypatch.setattr(webssh_routes, "settings", None)
    monkeypatch.setattr(webssh_routes, "pool", None)
    monkeypatch.setattr(webssh_routes, "conversation_runtimes", {})
    monkeypatch.setattr(webssh_routes, "ssh_session_to_conversation_ids", {})
    monkeypatch.setattr(webssh_routes, "load_mcp_tools", load_tools)
    monkeypatch.setattr(webssh_routes, "OpenAI", make_client)
    yield turns, tool_calls
    for client in model_clients:
        client.close()


async def new_conversation(client):
    response = await client.post("/new", json={
        "sshSessionId": "terminal-test",
        "llmApi": {"apiBase": "https://model.test/v1", "apiKey": "test-only", "model": "test-model"},
    })
    assert response.status_code == 200, response.text
    assert response.json()["maxChatMessageChars"] > 0
    return response.json()["conversationId"]


def sse_events(response):
    assert response.status_code == 200, response.text
    assert response.headers["content-type"].startswith("text/event-stream")
    return [
        (event.removeprefix("event: "), json.loads(data.removeprefix("data: ")))
        for event, data in (frame.splitlines() for frame in response.text.strip().split("\n\n"))
    ]


@pytest.mark.anyio
async def test_chat_streams_reply_and_rejection_never_runs_tool(model_api):
    turns, tool_calls = model_api
    turns.extend([
        [completion_delta(content="你好")],
        [completion_delta(tool_calls=[{
            "index": 0, "id": "tool-1", "type": "function",
            "function": {"name": "command_executor", "arguments": '{"command":"needs_approval"}'},
        }])],
        [completion_delta(content="Request declined.")],
    ])
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://app.test") as client:
        conversation_id = await new_conversation(client)
        conversation = {"conversationId": conversation_id}
        reply = sse_events(await client.post("/chat", json={**conversation, "message": "Hello"}))
        assert [event for event, _ in reply] == ["message_start", "token", "message_end", "done"]
        assert reply[1][1]["payload"]["text"] == "你好"

        pending = sse_events(await client.post("/chat", json={**conversation, "message": "Try a tool"}))
        approval = next(data for event, data in pending if event == "awaiting_approval")
        assert approval["payload"]["args"]["command"] == "needs_approval"
        assert tool_calls == []

        rejected = sse_events(await client.post("/chat", json={**conversation, "approval_granted": False}))
        assert [event for event, _ in rejected] == ["message_start", "token", "message_end", "done"]
        assert rejected[1][1]["payload"]["text"] == "Request declined."
        assert tool_calls == []


@pytest.mark.anyio
async def test_stop_interrupts_generation_and_emits_stopped(model_api):
    turns, _ = model_api
    started = threading.Event()
    release = threading.Event()

    def paused_turn():
        started.set()
        if not release.wait(timeout=5):
            raise TimeoutError("test never released the model stream")
        yield completion_delta(content="Text after cancellation")

    turns.append(paused_turn())
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://app.test") as client:
        conversation_id = await new_conversation(client)
        conversation = {"conversationId": conversation_id}
        chat = asyncio.create_task(client.post("/chat", json={**conversation, "message": "Start"}))
        try:
            assert await asyncio.to_thread(started.wait, 5)
            stop = await client.post("/stop", json=conversation)
            assert stop.status_code == 200
            assert stop.json() == {"stopped": True}
        finally:
            release.set()
            response = await asyncio.wait_for(chat, timeout=5)
        assert [event for event, _ in sse_events(response)] == [
            "message_start", "message_end", "stopped", "done",
        ]

from unittest.mock import MagicMock

from webssh.graph import build_graph


class DummyChunk:
    def __init__(self, *, content=None, usage=None):
        delta = MagicMock()
        delta.reasoning_content = None
        delta.content = content
        delta.tool_calls = []
        choice = MagicMock()
        choice.delta = delta
        self.choices = [choice]
        self.usage = usage


def test_build_graph_requests_stream_usage_and_stores_last_usage():
    tool_client = MagicMock()
    usage = MagicMock()
    usage.model_dump.return_value = {
        "prompt_tokens": 10,
        "completion_tokens": 5,
        "total_tokens": 15,
    }
    tool_client.chat.completions.create.return_value = [
        DummyChunk(content="hello"),
        DummyChunk(usage=usage),
    ]

    graph = build_graph(openai_client=tool_client, model="demo-model", tools=[])
    result = graph.invoke({"messages": []})

    kwargs = tool_client.chat.completions.create.call_args.kwargs
    assert kwargs["stream"] is True
    assert kwargs["stream_options"] == {"include_usage": True}
    assert result["last_usage"] == {
        "prompt_tokens": 10,
        "completion_tokens": 5,
        "total_tokens": 15,
    }

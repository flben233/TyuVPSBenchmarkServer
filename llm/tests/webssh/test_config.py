import os
from unittest.mock import patch

from webssh.config import Settings
from webssh.model import NewConversationResponse


def test_settings_reads_context_compression_env_values():
    env = {
        "MCP_SERVER_URL": "http://mcp.test",
        "CONTEXT_TAIL_KEEP": "8",
        "COMPRESS_THRESHOLD_TOKENS": "7000",
        "MAX_CHAT_MESSAGE_CHARS": "5000",
    }
    with patch.dict(os.environ, env, clear=False):
        settings = Settings.from_env()

    assert settings.context_tail_keep == 8
    assert settings.compress_threshold_tokens == 7000
    assert settings.max_chat_message_chars == 5000


def test_new_conversation_response_includes_max_chat_message_chars_alias():
    response = NewConversationResponse(
        conversationId="conv-1",
        maxChatMessageChars=4096,
    )

    assert response.model_dump(by_alias=True) == {
        "conversationId": "conv-1",
        "maxChatMessageChars": 4096,
    }

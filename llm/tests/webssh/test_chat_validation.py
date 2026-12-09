from fastapi import HTTPException

from webssh.model import ChatMessage, ChatRequest
from webssh.router import _validate_chat_message_lengths


def test_validate_chat_message_lengths_rejects_long_current_message():
    request = ChatRequest(conversationId="conv-1", message="x" * 11)

    try:
        _validate_chat_message_lengths(request, 10)
    except HTTPException as exc:
        assert exc.status_code == 400
        assert exc.detail == "message too long: max 10 characters"
    else:
        raise AssertionError("expected HTTPException")


def test_validate_chat_message_lengths_rejects_long_history_message():
    request = ChatRequest(
        conversationId="conv-1",
        messages=[ChatMessage(role="user", content="x" * 11)],
    )

    try:
        _validate_chat_message_lengths(request, 10)
    except HTTPException as exc:
        assert exc.status_code == 400
        assert exc.detail == "message too long: max 10 characters"
    else:
        raise AssertionError("expected HTTPException")

import os
from dataclasses import dataclass, field
from urllib.parse import urlparse

from fastapi import HTTPException


@dataclass(frozen=True)
class ModelSettings:
    base_url: str
    model: str
    api_key: str = field(repr=False)
    stream: bool = False
    reasoning_effort: str = ""

    @classmethod
    def from_env(cls) -> "ModelSettings":
        base_url = os.getenv("DEALS_LLM_BASE_URL", "").strip()
        api_key = os.getenv("DEALS_LLM_API_KEY", "").strip()
        model = os.getenv("DEALS_LLM_MODEL", "").strip()
        try:
            url = urlparse(base_url)
            valid_url = url.scheme in ("http", "https") and bool(url.hostname) and not url.username
        except ValueError:
            valid_url = False
        if not api_key or not model or not valid_url:
            raise HTTPException(status_code=503, detail="Deals model is not configured")
        return cls(base_url=base_url, model=model, api_key=api_key, stream=os.getenv("DEALS_LLM_STREAM") == "1",
                   reasoning_effort=os.getenv("DEALS_LLM_REASONING_EFFORT", "").strip())

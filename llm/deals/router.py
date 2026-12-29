import hmac
import os
from typing import Annotated

from fastapi import APIRouter, Depends, Header, HTTPException


def require_internal_access(authorization: Annotated[str, Header()] = "") -> None:
    token = os.getenv("DEALS_INTERNAL_TOKEN", "").strip()
    if not token:
        raise HTTPException(status_code=503, detail="Deals is disabled")
    if not hmac.compare_digest(authorization.encode(), f"Bearer {token}".encode()):
        raise HTTPException(status_code=401, detail="Invalid internal credentials")


router = APIRouter(
    prefix="/internal/deals",
    dependencies=[Depends(require_internal_access)],
    include_in_schema=False,
)

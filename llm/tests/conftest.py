import sys
from pathlib import Path

import pytest


# Match the app directory used to import main:app when invoked from the repo root.
app_dir = str(Path(__file__).resolve().parents[1])
if app_dir not in sys.path:
    sys.path.insert(0, app_dir)


@pytest.fixture
def anyio_backend():
    return "asyncio"

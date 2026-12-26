"""Where the private data files are."""

import os
from pathlib import Path


def data_dir() -> Path:
    """Return NORTHSTAR_DATA_DIR, or ~/.agents/northstar when it is not set."""
    configured = os.environ.get("NORTHSTAR_DATA_DIR")
    if not configured:
        return Path.home() / ".agents" / "northstar"
    return caller_path(configured)


def caller_path(path: str | Path) -> Path:
    """Resolve a path from the caller's directory, because Bazel runs programs elsewhere."""
    return Path(os.environ.get("BUILD_WORKING_DIRECTORY", "."), Path(path).expanduser())

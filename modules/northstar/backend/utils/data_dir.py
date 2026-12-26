"""Where the private data files are."""

import os
from pathlib import Path


def data_dir() -> Path:
    """Return NORTHSTAR_DATA_DIR, or ~/.agents/northstar when it is not set."""
    configured = os.environ.get("NORTHSTAR_DATA_DIR")
    if not configured:
        return Path.home() / ".agents" / "northstar"
    # Bazel runs programs elsewhere; a relative path means the caller's directory.
    return Path(os.environ.get("BUILD_WORKING_DIRECTORY", "."), Path(configured).expanduser())

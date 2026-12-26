"""Assign stable UUIDs to holding marks created before mark CRUD existed."""

import json
from uuid import uuid4

from backend.utils.data_dir import data_dir
from backend.utils.data_files import locked, write_private


def main() -> None:
    path = data_dir() / "financialData.json"
    with locked(path.parent):
        payload = json.loads(path.read_text(encoding="utf-8"))
        for mark in payload["holdingMarks"]:
            mark.setdefault("id", str(uuid4()))
        write_private(path, json.dumps(payload, indent=2) + "\n")


if __name__ == "__main__":
    main()

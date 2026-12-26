"""Assign stable UUIDs to cashflow entries imported before CRUD existed."""

from __future__ import annotations

import json
from uuid import uuid4

from backend.utils.data_dir import data_dir


def main() -> None:
    path = data_dir() / "cashflowData.json"
    payload = json.loads(path.read_text(encoding="utf-8"))
    missing_ids = [entry for entry in payload["cashflowEntries"] if not entry.get("id")]
    for entry in missing_ids:
        entry["id"] = str(uuid4())
    if missing_ids:
        temporary = path.with_suffix(".tmp")
        temporary.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        temporary.replace(path)
    print(f"Assigned IDs to {len(missing_ids)} cashflow entries.")


if __name__ == "__main__":
    main()

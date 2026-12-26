"""One-time migration adding GBP to existing monetary records."""

from __future__ import annotations

import json
from pathlib import Path

from backend.utils.data_dir import data_dir


def backfill(path: Path, collection: str) -> int:
    document = json.loads(path.read_text(encoding="utf-8"))
    changed = 0
    for record in document[collection]:
        if "currency" not in record:
            record["currency"] = "GBP"
            changed += 1
    if changed:
        path.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")
    return changed


cashflows = backfill(data_dir() / "cashflowData.json", "cashflowEntries")
marks = backfill(data_dir() / "financialData.json", "holdingMarks")
print(f"Backfilled GBP on {cashflows} cashflow entries and {marks} holding marks.")

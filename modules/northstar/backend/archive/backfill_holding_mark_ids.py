"""Assign stable UUIDs to holding marks created before mark CRUD existed."""
import json
from uuid import uuid4

from backend.utils.data_dir import data_dir

path = data_dir() / "financialData.json"
payload = json.loads(path.read_text())
for mark in payload["holdingMarks"]:
    mark.setdefault("id", str(uuid4()))
path.write_text(json.dumps(payload, indent=2) + "\n")

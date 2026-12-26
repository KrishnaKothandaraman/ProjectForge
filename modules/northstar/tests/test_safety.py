"""Checks that the private data stays private and complete."""

from __future__ import annotations

import json
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from datetime import date
from pathlib import Path

from backend.app import create_app
from backend.sample import write_sample
from backend.stores.file_finance_store import FileFinanceStore


ENTRY = {"profileId": 1, "date": "2026-01-02", "amount": 12.5, "currency": "GBP", "kind": "expense", "categoryId": "expense-groceries"}


class SafetyTest(unittest.TestCase):
    def setUp(self) -> None:
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        write_sample(self.directory, date(2026, 1, 20))
        self.cashflow = self.directory / "cashflowData.json"
        self.app = create_app(FileFinanceStore(self.directory))
        self.client = self.app.test_client()
        category = next(row for row in json.loads(self.cashflow.read_text())["cashflowCategories"] if row["kind"] == "expense")
        self.entry = {**ENTRY, "categoryId": category["id"]}

    def test_only_local_hosts_are_answered(self) -> None:
        for host, status in (("127.0.0.1:7720", 200), ("localhost:7721", 200), ("evil.example:7720", 403),
                             ("localhost.evil.example", 403), ("127.0.0.1@evil.example", 403), ("192.168.1.5:7720", 403)):
            self.assertEqual(self.client.get("/api/financial-data", headers={"Host": host}).status_code, status, host)

    def test_other_websites_are_refused(self) -> None:
        for origin, status in (("http://localhost:7721", 201), ("http://localhost:3000", 403),
                               ("https://evil.example", 403), ("null", 403)):
            response = self.client.post("/api/cashflow-entries", json=self.entry, headers={"Host": "localhost:7721", "Origin": origin})
            self.assertEqual(response.status_code, status, origin)

    def test_amounts_that_are_not_numbers_are_refused(self) -> None:
        before = self.cashflow.read_bytes()
        for amount in ("Infinity", "NaN", "1e999"):
            body = json.dumps({**self.entry, "amount": 0}).replace('"amount": 0', f'"amount": {amount}')
            response = self.client.post("/api/cashflow-entries", data=body, content_type="application/json")
            self.assertEqual(response.status_code, 400, amount)
        self.assertEqual(self.cashflow.read_bytes(), before)

    def test_an_unknown_profile_is_refused(self) -> None:
        response = self.client.post("/api/cashflow-entries", json={**self.entry, "profileId": 99})
        self.assertEqual((response.status_code, response.json), (400, {"error": "Profile does not exist"}))

    def test_large_requests_are_refused(self) -> None:
        response = self.client.post("/api/cashflow-entries", data=b" " * 6_000_000, content_type="application/json")
        self.assertEqual(response.status_code, 413)

    def test_simultaneous_changes_are_all_saved(self) -> None:
        count = len(self.client.get("/api/cashflow-data").json["cashflowEntries"])
        with ThreadPoolExecutor(8) as pool:
            # Separate stores, like separate programs, share nothing but the files.
            clients = [create_app(FileFinanceStore(self.directory)).test_client() for _ in range(24)]
            statuses = list(pool.map(lambda client: client.post("/api/cashflow-entries", json=self.entry).status_code, clients))
        self.assertEqual(set(statuses), {201})
        self.assertEqual(len(self.client.get("/api/cashflow-data").json["cashflowEntries"]), count + 24)

    def test_files_are_for_the_owner_only(self) -> None:
        self.cashflow.chmod(0o644)
        self.client.post("/api/cashflow-entries", json=self.entry)
        self.assertEqual({path.name: path.stat().st_mode & 0o777 for path in self.directory.iterdir()},
                         {"financialData.json": 0o600, "cashflowData.json": 0o600})

    def test_errors_do_not_repeat_private_values(self) -> None:
        response = self.client.post("/api/cashflow-entries", json={**self.entry, "amount": "secret-1234"})
        self.assertEqual(response.status_code, 400)
        self.assertNotIn("secret-1234", response.json["error"])
        self.cashflow.write_text(self.cashflow.read_text().replace("12", '"secret-1234"'), encoding="utf-8")
        with self.assertNoLogs():
            response = self.client.get("/api/cashflow-data")
        self.assertEqual(response.status_code, 500)
        self.assertIn("cashflowData.json is not valid", response.json["error"])
        self.assertNotIn("secret-1234", response.json["error"])


if __name__ == "__main__":
    unittest.main()

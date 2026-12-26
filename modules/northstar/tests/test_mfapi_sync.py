"""Checks for reproducible, non-duplicating MFAPI NAV imports."""

from __future__ import annotations

import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from backend.archive.sync_mfapi_holdings import build_marks, sync


class MfapiSyncTest(unittest.TestCase):
    def test_unit_change_keeps_older_nav_marks_on_original_units(self) -> None:
        config = {
            "startDate": "2026-03-02",
            "funds": [{"holdingId": 12, "schemeCode": 123, "isin": "TEST123", "units": "2.5",
                       "unitChanges": [{"effectiveDate": "2026-03-03", "units": "1.5"}]}],
        }
        response = {
            "status": "SUCCESS", "meta": {"scheme_code": 123, "isin_growth": "TEST123"},
            "data": [{"date": "02-03-2026", "nav": "10.000"}, {"date": "03-03-2026", "nav": "12.345"}],
        }
        with patch("backend.archive.sync_mfapi_holdings.fetch_history", return_value=response):
            marks = build_marks(config, "2026-03-03")

        self.assertEqual([(mark["date"], mark["amount"]) for mark in marks],
                         [("2026-03-02", 25.0), ("2026-03-03", 18.52)])

    def test_daily_marks_replace_prior_imports_and_preserve_manual_marks(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            data_dir = Path(directory)
            config_path = data_dir / "config.json"
            financial_path = data_dir / "financial.json"
            config_path.write_text(json.dumps({
                "startDate": "2026-03-02",
                "retireHoldingIds": [6],
                "funds": [{"holdingId": 12, "profileId": 2, "name": "Test Fund", "schemeCode": 123,
                           "isin": "TEST123", "units": "2.5", "initialValueInr": "24.00"}],
            }), encoding="utf-8")
            financial_path.write_text(json.dumps({
                "holdings": [{"id": 6, "label": "Old aggregate"}],
                "holdingMarks": [
                    {"id": "old", "holdingId": 6, "date": "2026-03-02", "amount": 100},
                    {"id": "manual", "holdingId": 12, "date": "2026-03-01", "amount": 20},
                    {"id": "manual-overlap", "holdingId": 12, "date": "2026-03-02", "amount": 99},
                ],
            }), encoding="utf-8")
            response = {
                "status": "SUCCESS",
                "meta": {"scheme_code": 123, "isin_growth": "TEST123"},
                "data": [{"date": "03-03-2026", "nav": "12.345"},
                         {"date": "02-03-2026", "nav": "10.000"}],
            }
            with patch("backend.archive.sync_mfapi_holdings.fetch_history", return_value=response):
                self.assertEqual(sync(config_path, financial_path, "2026-03-03"), (1, 1))
                self.assertEqual(sync(config_path, financial_path, "2026-03-03"), (1, 1))

            stored = json.loads(financial_path.read_text(encoding="utf-8"))
            self.assertEqual([holding["id"] for holding in stored["holdings"]], [12])
            self.assertEqual(stored["holdings"][0]["costBasis"], 24.0)
            self.assertEqual(len(stored["holdingMarks"]), 3)
            self.assertEqual(
                [(mark["date"], mark["amount"]) for mark in stored["holdingMarks"] if mark["holdingId"] == 12],
                [("2026-03-01", 20), ("2026-03-02", 99), ("2026-03-03", 30.86)],
            )


if __name__ == "__main__":
    unittest.main()

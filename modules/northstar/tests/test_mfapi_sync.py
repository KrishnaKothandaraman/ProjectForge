"""Checks for reproducible, non-duplicating MFAPI NAV imports."""

from __future__ import annotations

import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from urllib.error import HTTPError

from backend.archive.sync_mfapi_holdings import ATTEMPTS, build_marks, fetch_history, sync


@patch("backend.archive.sync_mfapi_holdings.time.sleep")
@patch("backend.archive.sync_mfapi_holdings.urlopen")
class FetchHistoryTest(unittest.TestCase):
    def test_retries_after_a_timeout(self, urlopen, _sleep) -> None:
        urlopen.side_effect = [TimeoutError("timed out"), io.BytesIO(b'{"status": "SUCCESS"}')]
        self.assertEqual(fetch_history(123, "2026-03-02", "2026-03-03"), {"status": "SUCCESS"})

    def test_stops_with_a_short_message_when_the_service_stays_down(self, urlopen, _sleep) -> None:
        urlopen.side_effect = TimeoutError("timed out")
        with self.assertRaisesRegex(SystemExit, "Nothing was changed"):
            fetch_history(123, "2026-03-02", "2026-03-03")
        self.assertEqual(urlopen.call_count, ATTEMPTS)

    def test_does_not_retry_an_unknown_fund(self, urlopen, _sleep) -> None:
        urlopen.side_effect = HTTPError("https://example.test", 404, "Not Found", {}, None)
        with self.assertRaises(HTTPError):
            fetch_history(123, "2026-03-02", "2026-03-03")
        self.assertEqual(urlopen.call_count, 1)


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
                "meta": {"currency": "GBP"},
                "knobs": [{"profileId": 2, "currency": "INR", "scenarios": [],
                           "fire": {"target": 0, "multiple": 25, "annualSpending": 0, "inflationPercent": 0,
                                    "monthlySpendingBaseline": 0, "liabilities": 0},
                           "cashflow": {"postTaxAnnualIncome": 0, "investmentRate": 0}}],
                "assetTypes": [{"id": "equity", "label": "Equity"}],
                "profiles": [{"id": 2, "label": "Family", "status": "Active"}],
                "holdings": [{"id": 6, "label": "Old aggregate", "profileId": 2, "assetTypeId": "equity",
                              "accountHolder": "Family", "accessibleNow": True}],
                "holdingMarks": [
                    {"id": "old", "holdingId": 6, "date": "2026-03-02", "amount": 100, "currency": "INR"},
                    {"id": "manual", "holdingId": 12, "date": "2026-03-01", "amount": 20, "currency": "INR"},
                    {"id": "manual-overlap", "holdingId": 12, "date": "2026-03-02", "amount": 99, "currency": "INR"},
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

            before = financial_path.read_text(encoding="utf-8")
            wrong = {**response, "data": [{"date": "03-03-2026", "nav": "-12.345"}]}
            with patch("backend.archive.sync_mfapi_holdings.fetch_history", return_value=wrong):
                with self.assertRaisesRegex(SystemExit, "Nothing was changed"):
                    sync(config_path, financial_path, "2026-03-03")
            self.assertEqual(financial_path.read_text(encoding="utf-8"), before)

            stored = json.loads(before)
            self.assertEqual([holding["id"] for holding in stored["holdings"]], [12])
            self.assertEqual(stored["holdings"][0]["costBasis"], 24.0)
            self.assertEqual(len(stored["holdingMarks"]), 3)
            self.assertEqual(
                [(mark["date"], mark["amount"]) for mark in stored["holdingMarks"] if mark["holdingId"] == 12],
                [("2026-03-01", 20), ("2026-03-02", 99), ("2026-03-03", 30.86)],
            )


if __name__ == "__main__":
    unittest.main()

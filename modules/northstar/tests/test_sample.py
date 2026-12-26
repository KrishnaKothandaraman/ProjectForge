"""Checks for the data directory setting and the invented sample data."""

from __future__ import annotations

import os
import tempfile
import unittest
from datetime import date
from pathlib import Path
from unittest.mock import patch

from backend.app import create_app
from backend.sample import write_sample
from backend.utils.data_dir import data_dir


class SampleTest(unittest.TestCase):
    def test_the_api_serves_the_sample_for_any_day(self) -> None:
        for today in (date(2026, 1, 1), date(2028, 2, 29), date(2026, 12, 31)):
            with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {"NORTHSTAR_DATA_DIR": directory}):
                write_sample(Path(directory), today)
                client = create_app().test_client()
                self.assertEqual(len(client.get("/api/financial-data").json["holdingMarks"]), 72)
                entries = client.get("/api/cashflow-data").json["cashflowEntries"]
                self.assertTrue(entries)
                self.assertLessEqual(max(entry["date"] for entry in entries), today.isoformat())
                self.assertEqual(client.get("/api/profiles/1/holdings").status_code, 200)

    def test_existing_files_are_kept(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            existing = Path(directory, "cashflowData.json")
            existing.write_text("mine", encoding="utf-8")
            write_sample(Path(directory), date(2026, 1, 1))
            self.assertEqual(existing.read_text(encoding="utf-8"), "mine")
            self.assertTrue(Path(directory, "financialData.json").exists())


class DataDirTest(unittest.TestCase):
    def test_the_data_directory_is_a_setting(self) -> None:
        with patch.dict(os.environ, {"HOME": "/home/someone", "BUILD_WORKING_DIRECTORY": "/work"}):
            os.environ.pop("NORTHSTAR_DATA_DIR", None)
            self.assertEqual(data_dir(), Path("/home/someone/.agents/northstar"))
            for value, expected in (("/data", "/data"), ("~/data", "/home/someone/data"), ("data", "/work/data")):
                os.environ["NORTHSTAR_DATA_DIR"] = value
                self.assertEqual(data_dir(), Path(expected))


if __name__ == "__main__":
    unittest.main()

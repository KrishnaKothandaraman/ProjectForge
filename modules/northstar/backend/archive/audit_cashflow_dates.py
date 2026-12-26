#!/usr/bin/env python3
"""Report cash-flow worksheet dates outside the prior/current statement-month window."""

from __future__ import annotations

import argparse
import calendar
import os
import re
from datetime import date, datetime
from pathlib import Path
from typing import Any

from openpyxl import load_workbook
from openpyxl.utils.datetime import from_excel


MONTHS = {name.lower(): number for number, name in enumerate(calendar.month_name) if name}
MONTHS.update({name.lower(): number for number, name in enumerate(calendar.month_abbr) if name})
EXPECTED_HEADERS = ["Date", "Amount", "Description", "Category", "Date", "Amount", "Description", "Category"]


def statement_month(path: Path) -> tuple[int, int]:
    match = re.search(r"\b(" + "|".join(MONTHS) + r")\s+(20\d{2})\b", path.stem, re.IGNORECASE)
    if match is None:
        raise ValueError(f"Could not determine statement month from {path.name}")
    return int(match.group(2)), MONTHS[match.group(1).lower()]


def parse_date(value: Any, epoch: datetime) -> date:
    if isinstance(value, datetime):
        return value.date()
    if isinstance(value, date):
        return value
    if isinstance(value, (int, float)) and not isinstance(value, bool):
        return from_excel(value, epoch).date()
    if isinstance(value, str):
        for pattern in ("%Y-%m-%d", "%d/%m/%Y"):
            try:
                return datetime.strptime(value, pattern).date()
            except ValueError:
                continue
    raise ValueError(f"Unsupported date value: {value!r}")


def is_transaction_sheet(sheet: Any) -> bool:
    return [sheet.cell(4, column).value for column in (2, 3, 4, 5, 7, 8, 9, 10)] == EXPECTED_HEADERS


def allowed_months(year: int, month: int) -> set[tuple[int, int]]:
    previous_year, previous_month = (year - 1, 12) if month == 1 else (year, month - 1)
    return {(previous_year, previous_month), (year, month)}


def resolve_data_dir(path: Path) -> Path:
    if path.exists():
        return path
    return Path(os.environ.get("BUILD_WORKSPACE_DIRECTORY", ".")) / path


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True, type=Path)
    parser.add_argument("--inspect", nargs=2, metavar=("FILENAME", "ROW"), help="Show raw transaction cells for a workbook row")
    parser.add_argument("--find-description", help="Show transaction rows whose description contains this text")
    args = parser.parse_args()

    data_dir = resolve_data_dir(args.data_dir)
    if not data_dir.is_dir():
        raise SystemExit(f"--data-dir must be a directory: {data_dir}")

    if args.inspect:
        filename, row_text = args.inspect
        workbook_path = data_dir / filename
        workbook = load_workbook(workbook_path, data_only=False, read_only=True)
        sheet = workbook["Transactions"]
        row = int(row_text)
        print([sheet.cell(row, column).value for column in range(1, 11)])
        return 0

    if args.find_description:
        needle = args.find_description.lower()
        for workbook_path in sorted(data_dir.rglob("*.xlsx")):
            workbook = load_workbook(workbook_path, data_only=False, read_only=True)
            for sheet in workbook.worksheets:
                if not is_transaction_sheet(sheet):
                    continue
                for row_number, values in enumerate(sheet.iter_rows(min_row=5, min_col=2, max_col=5, values_only=True), start=5):
                    if values[2] and needle in str(values[2]).lower():
                        print(f"{workbook_path.name} | {sheet.title} | expense row {row_number} | {list(values)}")
        return 0

    findings = 0
    for workbook_path in sorted(data_dir.rglob("*.xlsx")):
        year, month = statement_month(workbook_path)
        workbook = load_workbook(workbook_path, data_only=True, read_only=True)
        permitted = allowed_months(year, month)
        for sheet in workbook.worksheets:
            if not is_transaction_sheet(sheet):
                continue
            for kind, date_col, description_col in (("expense", 2, 4), ("income", 7, 9)):
                for row_number, values in enumerate(
                    sheet.iter_rows(min_row=5, min_col=date_col, max_col=description_col, values_only=True), start=5
                ):
                    raw, _amount, description = values
                    if raw in (None, ""):
                        continue
                    parsed = parse_date(raw, workbook.epoch)
                    if (parsed.year, parsed.month) not in permitted:
                        print(f"{workbook_path.name} | {sheet.title} | {kind} row {row_number} | raw={raw!r} | {parsed.isoformat()} | {description or ''}")
                        findings += 1
    print(f"Found {findings} date(s) outside their workbook's prior/current month window.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

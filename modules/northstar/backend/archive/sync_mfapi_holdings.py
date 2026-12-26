#!/usr/bin/env python3
"""Refresh locally configured mutual-fund holdings from MFAPI NAV history.

The config file lives in the data directory and contains private unit counts.
NAV dates are trading dates; weekends and fund holidays have no new mark.
An optional unitChanges list records dated redemptions or purchases without
changing the units applied to earlier NAV marks.
"""

from __future__ import annotations

import argparse
import json
import os
import ssl
import time
from datetime import date, datetime
from decimal import Decimal, ROUND_HALF_UP
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import Request, urlopen
from uuid import uuid5, NAMESPACE_URL

from pydantic import ValidationError

from backend.models import FinancialData
from backend.utils.data_dir import caller_path, data_dir
from backend.utils.data_files import describe, locked, write_private


SOURCE_PREFIX = "MFAPI scheme "
ATTEMPTS = 4


def fetch_history(scheme_code: int, start_date: str, end_date: str) -> dict:
    query = urlencode({"startDate": start_date, "endDate": end_date})
    request = Request(
        f"https://api.mfapi.in/mf/{scheme_code}?{query}",
        headers={"Accept": "application/json", "User-Agent": "northstar-local/0.1"},
    )
    system_ca = Path("/etc/ssl/cert.pem")
    ca_file = os.environ.get("SSL_CERT_FILE") or (str(system_ca) if system_ca.exists() else None)
    context = ssl.create_default_context(cafile=ca_file)
    for attempt in range(1, ATTEMPTS + 1):
        try:
            with urlopen(request, timeout=30, context=context) as response:
                return json.load(response)
        except OSError as error:  # Timeouts, dropped connections and HTTP errors
            if isinstance(error, HTTPError) and error.code < 500 and error.code != 429:
                raise
            if attempt == ATTEMPTS:
                raise SystemExit(
                    f"api.mfapi.in did not answer after {ATTEMPTS} attempts ({error}). "
                    "Nothing was changed; try again later."
                ) from error
            print(f"api.mfapi.in did not answer ({error}); trying again.", flush=True)
            time.sleep(2 ** attempt)


def build_marks(config: dict, end_date: str) -> list[dict]:
    marks = []
    for fund in config["funds"]:
        code = int(fund["schemeCode"])
        initial_units = Decimal(str(fund["units"]))
        if initial_units <= 0:
            raise ValueError(f"Units must be positive for scheme {code}")
        unit_changes = sorted(fund.get("unitChanges", []), key=lambda change: change["effectiveDate"])
        change_dates = [change["effectiveDate"] for change in unit_changes]
        if len(change_dates) != len(set(change_dates)):
            raise ValueError(f"Duplicate unit-change date for scheme {code}")
        if any(Decimal(str(change["units"])) <= 0 for change in unit_changes):
            raise ValueError(f"Changed units must be positive for scheme {code}")
        history = fetch_history(code, config["startDate"], end_date)
        meta = history.get("meta", {})
        if history.get("status") != "SUCCESS" or meta.get("scheme_code") != code:
            raise ValueError(f"Unexpected MFAPI response for scheme {code}")
        if meta.get("isin_growth") != fund["isin"]:
            raise ValueError(f"ISIN mismatch for scheme {code}: {meta.get('isin_growth')}")
        if not history.get("data"):
            raise ValueError(f"No NAV history returned for scheme {code}")
        for row in history["data"]:
            nav_date = datetime.strptime(row["date"], "%d-%m-%Y").date()
            if not config["startDate"] <= nav_date.isoformat() <= end_date:
                continue
            units = initial_units
            for change in unit_changes:
                if change["effectiveDate"] <= nav_date.isoformat():
                    units = Decimal(str(change["units"]))
                else:
                    break
            amount = (units * Decimal(str(row["nav"]))).quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)
            marks.append({
                "id": str(uuid5(NAMESPACE_URL, f"northstar:mfapi:{code}:{nav_date.isoformat()}")),
                "holdingId": fund["holdingId"],
                "date": nav_date.isoformat(),
                "amount": float(amount),
                "currency": "INR",
                "comment": f"{SOURCE_PREFIX}{code}; NAV {row['nav']}; {units} units",
            })
    return marks


def sync(config_path: Path, financial_path: Path, end_date: str) -> tuple[int, int]:
    config = json.loads(config_path.read_text(encoding="utf-8"))
    holding_ids = [fund["holdingId"] for fund in config["funds"]]
    codes = [fund["schemeCode"] for fund in config["funds"]]
    if len(holding_ids) != len(set(holding_ids)) or len(codes) != len(set(codes)):
        raise ValueError("Fund holding IDs and scheme codes must be unique")
    fresh_marks = build_marks(config, end_date)
    with locked(financial_path.parent):
        return len(config["funds"]), merge(config, financial_path, holding_ids, fresh_marks)


def merge(config: dict, financial_path: Path, holding_ids: list[int], fresh_marks: list[dict]) -> int:
    """Save the funds and their marks, and return how many marks were added."""
    financial = json.loads(financial_path.read_text(encoding="utf-8"))
    retired = set(config.get("retireHoldingIds", []))
    existing_holdings = {holding["id"]: holding for holding in financial["holdings"]}
    for fund in config["funds"]:
        holding = {
            "id": fund["holdingId"],
            "label": fund["name"],
            "profileId": fund["profileId"],
            "beneficiaryProfileId": fund.get("beneficiaryProfileId"),
            "assetTypeId": fund.get("assetTypeId", "equity"),
            "accountHolder": fund.get("accountHolder", "Family"),
            "accessibleNow": fund.get("accessibleNow", True),
            "costBasis": float(Decimal(str(fund["initialValueInr"]))),
            "costBasisCurrency": "INR",
        }
        existing = existing_holdings.get(fund["holdingId"])
        if existing and existing["profileId"] != holding["profileId"]:
            raise ValueError(f"Holding ID {fund['holdingId']} belongs to another profile")
        if existing and "beneficiaryProfileId" in fund:
            existing["beneficiaryProfileId"] = fund["beneficiaryProfileId"]
        if existing:
            existing["costBasis"] = holding["costBasis"]
            existing["costBasisCurrency"] = holding["costBasisCurrency"]
        existing_holdings[fund["holdingId"]] = existing or holding
    financial["holdings"] = [holding for holding in financial["holdings"] if holding["id"] not in retired]
    financial["holdings"].extend(
        existing_holdings[holding_id] for holding_id in holding_ids
        if holding_id not in {holding["id"] for holding in financial["holdings"]}
    )
    kept_marks = [
        mark for mark in financial["holdingMarks"]
        if mark["holdingId"] not in retired
        and not (mark["holdingId"] in holding_ids and (mark.get("comment") or "").startswith(SOURCE_PREFIX))
    ]
    manual_dates = {(mark["holdingId"], mark["date"]) for mark in kept_marks}
    generated_marks = [
        mark for mark in fresh_marks if (mark["holdingId"], mark["date"]) not in manual_dates
    ]
    financial["holdingMarks"] = kept_marks + generated_marks
    try:
        FinancialData.model_validate(financial)
    except ValidationError as error:
        raise SystemExit(f"Nothing was changed, because the result would not be valid: {describe(error)}") from None
    write_private(financial_path, json.dumps(financial, indent=2) + "\n")
    return len(generated_marks)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", type=Path, default=data_dir() / "mfapiHoldings.json")
    parser.add_argument("--financial-data", type=Path, default=data_dir() / "financialData.json")
    parser.add_argument("--through", default=date.today().isoformat())
    args = parser.parse_args()
    count, marks = sync(caller_path(args.config), caller_path(args.financial_data), args.through)
    print(f"Synced {count} funds and {marks} NAV marks through {args.through}.")


if __name__ == "__main__":
    main()

"""Invented data to try North Star with. Every name and amount is made up."""

from __future__ import annotations

from calendar import monthrange
from datetime import date
from pathlib import Path

from backend.models import CashflowData, FinancialData
from backend.utils.data_files import write_private

MONTHS = 12
CATEGORIES = [
    ("Rent", "#7b93aa", [1000] * MONTHS),
    ("Groceries", "#5de0b2", [310, 295, 330, 305, 340, 300, 325, 315, 290, 335, 320, 360]),
    ("Eating out", "#ffc069", [120, 90, 150, 110, 180, 140, 95, 160, 130, 105, 145, 210]),
    ("Travel", "#8cb7ff", [60, 60, 420, 60, 75, 60, 690, 60, 80, 60, 60, 240]),
]
# id, label, profile, beneficiary, asset type, currency, first value, monthly change, extra fields
HOLDINGS = [
    (1, "Example index fund", 1, None, "equity", "GBP", 20_000, 650, {"costBasis": 18_000, "costBasisCurrency": "GBP"}),
    (2, "Example US shares", 1, None, "equity", "USD", 8_000, 150, {"costBasis": 7_500, "costBasisCurrency": "USD"}),
    (3, "Example pension", 1, None, "equity", "GBP", 15_000, 300, {"accessibleNow": False, "isPension": True}),
    (4, "Example savings account", 1, None, "cash", "GBP", 6_000, 100, {}),
    (5, "Example bond fund", 1, None, "bond", "GBP", 4_000, 20, {}),
    (6, "Example family fund", 2, 1, "equity", "INR", 500_000, 9_000, {"accountHolder": "Family", "accessibleNow": False}),
]


def month_starts(today: date) -> list[date]:
    """Return the first days of the last MONTHS months, oldest first."""
    last = today.year * 12 + today.month - 1
    return [date(month // 12, month % 12 + 1, 1) for month in range(last - MONTHS + 1, last + 1)]


def financial_data(today: date) -> FinancialData:
    def knobs(profile_id: int, currency: str, spending: int, income: int) -> dict:
        return {
            "profileId": profile_id,
            "currency": currency,
            "fire": {"target": spending * 25, "multiple": 25, "annualSpending": spending, "inflationPercent": 2, "monthlySpendingBaseline": round(spending / 12, 2), "liabilities": 0},
            "cashflow": {"postTaxAnnualIncome": income, "investmentRate": 0.3},
            "scenarios": [{"id": "expected", "label": "Expected", "equityGrowth": 5, "incomeGrowth": 2}],
        }

    marks = []
    for number, month in enumerate(month_starts(today)):
        for holding_id, _, _, _, _, currency, first, change, _ in HOLDINGS:
            wobble = (number * holding_id % 5 - 2) * first // 200
            marks.append({"id": f"sample-mark-{holding_id}-{number}", "holdingId": holding_id, "date": month, "amount": first + number * change + wobble, "currency": currency})
    return FinancialData.model_validate({
        "meta": {"currency": "GBP"},
        "knobs": [knobs(1, "GBP", 24_000, 36_000), knobs(2, "INR", 600_000, 0)],
        "assetTypes": [
            {"id": "equity", "label": "Equity investments", "colour": "#5de0b2"},
            {"id": "cash", "label": "Cash", "colour": "#8cb7ff"},
            {"id": "bond", "label": "Bonds", "colour": "#ffc069"},
        ],
        "profiles": [{"id": 1, "label": "Personal", "status": "Sample profile"}, {"id": 2, "label": "Family", "status": "Sample profile"}],
        "holdings": [
            {"id": holding_id, "label": label, "profileId": profile, "beneficiaryProfileId": beneficiary, "assetTypeId": asset_type, "accountHolder": "User", "accessibleNow": True, **extra}
            for holding_id, label, profile, beneficiary, asset_type, _, _, _, extra in HOLDINGS
        ],
        "holdingMarks": marks,
    })


def cashflow_data(today: date) -> CashflowData:
    entries = []

    def add(day: date, amount: float, kind: str, category: str, comment: str, **extra) -> None:
        if day <= today:
            entries.append({"id": f"sample-entry-{len(entries)}", "profileId": 1, "date": day, "amount": amount, "currency": "GBP", "kind": kind, "categoryId": category, "comment": comment, **extra})

    plan = {"id": "sample-plan", "profileId": 1, "holdingId": 1, "amount": 400, "currency": "GBP", "dayOfMonth": 5, "startDate": month_starts(today)[0].replace(day=5)}
    outcomes = []
    for number, month in enumerate(month_starts(today)):
        add(month, 3_000, "income", "income-salary", "Sample salary")
        for label, _, amounts in CATEGORIES:
            category = "expense-" + label.lower().replace(" ", "-")
            add(month.replace(day=3), amounts[number] * 0.6, "expense", category, f"Sample {label.lower()}")
            add(month.replace(day=min(20, monthrange(month.year, month.month)[1])), amounts[number] * 0.4, "expense", category, f"More sample {label.lower()}")
        add(month.replace(day=10), 150, "savings", "savings-savings", "Sample pension payment", holdingId=3)
        due = month.replace(day=5)
        # The last two months stay open, so that there is something to complete or skip.
        if number < MONTHS - 2:
            add(due, 400, "savings", "savings-savings", "Sample transfer", holdingId=1, recurringInvestmentId=plan["id"], scheduledFor=due)
            outcomes.append({"id": f"{plan['id']}:{due}", "recurringInvestmentId": plan["id"], "scheduledFor": due, "expectedAmount": 400, "currency": "GBP", "status": "completed", "cashflowEntryId": entries[-1]["id"]})
    return CashflowData.model_validate({
        "cashflowCategories": [
            {"id": "income-salary", "label": "Salary", "kind": "income"},
            {"id": "savings-savings", "label": "Savings", "kind": "savings", "colour": "#d5a7ff"},
            *({"id": "expense-" + label.lower().replace(" ", "-"), "label": label, "kind": "expense", "colour": colour} for label, colour, _ in CATEGORIES),
        ],
        "cashflowEntries": entries,
        "recurringInvestments": [plan],
        "recurringInvestmentOccurrences": outcomes,
    })


def write_sample(directory: Path, today: date) -> None:
    """Write the sample files that are not there yet."""
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    for name, document in (("financialData.json", financial_data(today)), ("cashflowData.json", cashflow_data(today))):
        path = directory / name
        if not path.exists():
            write_private(path, document.model_dump_json(indent=2) + "\n")

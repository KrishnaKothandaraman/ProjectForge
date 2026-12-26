#!/usr/bin/env python3
"""Import typed cash-flow data from every compatible workbook in a directory."""

from __future__ import annotations

import argparse
import ast
import os
import re
import sys
from datetime import date, datetime
from pathlib import Path
from typing import Any, Literal

from openpyxl import load_workbook
from openpyxl.utils.datetime import from_excel
from pydantic import BaseModel, ConfigDict, Field, model_validator

from backend.utils.data_dir import data_dir

CashflowKind = Literal["income", "expense", "savings"]
EXPECTED_HEADERS = ["Date", "Amount", "Description", "Category", "Date", "Amount", "Description", "Category"]
EXPENSE_COLOURS = ["#5de0b2", "#ffc069", "#8cb7ff", "#d5a7ff", "#7b93aa", "#ff9b8f"]
SAVINGS_DESTINATIONS = {
    "Savings > Personal investment": 1,
    "Savings > Family investment": 2,
}


class CashflowCategory(BaseModel):
    model_config = ConfigDict(extra="forbid")
    id: str = Field(pattern=r"^(income|expense|savings)-[a-z0-9-]+$")
    label: str = Field(min_length=1)
    kind: CashflowKind
    colour: str | None = Field(default=None, pattern=r"^#[0-9a-fA-F]{6}$")


class CashflowEntry(BaseModel):
    model_config = ConfigDict(extra="forbid")
    profileId: int = Field(gt=0)
    date: date
    amount: float = Field(gt=0)
    kind: CashflowKind
    categoryId: str
    holdingId: int | None = Field(default=None, gt=0)
    comment: str | None = None

    @model_validator(mode="after")
    def savings_have_a_destination(self) -> "CashflowEntry":
        if self.kind == "savings" and self.holdingId is None:
            raise ValueError("Savings entries require holdingId")
        if self.kind != "savings" and self.holdingId is not None:
            raise ValueError("Only savings entries may reference holdingId")
        return self


class ParsedTransaction(BaseModel):
    """Typed worksheet row before its category label is converted to an ID."""

    profileId: int = Field(gt=0)
    date: date
    amount: float = Field(gt=0)
    kind: CashflowKind
    categoryLabel: str = Field(min_length=1)
    holdingId: int | None = Field(default=None, gt=0)
    comment: str | None = None


class CashflowStore(BaseModel):
    model_config = ConfigDict(extra="forbid")
    cashflowCategories: list[CashflowCategory] = Field(default_factory=list)
    cashflowEntries: list[CashflowEntry] = Field(default_factory=list)

    @model_validator(mode="after")
    def entries_reference_matching_categories(self) -> "CashflowStore":
        categories = {category.id: category for category in self.cashflowCategories}
        if len(categories) != len(self.cashflowCategories):
            raise ValueError("cashflowCategories contains duplicate IDs")
        for entry in self.cashflowEntries:
            category = categories.get(entry.categoryId)
            if category is None or category.kind != entry.kind:
                raise ValueError(f"Invalid category reference for {entry.categoryId}")
        return self


def category_id(kind: CashflowKind, label: str) -> str:
    slug = re.sub(r"[^a-z0-9]+", "-", label.lower()).strip("-")
    return f"{kind}-{slug or 'uncategorised'}"


def parse_date(value: Any, workbook_epoch: datetime) -> date:
    parsed: date
    if isinstance(value, datetime):
        parsed = value.date()
    elif isinstance(value, date):
        parsed = value
    elif isinstance(value, (int, float)) and not isinstance(value, bool):
        parsed = from_excel(value, workbook_epoch).date()
    elif isinstance(value, str):
        for pattern in ("%Y-%m-%d", "%d/%m/%Y"):
            try:
                parsed = datetime.strptime(value, pattern).date()
                break
            except ValueError:
                pass
        else:
            raise ValueError(f"Unsupported date value: {value!r}")
    else:
        raise ValueError(f"Unsupported date value: {value!r}")
    return parsed


def parse_amount(value: Any) -> float:
    if isinstance(value, (int, float)) and not isinstance(value, bool):
        return float(value)
    if not isinstance(value, str) or not value.startswith("="):
        return float(value)

    def evaluate(node: ast.AST) -> float:
        if isinstance(node, ast.Constant) and isinstance(node.value, (int, float)):
            return float(node.value)
        if isinstance(node, ast.UnaryOp) and isinstance(node.op, (ast.UAdd, ast.USub)):
            operand = evaluate(node.operand)
            return operand if isinstance(node.op, ast.UAdd) else -operand
        if isinstance(node, ast.BinOp) and isinstance(node.op, (ast.Add, ast.Sub, ast.Mult, ast.Div)):
            left, right = evaluate(node.left), evaluate(node.right)
            return {
                ast.Add: left + right,
                ast.Sub: left - right,
                ast.Mult: left * right,
                ast.Div: left / right,
            }[type(node.op)]
        raise ValueError(f"Unsupported amount formula: {value!r}")

    return evaluate(ast.parse(value[1:], mode="eval").body)


def resolve_path(path: Path, *, must_exist: bool) -> Path:
    candidate = path if path.is_absolute() or path.exists() else Path(os.environ.get("BUILD_WORKSPACE_DIRECTORY", ".")) / path
    if must_exist and not candidate.exists():
        raise FileNotFoundError(f"Path not found: {path}")
    return candidate


def is_transaction_sheet(sheet: Any) -> bool:
    return [sheet.cell(4, column).value for column in (2, 3, 4, 5, 7, 8, 9, 10)] == EXPECTED_HEADERS


def parse_side(sheet: Any, columns: tuple[int, int, int, int], kind: CashflowKind, profile_id: int, workbook_epoch: datetime, source: str) -> list[ParsedTransaction]:
    date_col, _amount_col, _description_col, category_col = columns
    transactions = []
    for row_number, values in enumerate(sheet.iter_rows(min_row=5, min_col=date_col, max_col=category_col, values_only=True), start=5):
        if all(value is None or value == "" for value in values):
            continue
        raw_date, raw_amount, description, category = values
        if category is None or not str(category).strip():
            raise ValueError(f"{source}, {kind} row {row_number}: category is required")
        try:
            raw_category_label = str(category).strip()
            destination_holding_id = SAVINGS_DESTINATIONS.get(raw_category_label)
            transactions.append(ParsedTransaction(
                profileId=profile_id,
                date=parse_date(raw_date, workbook_epoch),
                amount=round(parse_amount(raw_amount), 2),
                kind="savings" if destination_holding_id else kind,
                categoryLabel="Savings" if destination_holding_id else raw_category_label,
                holdingId=destination_holding_id,
                comment=str(description).strip() if description and str(description).strip() else None,
            ))
        except (TypeError, ValueError) as error:
            raise ValueError(f"{source}, {kind} row {row_number}: {error}") from error
    return transactions


def parse_workbook(workbook_path: Path, profile_id: int) -> tuple[list[ParsedTransaction], list[str]]:
    workbook = load_workbook(workbook_path, data_only=False, read_only=True)
    transactions: list[ParsedTransaction] = []
    matched_sheets: list[str] = []
    for sheet in workbook.worksheets:
        if not is_transaction_sheet(sheet):
            continue
        source = f"{workbook_path.name} / {sheet.title}"
        transactions += parse_side(sheet, (2, 3, 4, 5), "expense", profile_id, workbook.epoch, source)
        transactions += parse_side(sheet, (7, 8, 9, 10), "income", profile_id, workbook.epoch, source)
        matched_sheets.append(source)
    return transactions, matched_sheets


def category_for(transaction: ParsedTransaction, ordinal: int) -> CashflowCategory:
    return CashflowCategory(
        id=category_id(transaction.kind, transaction.categoryLabel), label=transaction.categoryLabel, kind=transaction.kind,
        colour=EXPENSE_COLOURS[ordinal % len(EXPENSE_COLOURS)] if transaction.kind == "expense" else "#d5a7ff" if transaction.kind == "savings" else None,
    )


def entry_for(transaction: ParsedTransaction) -> CashflowEntry:
    return CashflowEntry(profileId=transaction.profileId, date=transaction.date, amount=transaction.amount, kind=transaction.kind, categoryId=category_id(transaction.kind, transaction.categoryLabel), holdingId=transaction.holdingId, comment=transaction.comment)


def entry_key(entry: CashflowEntry) -> tuple[Any, ...]:
    return (entry.profileId, entry.date, entry.amount, entry.kind, entry.categoryId, entry.holdingId, entry.comment)


def build_store(existing: CashflowStore, transactions: list[ParsedTransaction]) -> CashflowStore:
    categories = {category.id: category for category in existing.cashflowCategories}
    for transaction in transactions:
        candidate = category_for(transaction, len(categories))
        current = categories.get(candidate.id)
        if current is None:
            categories[candidate.id] = candidate
        elif current.kind != candidate.kind or current.label != candidate.label:
            raise ValueError(f"Category ID collision for {candidate.id}: {current.label!r} vs {candidate.label!r}")
    entries = {entry_key(entry): entry for entry in existing.cashflowEntries}
    entries.update({entry_key(entry): entry for entry in map(entry_for, transactions)})
    return CashflowStore(
        cashflowCategories=sorted(categories.values(), key=lambda category: (category.kind, category.label.lower())),
        cashflowEntries=sorted(entries.values(), key=lambda entry: (entry.date, entry.kind, entry.comment or "")),
    )


def save_store(path: Path, store: CashflowStore) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(".tmp")
    temporary.write_text(store.model_dump_json(indent=2) + "\n", encoding="utf-8")
    temporary.replace(path)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", type=Path, required=True, help="Directory containing .xlsx exports (searched recursively)")
    parser.add_argument("--profile-id", type=int, default=1, help="North Star profile ID (default: 1, Personal)")
    parser.add_argument("--data-file", type=Path, default=data_dir() / "cashflowData.json", help="Output cash-flow JSON store")
    parser.add_argument("--append", action="store_true", help="Preserve entries already in the output store; default rebuilds it")
    args = parser.parse_args()

    try:
        workbook_dir = resolve_path(args.data_dir, must_exist=True)
    except FileNotFoundError as error:
        raise SystemExit(str(error)) from error
    if not workbook_dir.is_dir():
        raise SystemExit(f"--data-dir must be a directory: {workbook_dir}")
    workbooks = sorted(path for path in workbook_dir.rglob("*.xlsx") if not path.name.startswith("~$"))
    if not workbooks:
        raise SystemExit(f"No .xlsx workbooks found beneath {workbook_dir}")

    transactions: list[ParsedTransaction] = []
    matched_sheets: list[str] = []
    for workbook_path in workbooks:
        parsed, matched = parse_workbook(workbook_path, args.profile_id)
        transactions += parsed
        matched_sheets += matched
    if not matched_sheets:
        raise SystemExit("No worksheets matched the expected Transactions layout")

    output_path = resolve_path(args.data_file, must_exist=False)
    existing = CashflowStore.model_validate_json(output_path.read_text(encoding="utf-8")) if args.append and output_path.exists() else CashflowStore()
    store = build_store(existing, transactions)
    save_store(output_path, store)
    print(f"Imported {len(transactions)} rows from {len(matched_sheets)} sheet(s) in {len(workbooks)} workbook(s).")
    print(f"Saved {len(store.cashflowEntries)} entries and {len(store.cashflowCategories)} categories to {output_path}")
    return 0


if __name__ == "__main__":
    sys.exit(main())

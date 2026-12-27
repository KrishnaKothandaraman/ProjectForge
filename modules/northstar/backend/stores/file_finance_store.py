"""JSON-file implementation of the FinanceStore contract."""

from __future__ import annotations

import json
from calendar import monthrange
from datetime import date
from functools import wraps
from pathlib import Path
from typing import TypeVar
from uuid import uuid4

from pydantic import ValidationError

from backend.models import (
    CashflowCategory,
    CashflowData,
    CashflowEntry,
    CashflowEntryInput,
    CashflowKind,
    CurrencyCode,
    FinancialData,
    HoldingMark,
    HoldingMarkInput,
    HoldingMarksReplaceInput,
    Holding,
    HoldingUpdateInput,
    Knobs,
    NorthStarModel,
    PlanningKnobsInput,
    ProfileCategoryOrder,
    ProfileCategoryOrderData,
    ProfileHoldingOrder,
    ProfileHoldingOrderData,
    RecurringInvestment,
    RecurringInvestmentCompletionInput,
    RecurringInvestmentOccurrence,
    RecurringInvestmentOccurrenceStatus,
    RecurringInvestmentSkipInput,
    RecurringInvestmentStatus,
    RecurringInvestmentUpdateInput,
    RecurringSavingsInput,
    RecurringSavingsResult,
)
from backend.utils.data_files import describe, locked, write_private


EXPENSE_COLOURS = ["#5de0b2", "#ffc069", "#8cb7ff", "#d5a7ff", "#7b93aa", "#ff9b8f"]
Document = TypeVar("Document", bound=NorthStarModel)


class DataFileError(RuntimeError):
    """Raised when a data file cannot be used."""


def _one_at_a_time(change):
    """Hold the lock from reading the files until the change is written."""

    @wraps(change)
    def locked_change(self, *args, **kwargs):
        with locked(self._data_dir):
            return change(self, *args, **kwargs)

    return locked_change


class FileFinanceStore:
    def __init__(self, data_dir: Path) -> None:
        self._data_dir = data_dir
        self._financial_path = data_dir / "financialData.json"
        self._cashflow_path = data_dir / "cashflowData.json"
        self._category_order_path = data_dir / "profileCategoryOrder.json"
        self._holding_order_path = data_dir / "profileHoldingOrder.json"

    @staticmethod
    def _read_json(path: Path, document_type: type[Document]) -> Document:
        try:
            return document_type.model_validate(json.loads(path.read_text(encoding="utf-8")))
        except ValidationError as error:
            problem = describe(error)
        except ValueError as error:
            problem = str(error)
        raise DataFileError(f"{path.name} is not valid: {problem}")

    @staticmethod
    def _write_json(path: Path, payload: NorthStarModel) -> None:
        text = payload.model_dump_json(indent=2)
        type(payload).model_validate_json(text)  # Never save what cannot be read back.
        write_private(path, text + "\n")

    @staticmethod
    def _category_id(kind: str, label: str) -> str:
        import re

        slug = re.sub(r"[^a-z0-9]+", "-", label.lower()).strip("-")
        return f"{kind}-{slug or 'uncategorised'}"

    def get_financial_data(self) -> FinancialData:
        return self._read_json(self._financial_path, FinancialData)

    @_one_at_a_time
    def update_planning_knobs(self, profile_id: int, knobs: PlanningKnobsInput) -> Knobs:
        financial = self.get_financial_data()
        profile_knobs = next((existing for existing in financial.knobs if existing.profileId == profile_id), None)
        if profile_knobs is None:
            raise ValueError("Profile does not exist")
        profile_knobs.currency = knobs.currency
        profile_knobs.fire = knobs.fire
        profile_knobs.cashflow = knobs.cashflow
        self._write_json(self._financial_path, financial)
        return profile_knobs

    def get_cashflow_data(self) -> CashflowData:
        return self._read_json(self._cashflow_path, CashflowData)

    @staticmethod
    def _shift_later_generated_marks(financial: FinancialData, holding_id: int, after: date, change: float, currency: CurrencyCode) -> None:
        for mark in sorted((row for row in financial.holdingMarks if row.holdingId == holding_id and row.date > after), key=lambda row: row.date):
            if mark.cashflowMonth is None:
                break  # A measured valuation becomes the new baseline.
            if mark.currency != currency:
                raise ValueError("A later generated mark uses another currency; update it separately")
            mark.amount = round(mark.amount + change, 2)
            if mark.amount < 0:
                raise ValueError("The adjustment would make a holding mark negative")

    @_one_at_a_time
    def upsert_cashflow_mark(self, profile_id: int, month: str, holding_id: int, mark_date: date, delta_amount: float, currency: CurrencyCode) -> HoldingMark:
        financial = self.get_financial_data()
        if profile_id not in {profile.id for profile in financial.profiles}:
            raise ValueError("Profile does not exist")
        holding = next((row for row in financial.holdings if row.id == holding_id), None)
        if holding is None or profile_id not in (holding.profileId, holding.beneficiaryProfileId):
            raise ValueError("Holding does not belong to this profile")
        if mark_date.strftime("%Y-%m") != month or mark_date > date.today():
            raise ValueError("The mark date must be in the selected month and no later than today")
        if not delta_amount:
            raise ValueError("This month has no cash flow to assign")
        previous_mark = next((mark for mark in financial.holdingMarks if mark.cashflowProfileId == profile_id and mark.cashflowMonth == month), None)
        collision = next((mark for mark in financial.holdingMarks if mark.holdingId == holding_id and mark.date == mark_date and mark.id != (previous_mark.id if previous_mark else None)), None)
        if collision is not None:
            raise ValueError("A holding mark already exists on this date; choose another date")
        if previous_mark is not None:
            financial.holdingMarks.remove(previous_mark)
            self._shift_later_generated_marks(financial, previous_mark.holdingId, previous_mark.date, -(previous_mark.cashflowDelta or 0), previous_mark.currency)
        baseline = max((mark for mark in financial.holdingMarks if mark.holdingId == holding_id and mark.date < mark_date), key=lambda mark: mark.date, default=None)
        if baseline is not None and baseline.currency != currency:
            raise ValueError("The new mark currency must match the preceding holding mark")
        amount = round((baseline.amount if baseline else 0) + delta_amount, 2)
        if amount < 0:
            raise ValueError("The shortfall exceeds this holding's preceding mark")
        generated_mark = HoldingMark(id=previous_mark.id if previous_mark else str(uuid4()), holdingId=holding_id, date=mark_date, amount=amount, currency=currency, comment=f"Monthly cash-flow allocation for {month}", cashflowProfileId=profile_id, cashflowMonth=month, cashflowDelta=round(delta_amount, 2))
        financial.holdingMarks.append(generated_mark)
        self._shift_later_generated_marks(financial, holding_id, mark_date, delta_amount, currency)
        self._write_json(self._financial_path, financial)
        return generated_mark

    @_one_at_a_time
    def delete_cashflow_mark(self, profile_id: int, month: str) -> None:
        financial = self.get_financial_data()
        mark = next((row for row in financial.holdingMarks if row.cashflowProfileId == profile_id and row.cashflowMonth == month), None)
        if mark is None:
            raise ValueError("Cash-flow mark does not exist")
        financial.holdingMarks.remove(mark)
        self._shift_later_generated_marks(financial, mark.holdingId, mark.date, -(mark.cashflowDelta or 0), mark.currency)
        self._write_json(self._financial_path, financial)

    def _read_category_orders(self) -> ProfileCategoryOrderData:
        if not self._category_order_path.exists():
            return ProfileCategoryOrderData()
        return self._read_json(self._category_order_path, ProfileCategoryOrderData)

    def _read_holding_orders(self) -> ProfileHoldingOrderData:
        if not self._holding_order_path.exists():
            return ProfileHoldingOrderData()
        return self._read_json(self._holding_order_path, ProfileHoldingOrderData)

    def _require_profile(self, profile_id: int) -> None:
        if not any(profile.id == profile_id for profile in self.get_financial_data().profiles):
            raise ValueError("Profile does not exist")

    def get_expense_categories(self, profile_id: int) -> list[CashflowCategory]:
        """Return expense categories in the selected profile's saved order.

        Preference rows are ranks, not array positions. Stale rows are ignored,
        and categories without a saved rank are appended in document order.
        """
        self._require_profile(profile_id)
        expenses = [category for category in self.get_cashflow_data().cashflowCategories if category.kind is CashflowKind.EXPENSE]
        expenses_by_id = {category.id: category for category in expenses}
        saved_ids = [
            row.categoryId
            for row in sorted(
                (row for row in self._read_category_orders().profileCategoryOrders if row.profileId == profile_id),
                key=lambda row: row.sortOrder,
            )
            if row.categoryId in expenses_by_id
        ]
        saved_id_set = set(saved_ids)
        return [expenses_by_id[category_id] for category_id in saved_ids] + [
            category for category in expenses if category.id not in saved_id_set
        ]

    @_one_at_a_time
    def replace_expense_category_order(self, profile_id: int, category_ids: list[str]) -> list[CashflowCategory]:
        """Atomically replace one profile's explicit expense-category ranks."""
        self._require_profile(profile_id)
        if len(category_ids) != len(set(category_ids)):
            raise ValueError("Expense category order contains duplicate IDs")
        expense_ids = {
            category.id
            for category in self.get_cashflow_data().cashflowCategories
            if category.kind is CashflowKind.EXPENSE
        }
        unknown_ids = [category_id for category_id in category_ids if category_id not in expense_ids]
        if unknown_ids:
            raise ValueError(f"Unknown expense category: {unknown_ids[0]}")

        order_data = self._read_category_orders()
        order_data.profileCategoryOrders = [
            row for row in order_data.profileCategoryOrders if row.profileId != profile_id
        ] + [
            ProfileCategoryOrder(profileId=profile_id, categoryId=category_id, sortOrder=index)
            for index, category_id in enumerate(category_ids)
        ]
        self._write_json(self._category_order_path, order_data)
        return self.get_expense_categories(profile_id)

    def get_profile_holdings(self, profile_id: int) -> list[Holding]:
        """Return holdings owned by, or benefiting, a profile in its saved order."""
        self._require_profile(profile_id)
        holdings = [
            holding for holding in self.get_financial_data().holdings
            if holding.profileId == profile_id or holding.beneficiaryProfileId == profile_id
        ]
        holdings_by_id = {holding.id: holding for holding in holdings}
        saved_ids = [
            row.holdingId
            for row in sorted(
                (row for row in self._read_holding_orders().profileHoldingOrders if row.profileId == profile_id),
                key=lambda row: row.sortOrder,
            )
            if row.holdingId in holdings_by_id
        ]
        saved_id_set = set(saved_ids)
        return [holdings_by_id[holding_id] for holding_id in saved_ids] + [
            holding for holding in holdings if holding.id not in saved_id_set
        ]

    @_one_at_a_time
    def replace_holding_order(self, profile_id: int, holding_ids: list[int]) -> list[Holding]:
        """Atomically replace one profile's explicit visible-holding ranks."""
        self._require_profile(profile_id)
        if len(holding_ids) != len(set(holding_ids)):
            raise ValueError("Holding order contains duplicate IDs")
        visible_ids = {holding.id for holding in self.get_profile_holdings(profile_id)}
        unknown_ids = [holding_id for holding_id in holding_ids if holding_id not in visible_ids]
        if unknown_ids:
            raise ValueError(f"Unknown holding for profile: {unknown_ids[0]}")

        order_data = self._read_holding_orders()
        order_data.profileHoldingOrders = [
            row for row in order_data.profileHoldingOrders if row.profileId != profile_id
        ] + [
            ProfileHoldingOrder(profileId=profile_id, holdingId=holding_id, sortOrder=index)
            for index, holding_id in enumerate(holding_ids)
        ]
        self._write_json(self._holding_order_path, order_data)
        return self.get_profile_holdings(profile_id)

    def _resolve_cashflow_entry(
        self,
        entry_id: str,
        entry: CashflowEntryInput,
        cashflow: CashflowData,
        financial: FinancialData,
        recurring_investment_id: str | None = None,
        scheduled_for: date | None = None,
    ) -> CashflowEntry:
        if entry.profileId not in {profile.id for profile in financial.profiles}:
            raise ValueError("Profile does not exist")
        categories = {category.id: category for category in cashflow.cashflowCategories}
        if entry.kind is CashflowKind.SAVINGS:
            category_id = "savings-savings"
            if category_id not in categories:
                cashflow.cashflowCategories.append(CashflowCategory(id=category_id, label="Savings", kind=CashflowKind.SAVINGS, colour="#d5a7ff"))
        elif entry.categoryId:
            category_id = entry.categoryId
            category = categories.get(category_id)
            if category is None or category.kind != entry.kind:
                raise ValueError("Selected category does not match this entry type")
        else:
            label = entry.newCategoryLabel.strip()
            category_id = self._category_id(entry.kind, label)
            existing = categories.get(category_id)
            if existing and existing.label != label:
                raise ValueError("A different category already uses that identifier")
            if existing is None:
                colour = EXPENSE_COLOURS[len(categories) % len(EXPENSE_COLOURS)] if entry.kind is CashflowKind.EXPENSE else None
                cashflow.cashflowCategories.append(CashflowCategory(id=category_id, label=label, kind=entry.kind, colour=colour))

        if entry.holdingId is not None and not any(holding.id == entry.holdingId for holding in financial.holdings):
            raise ValueError("Unknown destination holding")
        return CashflowEntry(
            id=entry_id,
            profileId=entry.profileId,
            date=entry.date,
            amount=entry.amount,
            currency=entry.currency,
            kind=entry.kind,
            categoryId=category_id,
            holdingId=entry.holdingId,
            recurringInvestmentId=recurring_investment_id,
            scheduledFor=scheduled_for,
            comment=entry.comment.strip() if entry.comment else None,
        )

    def create_cashflow_entry(self, entry: CashflowEntryInput) -> CashflowEntry:
        return self.create_cashflow_entries([entry])[0]

    @_one_at_a_time
    def create_cashflow_entries(self, entries: list[CashflowEntryInput]) -> list[CashflowEntry]:
        if not entries:
            raise ValueError("At least one cash-flow entry is required")
        cashflow = self.get_cashflow_data()
        financial = self.get_financial_data()
        saved = [self._resolve_cashflow_entry(str(uuid4()), entry, cashflow, financial) for entry in entries]
        cashflow.cashflowEntries.extend(saved)
        self._write_json(self._cashflow_path, cashflow)
        return saved

    @_one_at_a_time
    def update_cashflow_entry(self, entry_id: str, entry: CashflowEntryInput) -> CashflowEntry:
        cashflow = self.get_cashflow_data()
        financial = self.get_financial_data()
        index = next((index for index, existing in enumerate(cashflow.cashflowEntries) if existing.id == entry_id), None)
        if index is None:
            raise ValueError("Cash-flow entry does not exist")
        existing = cashflow.cashflowEntries[index]
        saved = self._resolve_cashflow_entry(
            entry_id,
            entry,
            cashflow,
            financial,
            existing.recurringInvestmentId,
            existing.scheduledFor,
        )
        cashflow.cashflowEntries[index] = saved
        self._write_json(self._cashflow_path, cashflow)
        return saved

    @_one_at_a_time
    def delete_cashflow_entry(self, entry_id: str) -> None:
        cashflow = self.get_cashflow_data()
        remaining_entries = [entry for entry in cashflow.cashflowEntries if entry.id != entry_id]
        if len(remaining_entries) == len(cashflow.cashflowEntries):
            raise ValueError("Cash-flow entry does not exist")
        cashflow.cashflowEntries = remaining_entries
        cashflow.recurringInvestmentOccurrences = [
            occurrence
            for occurrence in cashflow.recurringInvestmentOccurrences
            if occurrence.cashflowEntryId != entry_id
        ]
        self._write_json(self._cashflow_path, cashflow)

    @staticmethod
    def _scheduled_date(investment: RecurringInvestment, year: int, month: int) -> date:
        return date(year, month, min(investment.dayOfMonth, monthrange(year, month)[1]))

    @staticmethod
    def _has_outcome(cashflow: CashflowData, investment_id: str, scheduled_for: date) -> bool:
        """A plan has one outcome a month, also after its payment day has changed."""
        month = (scheduled_for.year, scheduled_for.month)
        return any(row.recurringInvestmentId == investment_id and (row.scheduledFor.year, row.scheduledFor.month) == month for row in cashflow.recurringInvestmentOccurrences)

    def _require_recurring_occurrence(
        self,
        cashflow: CashflowData,
        investment_id: str,
        scheduled_for: date,
    ) -> RecurringInvestment:
        investment = next((row for row in cashflow.recurringInvestments if row.id == investment_id), None)
        if investment is None:
            raise ValueError("Recurring investment does not exist")
        if scheduled_for != self._scheduled_date(investment, scheduled_for.year, scheduled_for.month):
            raise ValueError("Date is not a scheduled occurrence for this investment")
        if scheduled_for < investment.startDate or (investment.endDate is not None and scheduled_for > investment.endDate):
            raise ValueError("Date falls outside the recurring investment schedule")
        return investment

    @_one_at_a_time
    def create_recurring_savings(self, recurring: RecurringSavingsInput) -> RecurringSavingsResult:
        """Atomically create a plan, its first completed occurrence, and saving."""
        cashflow = self.get_cashflow_data()
        financial = self.get_financial_data()
        entry_input = recurring.entry
        holding = next((row for row in financial.holdings if row.id == entry_input.holdingId), None)
        if holding is None:
            raise ValueError("Unknown destination holding")
        if holding.profileId != entry_input.profileId and holding.beneficiaryProfileId != entry_input.profileId:
            raise ValueError("Destination holding is unrelated to the funding profile")
        expected_start = date(
            recurring.schedule.startDate.year,
            recurring.schedule.startDate.month,
            min(recurring.schedule.dayOfMonth, monthrange(recurring.schedule.startDate.year, recurring.schedule.startDate.month)[1]),
        )
        if recurring.schedule.startDate != expected_start:
            raise ValueError("Recurring investment start date must match its monthly payment day")

        investment = RecurringInvestment(
            id=str(uuid4()),
            profileId=entry_input.profileId,
            holdingId=entry_input.holdingId,
            amount=entry_input.amount,
            currency=entry_input.currency,
            dayOfMonth=recurring.schedule.dayOfMonth,
            startDate=recurring.schedule.startDate,
            endDate=recurring.schedule.endDate,
            status=RecurringInvestmentStatus.ACTIVE,
            comment=entry_input.comment.strip() if entry_input.comment else None,
        )
        entry = self._resolve_cashflow_entry(
            str(uuid4()),
            entry_input,
            cashflow,
            financial,
            investment.id,
            investment.startDate,
        )
        occurrence = RecurringInvestmentOccurrence(
            id=f"{investment.id}:{investment.startDate.isoformat()}",
            recurringInvestmentId=investment.id,
            scheduledFor=investment.startDate,
            expectedAmount=investment.amount,
            currency=investment.currency,
            status=RecurringInvestmentOccurrenceStatus.COMPLETED,
            cashflowEntryId=entry.id,
        )
        cashflow.recurringInvestments.append(investment)
        cashflow.recurringInvestmentOccurrences.append(occurrence)
        cashflow.cashflowEntries.append(entry)
        self._write_json(self._cashflow_path, cashflow)
        return RecurringSavingsResult(investment=investment, occurrence=occurrence, entry=entry)

    @_one_at_a_time
    def update_recurring_investment(self, investment_id: str, update: RecurringInvestmentUpdateInput) -> RecurringInvestment:
        cashflow = self.get_cashflow_data()
        index = next((index for index, row in enumerate(cashflow.recurringInvestments) if row.id == investment_id), None)
        if index is None:
            raise ValueError("Recurring investment does not exist")
        saved = RecurringInvestment(**{**cashflow.recurringInvestments[index].model_dump(), **update.model_dump()})
        cashflow.recurringInvestments[index] = saved
        self._write_json(self._cashflow_path, cashflow)
        return saved

    @_one_at_a_time
    def complete_recurring_investment(
        self,
        investment_id: str,
        scheduled_for: date,
        completion: RecurringInvestmentCompletionInput,
    ) -> RecurringInvestmentOccurrence:
        """Acknowledge one scheduled investment by creating its actual saving."""
        cashflow = self.get_cashflow_data()
        financial = self.get_financial_data()
        investment = self._require_recurring_occurrence(cashflow, investment_id, scheduled_for)
        if self._has_outcome(cashflow, investment_id, scheduled_for):
            raise ValueError("Recurring investment occurrence already has an outcome")
        entry_input = CashflowEntryInput(
            profileId=investment.profileId,
            date=completion.date,
            amount=completion.amount,
            currency=completion.currency,
            kind=CashflowKind.SAVINGS,
            holdingId=investment.holdingId,
            comment=completion.comment,
        )
        entry = self._resolve_cashflow_entry(str(uuid4()), entry_input, cashflow, financial, investment_id, scheduled_for)
        occurrence = RecurringInvestmentOccurrence(
            id=f"{investment_id}:{scheduled_for.isoformat()}",
            recurringInvestmentId=investment_id,
            scheduledFor=scheduled_for,
            expectedAmount=investment.amount,
            currency=investment.currency,
            status=RecurringInvestmentOccurrenceStatus.COMPLETED,
            cashflowEntryId=entry.id,
        )
        cashflow.cashflowEntries.append(entry)
        cashflow.recurringInvestmentOccurrences.append(occurrence)
        self._write_json(self._cashflow_path, cashflow)
        return occurrence

    @_one_at_a_time
    def skip_recurring_investment(
        self,
        investment_id: str,
        scheduled_for: date,
        skipped: RecurringInvestmentSkipInput,
    ) -> RecurringInvestmentOccurrence:
        """Persist an explicit skipped outcome without creating a cash-flow entry."""
        cashflow = self.get_cashflow_data()
        investment = self._require_recurring_occurrence(cashflow, investment_id, scheduled_for)
        if self._has_outcome(cashflow, investment_id, scheduled_for):
            raise ValueError("Recurring investment occurrence already has an outcome")
        occurrence = RecurringInvestmentOccurrence(
            id=f"{investment_id}:{scheduled_for.isoformat()}",
            recurringInvestmentId=investment_id,
            scheduledFor=scheduled_for,
            expectedAmount=investment.amount,
            currency=investment.currency,
            status=RecurringInvestmentOccurrenceStatus.SKIPPED,
            missedReason=skipped.reason.strip(),
        )
        cashflow.recurringInvestmentOccurrences.append(occurrence)
        self._write_json(self._cashflow_path, cashflow)
        return occurrence

    @_one_at_a_time
    def create_holding_mark(self, mark: HoldingMarkInput) -> HoldingMark:
        financial = self.get_financial_data()
        if not any(holding.id == mark.holdingId for holding in financial.holdings):
            raise ValueError("Unknown holding")
        saved = HoldingMark(id=str(uuid4()), holdingId=mark.holdingId, date=mark.date, amount=mark.amount, currency=mark.currency, comment=mark.comment.strip() if mark.comment else None)
        financial.holdingMarks = [existing for existing in financial.holdingMarks if not (existing.holdingId == mark.holdingId and existing.date == saved.date)]
        financial.holdingMarks.append(saved)
        self._write_json(self._financial_path, financial)
        return saved

    @_one_at_a_time
    def update_holding(self, holding_id: int, holding: HoldingUpdateInput) -> Holding:
        financial = self.get_financial_data()
        index = next((index for index, existing in enumerate(financial.holdings) if existing.id == holding_id), None)
        if index is None: raise ValueError("Holding does not exist")
        if holding.profileId not in {profile.id for profile in financial.profiles}: raise ValueError("Unknown holding profile")
        if holding.beneficiaryProfileId is not None and holding.beneficiaryProfileId not in {profile.id for profile in financial.profiles}: raise ValueError("Unknown beneficiary profile")
        if holding.assetTypeId not in {asset_type.id for asset_type in financial.assetTypes}: raise ValueError("Unknown asset type")
        existing_fields = financial.holdings[index].model_dump(exclude={"id"})
        saved = Holding(id=holding_id, **{**existing_fields, **holding.model_dump(exclude_unset=True)})
        financial.holdings[index] = saved
        self._write_json(self._financial_path, financial)
        return saved

    @_one_at_a_time
    def update_holding_mark(self, mark_id: str, mark: HoldingMarkInput) -> HoldingMark:
        financial = self.get_financial_data()
        index = next((index for index, existing in enumerate(financial.holdingMarks) if existing.id == mark_id), None)
        if index is None: raise ValueError("Holding mark does not exist")
        if not any(holding.id == mark.holdingId for holding in financial.holdings): raise ValueError("Unknown holding")
        existing = financial.holdingMarks[index].model_dump(exclude={"id"})
        saved = HoldingMark(id=mark_id, **{**existing, **mark.model_dump(exclude_unset=True)})
        financial.holdingMarks[index] = saved
        self._write_json(self._financial_path, financial)
        return saved

    @_one_at_a_time
    def replace_holding_marks(self, holding_id: int, marks: HoldingMarksReplaceInput) -> list[HoldingMark]:
        """Atomically replace every mark for one holding from a staged editor."""
        financial = self.get_financial_data()
        if not any(holding.id == holding_id for holding in financial.holdings):
            raise ValueError("Holding does not exist")
        existing_by_id = {mark.id: mark for mark in financial.holdingMarks}
        saved: list[HoldingMark] = []
        for row in marks.marks:
            if row.id is not None:
                existing = existing_by_id.get(row.id)
                if existing is None or existing.holdingId != holding_id:
                    raise ValueError(f"Unknown mark for holding: {row.id}")
            saved.append(HoldingMark(
                id=row.id or str(uuid4()),
                holdingId=holding_id,
                date=row.date,
                amount=row.amount,
                currency=row.currency,
                comment=row.comment.strip() if row.comment else None,
                cashflowProfileId=row.cashflowProfileId,
                cashflowMonth=row.cashflowMonth,
                cashflowDelta=row.cashflowDelta,
            ))
        saved.sort(key=lambda mark: mark.date)
        financial.holdingMarks = [mark for mark in financial.holdingMarks if mark.holdingId != holding_id] + saved
        self._write_json(self._financial_path, financial)
        return saved

    @_one_at_a_time
    def delete_holding_mark(self, mark_id: str) -> None:
        financial = self.get_financial_data()
        remaining = [mark for mark in financial.holdingMarks if mark.id != mark_id]
        if len(remaining) == len(financial.holdingMarks): raise ValueError("Holding mark does not exist")
        financial.holdingMarks = remaining
        self._write_json(self._financial_path, financial)

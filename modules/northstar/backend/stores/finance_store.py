"""Storage contract for the backend API."""

from __future__ import annotations

from datetime import date
from typing import Protocol

from backend.models import (
    CashflowData,
    CashflowCategory,
    CashflowEntry,
    CashflowEntryInput,
    CurrencyCode,
    FinancialData,
    HoldingMark,
    HoldingMarkInput,
    HoldingMarksReplaceInput,
    Holding,
    HoldingUpdateInput,
    Knobs,
    PlanningKnobsInput,
    RecurringInvestment,
    RecurringInvestmentCompletionInput,
    RecurringInvestmentOccurrence,
    RecurringInvestmentSkipInput,
    RecurringInvestmentUpdateInput,
    RecurringSavingsInput,
    RecurringSavingsResult,
)


class FinanceStore(Protocol):
    """Reads the two canonical North Star documents.

    A database-backed store will implement this same contract later, leaving
    Flask routes and browser consumers unchanged.
    """

    def get_financial_data(self) -> FinancialData: ...

    def update_planning_knobs(self, profile_id: int, knobs: PlanningKnobsInput) -> Knobs: ...

    def get_cashflow_data(self) -> CashflowData: ...

    def upsert_cashflow_mark(self, profile_id: int, month: str, holding_id: int, mark_date: date, delta_amount: float, currency: CurrencyCode) -> HoldingMark: ...

    def delete_cashflow_mark(self, profile_id: int, month: str) -> None: ...

    def get_expense_categories(self, profile_id: int) -> list[CashflowCategory]: ...

    def replace_expense_category_order(self, profile_id: int, category_ids: list[str]) -> list[CashflowCategory]: ...

    def get_profile_holdings(self, profile_id: int) -> list[Holding]: ...

    def replace_holding_order(self, profile_id: int, holding_ids: list[int]) -> list[Holding]: ...

    def create_cashflow_entry(self, entry: CashflowEntryInput) -> CashflowEntry: ...

    def create_cashflow_entries(self, entries: list[CashflowEntryInput]) -> list[CashflowEntry]: ...

    def update_cashflow_entry(self, entry_id: str, entry: CashflowEntryInput) -> CashflowEntry: ...

    def delete_cashflow_entry(self, entry_id: str) -> None: ...

    def create_recurring_savings(self, recurring: RecurringSavingsInput) -> RecurringSavingsResult: ...

    def update_recurring_investment(self, investment_id: str, update: RecurringInvestmentUpdateInput) -> RecurringInvestment: ...

    def complete_recurring_investment(self, investment_id: str, scheduled_for: date, completion: RecurringInvestmentCompletionInput) -> RecurringInvestmentOccurrence: ...

    def skip_recurring_investment(self, investment_id: str, scheduled_for: date, skipped: RecurringInvestmentSkipInput) -> RecurringInvestmentOccurrence: ...

    def create_holding_mark(self, mark: HoldingMarkInput) -> HoldingMark: ...

    def update_holding(self, holding_id: int, holding: HoldingUpdateInput) -> Holding: ...

    def update_holding_mark(self, mark_id: str, mark: HoldingMarkInput) -> HoldingMark: ...

    def replace_holding_marks(self, holding_id: int, marks: HoldingMarksReplaceInput) -> list[HoldingMark]: ...

    def delete_holding_mark(self, mark_id: str) -> None: ...

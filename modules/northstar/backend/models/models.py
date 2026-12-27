"""Canonical North Star data model and API write shapes.

These models define the backend contract independently of how data is stored.
The current FileFinanceStore persists them as JSON; a future database store
implements the same FinanceStore protocol and returns these same aggregates.
"""

from __future__ import annotations

from datetime import date
from enum import StrEnum

from pydantic import BaseModel, ConfigDict, Field, model_validator


class NorthStarModel(BaseModel):
    """Base model that preserves the existing camelCase JSON document format."""

    model_config = ConfigDict(extra="forbid", allow_inf_nan=False)


class CashflowKind(StrEnum):
    """The direction a cashflow event takes: income, expense, or savings."""

    INCOME = "income"
    EXPENSE = "expense"
    SAVINGS = "savings"


class RecurringInvestmentStatus(StrEnum):
    """Whether a recurring investment plan should create future expectations."""

    ACTIVE = "active"
    PAUSED = "paused"
    ENDED = "ended"


class RecurringInvestmentOccurrenceStatus(StrEnum):
    """The recorded outcome of one scheduled monthly investment."""

    COMPLETED = "completed"
    SKIPPED = "skipped"


class CurrencyCode(StrEnum):
    """A currency North Star currently accepts for stored monetary values."""

    GBP = "GBP"
    USD = "USD"
    INR = "INR"
    AED = "AED"
    HKD = "HKD"


class Meta(NorthStarModel):
    """Document-level facts shared by the financial dataset."""

    currency: CurrencyCode


class FireKnobs(NorthStarModel):
    """Financial-independence planning assumptions."""

    target: float = Field(ge=0)
    multiple: float = Field(gt=0)
    annualSpending: float = Field(ge=0)
    inflationPercent: float = Field(ge=0)
    monthlySpendingBaseline: float = Field(ge=0)
    liabilities: float = Field(ge=0)

    @model_validator(mode="after")
    def validate_target(self) -> "FireKnobs":
        expected_target = round(self.annualSpending * self.multiple, 2)
        if abs(self.target - expected_target) > 0.01:
            raise ValueError("FIRE target must equal annual spending multiplied by the FIRE multiple")
        return self


class CashflowKnobs(NorthStarModel):
    """Income and savings-rate planning assumptions."""

    postTaxAnnualIncome: float = Field(ge=0)
    investmentRate: float = Field(ge=0, le=1)


class Scenario(NorthStarModel):
    """One set of growth assumptions for a financial projection."""

    id: str = Field(min_length=1)
    label: str = Field(min_length=1)
    equityGrowth: float
    incomeGrowth: float


class Knobs(NorthStarModel):
    """One profile's planning assumptions and projection scenarios."""

    profileId: int = Field(gt=0)
    currency: CurrencyCode
    fire: FireKnobs
    cashflow: CashflowKnobs
    scenarios: list[Scenario]


class PlanningKnobsInput(NorthStarModel):
    """Editable planning assumptions; forecast presets remain separate."""

    currency: CurrencyCode
    fire: FireKnobs
    cashflow: CashflowKnobs


class AssetType(NorthStarModel):
    """A broad holding classification such as equity, cash, or bond."""

    id: str = Field(min_length=1)
    label: str = Field(min_length=1)
    colour: str | None = None


class Profile(NorthStarModel):
    """An ownership context, currently Personal or Family."""

    id: int = Field(gt=0)
    label: str = Field(min_length=1)
    status: str = Field(min_length=1)
    note: str | None = None


class Holding(NorthStarModel):
    """One account or investment whose value is tracked over time."""

    id: int = Field(gt=0)
    label: str = Field(min_length=1)
    profileId: int = Field(gt=0)
    beneficiaryProfileId: int | None = Field(default=None, gt=0)
    assetTypeId: str = Field(min_length=1)
    accountHolder: str = Field(min_length=1)
    accessibleNow: bool
    isPension: bool = False
    costBasis: float | None = Field(default=None, ge=0)
    costBasisCurrency: CurrencyCode | None = None

    @model_validator(mode="after")
    def validate_cost_basis(self) -> "Holding":
        if (self.costBasis is None) != (self.costBasisCurrency is None):
            raise ValueError("Cost basis requires both an amount and currency")
        return self


class HoldingMark(NorthStarModel):
    """The recorded value of one holding on one date."""

    id: str = Field(min_length=1)
    date: date
    holdingId: int = Field(gt=0)
    amount: float = Field(ge=0)
    currency: CurrencyCode
    comment: str | None = None
    cashflowProfileId: int | None = Field(default=None, gt=0)
    cashflowMonth: str | None = Field(default=None, pattern=r"^\d{4}-(0[1-9]|1[0-2])$")
    cashflowDelta: float | None = None

    @model_validator(mode="after")
    def validate_cashflow_source(self) -> "HoldingMark":
        fields = (self.cashflowProfileId, self.cashflowMonth, self.cashflowDelta)
        if any(value is None for value in fields) and any(value is not None for value in fields):
            raise ValueError("Cash-flow marks require a profile, month, and applied amount")
        if self.cashflowMonth and self.date.strftime("%Y-%m") != self.cashflowMonth:
            raise ValueError("Cash-flow mark date must be in its assigned month")
        return self


class FinancialData(NorthStarModel):
    """The complete wealth-side document: holdings, values, and planning data."""

    meta: Meta
    knobs: list[Knobs]
    assetTypes: list[AssetType]
    profiles: list[Profile]
    holdings: list[Holding]
    holdingMarks: list[HoldingMark]

    @model_validator(mode="after")
    def validate_profile_knobs(self) -> "FinancialData":
        profile_ids = {profile.id for profile in self.profiles}
        knob_profile_ids = [knobs.profileId for knobs in self.knobs]
        if len(knob_profile_ids) != len(set(knob_profile_ids)):
            raise ValueError("Each profile may only have one planning configuration")
        if set(knob_profile_ids) != profile_ids:
            raise ValueError("Every profile requires one planning configuration")
        cashflow_keys = [(mark.cashflowProfileId, mark.cashflowMonth) for mark in self.holdingMarks if mark.cashflowMonth is not None]
        if len(cashflow_keys) != len(set(cashflow_keys)):
            raise ValueError("Each profile may only have one cash-flow mark per month")
        return self


class CashflowCategory(NorthStarModel):
    """A reporting classification for income, expenses, or savings."""

    id: str = Field(min_length=1)
    label: str = Field(min_length=1)
    kind: CashflowKind
    colour: str | None = None


class ProfileCategoryOrder(NorthStarModel):
    """One profile's persisted sort rank for an expense category."""

    profileId: int = Field(gt=0)
    categoryId: str = Field(min_length=1)
    sortOrder: int = Field(ge=0)


class ProfileCategoryOrderData(NorthStarModel):
    """File-backed rows equivalent to the future profile/category join table."""

    profileCategoryOrders: list[ProfileCategoryOrder] = Field(default_factory=list)

    @model_validator(mode="after")
    def validate_unique_order_rows(self) -> "ProfileCategoryOrderData":
        category_keys = [(row.profileId, row.categoryId) for row in self.profileCategoryOrders]
        order_keys = [(row.profileId, row.sortOrder) for row in self.profileCategoryOrders]
        if len(category_keys) != len(set(category_keys)):
            raise ValueError("A category may only appear once in each profile's ordering")
        if len(order_keys) != len(set(order_keys)):
            raise ValueError("A sort order may only appear once in each profile's ordering")
        return self


class ExpenseCategoryOrderInput(NorthStarModel):
    """Complete visible expense-category ordering submitted by one profile."""

    categoryIds: list[str] = Field(max_length=1000)

    @model_validator(mode="after")
    def validate_unique_category_ids(self) -> "ExpenseCategoryOrderInput":
        if len(self.categoryIds) != len(set(self.categoryIds)):
            raise ValueError("Expense category order contains duplicate IDs")
        return self


class ProfileHoldingOrder(NorthStarModel):
    """One profile's persisted sort rank for a visible holding."""

    profileId: int = Field(gt=0)
    holdingId: int = Field(gt=0)
    sortOrder: int = Field(ge=0)


class ProfileHoldingOrderData(NorthStarModel):
    """File-backed rows equivalent to the future profile/holding ordering table."""

    profileHoldingOrders: list[ProfileHoldingOrder] = Field(default_factory=list)

    @model_validator(mode="after")
    def validate_unique_order_rows(self) -> "ProfileHoldingOrderData":
        holding_keys = [(row.profileId, row.holdingId) for row in self.profileHoldingOrders]
        order_keys = [(row.profileId, row.sortOrder) for row in self.profileHoldingOrders]
        if len(holding_keys) != len(set(holding_keys)):
            raise ValueError("A holding may only appear once in each profile's ordering")
        if len(order_keys) != len(set(order_keys)):
            raise ValueError("A sort order may only appear once in each profile's holding ordering")
        return self


class HoldingOrderInput(NorthStarModel):
    """Complete visible holding ordering submitted by one profile."""

    holdingIds: list[int] = Field(max_length=1000)

    @model_validator(mode="after")
    def validate_unique_holding_ids(self) -> "HoldingOrderInput":
        if len(self.holdingIds) != len(set(self.holdingIds)):
            raise ValueError("Holding order contains duplicate IDs")
        return self


class CashflowEntry(NorthStarModel):
    """One dated income, expense, or saving event."""

    id: str = Field(min_length=1)
    profileId: int = Field(gt=0)
    date: date
    amount: float = Field(gt=0)
    currency: CurrencyCode
    kind: CashflowKind
    categoryId: str = Field(min_length=1)
    holdingId: int | None = Field(default=None, gt=0)
    recurringInvestmentId: str | None = Field(default=None, min_length=1)
    scheduledFor: date | None = None
    comment: str | None = None

    @model_validator(mode="after")
    def validate_destination(self) -> "CashflowEntry":
        if self.kind is CashflowKind.SAVINGS and self.holdingId is None:
            raise ValueError("Savings entries require a destination holding")
        if self.kind is not CashflowKind.SAVINGS and self.holdingId is not None:
            raise ValueError("Only savings entries may reference a holding")
        if self.kind is not CashflowKind.SAVINGS and (self.recurringInvestmentId is not None or self.scheduledFor is not None):
            raise ValueError("Only savings entries may satisfy recurring investments")
        if (self.recurringInvestmentId is None) != (self.scheduledFor is None):
            raise ValueError("Recurring investment links require both an investment ID and scheduled date")
        return self


class RecurringInvestment(NorthStarModel):
    """A monthly savings instruction targeting one holding."""

    id: str = Field(min_length=1)
    profileId: int = Field(gt=0)
    holdingId: int = Field(gt=0)
    amount: float = Field(gt=0)
    currency: CurrencyCode
    dayOfMonth: int = Field(ge=1, le=31)
    startDate: date
    endDate: date | None = None
    status: RecurringInvestmentStatus = RecurringInvestmentStatus.ACTIVE
    comment: str | None = None

    @model_validator(mode="after")
    def validate_schedule(self) -> "RecurringInvestment":
        if self.endDate is not None and self.endDate < self.startDate:
            raise ValueError("Recurring investment end date cannot precede its start date")
        return self


class RecurringInvestmentOccurrence(NorthStarModel):
    """A persisted completion or skip decision for one scheduled occurrence."""

    id: str = Field(min_length=1)
    recurringInvestmentId: str = Field(min_length=1)
    scheduledFor: date
    expectedAmount: float = Field(gt=0)
    currency: CurrencyCode
    status: RecurringInvestmentOccurrenceStatus
    cashflowEntryId: str | None = Field(default=None, min_length=1)
    missedReason: str | None = Field(default=None, max_length=240)

    @model_validator(mode="after")
    def validate_outcome(self) -> "RecurringInvestmentOccurrence":
        if self.status is RecurringInvestmentOccurrenceStatus.COMPLETED and self.cashflowEntryId is None:
            raise ValueError("Completed recurring investments require a cash-flow entry")
        if self.status is RecurringInvestmentOccurrenceStatus.SKIPPED and not self.missedReason:
            raise ValueError("Skipped recurring investments require a reason")
        if self.status is RecurringInvestmentOccurrenceStatus.COMPLETED and self.missedReason is not None:
            raise ValueError("Completed recurring investments cannot have a missed reason")
        if self.status is RecurringInvestmentOccurrenceStatus.SKIPPED and self.cashflowEntryId is not None:
            raise ValueError("Skipped recurring investments cannot have a cash-flow entry")
        return self


class CashflowMarkInput(NorthStarModel):
    holdingId: int = Field(gt=0)
    markDate: date


class CashflowData(NorthStarModel):
    """The complete cashflow document: its categories and recorded events."""

    cashflowCategories: list[CashflowCategory]
    cashflowEntries: list[CashflowEntry]
    recurringInvestments: list[RecurringInvestment] = Field(default_factory=list)
    recurringInvestmentOccurrences: list[RecurringInvestmentOccurrence] = Field(default_factory=list)


class CashflowImportResult(NorthStarModel):
    """The cashflow entries successfully created from one spreadsheet upload."""

    entries: list[CashflowEntry]


class CashflowEntryInput(NorthStarModel):
    """Payload accepted when creating one income, expense, or saving entry."""

    profileId: int = Field(gt=0)
    date: date
    amount: float = Field(gt=0)
    currency: CurrencyCode
    kind: CashflowKind
    categoryId: str | None = None
    newCategoryLabel: str | None = Field(default=None, min_length=1, max_length=80)
    holdingId: int | None = Field(default=None, gt=0)
    comment: str | None = Field(default=None, max_length=240)

    @model_validator(mode="after")
    def validate_destination_and_category(self) -> "CashflowEntryInput":
        if self.kind is CashflowKind.SAVINGS and self.holdingId is None:
            raise ValueError("Savings entries require a destination holding")
        if self.kind is not CashflowKind.SAVINGS and self.holdingId is not None:
            raise ValueError("Only savings entries may reference a holding")
        if self.kind is not CashflowKind.SAVINGS and not self.categoryId and not self.newCategoryLabel:
            raise ValueError("Choose an existing category or enter a new one")
        return self


class RecurringInvestmentScheduleInput(NorthStarModel):
    """Monthly recurrence settings supplied alongside the first saving."""

    startDate: date
    endDate: date | None = None
    dayOfMonth: int = Field(ge=1, le=31)

    @model_validator(mode="after")
    def validate_dates(self) -> "RecurringInvestmentScheduleInput":
        if self.endDate is not None and self.endDate < self.startDate:
            raise ValueError("Recurring investment end date cannot precede its start date")
        return self


class RecurringSavingsInput(NorthStarModel):
    """An actual saving plus the monthly plan it establishes."""

    entry: CashflowEntryInput
    schedule: RecurringInvestmentScheduleInput

    @model_validator(mode="after")
    def validate_saving(self) -> "RecurringSavingsInput":
        if self.entry.kind is not CashflowKind.SAVINGS:
            raise ValueError("Recurring investments must begin with a savings entry")
        return self


class RecurringSavingsResult(NorthStarModel):
    """The plan, first occurrence, and actual saving created atomically."""

    investment: RecurringInvestment
    occurrence: RecurringInvestmentOccurrence
    entry: CashflowEntry


class RecurringInvestmentCompletionInput(NorthStarModel):
    """Actual details supplied when acknowledging a scheduled investment."""

    date: date
    amount: float = Field(gt=0)
    currency: CurrencyCode
    comment: str | None = Field(default=None, max_length=240)


class RecurringInvestmentSkipInput(NorthStarModel):
    """Reason supplied when explicitly skipping a scheduled investment."""

    reason: str = Field(min_length=1, max_length=240)


class RecurringInvestmentUpdateInput(NorthStarModel):
    """The parts of a monthly plan that can change. A last date in the past stops it."""

    amount: float = Field(gt=0)
    dayOfMonth: int = Field(ge=1, le=31)
    endDate: date | None = None


class BulkCashflowEntryInput(NorthStarModel):
    """A reviewed batch of cashflow entries ready to persist atomically."""

    entries: list[CashflowEntryInput] = Field(min_length=1)

class HoldingMarkInput(NorthStarModel):
    """Payload accepted when recording a holding's mark-to-market value."""

    holdingId: int = Field(gt=0)
    date: date
    amount: float = Field(ge=0)
    currency: CurrencyCode
    comment: str | None = Field(default=None, max_length=240)


class HoldingMarkRowInput(NorthStarModel):
    """One existing or newly staged row in the holding-mark editor."""

    id: str | None = Field(default=None, min_length=1)
    date: date
    amount: float = Field(ge=0)
    currency: CurrencyCode
    comment: str | None = Field(default=None, max_length=240)
    cashflowProfileId: int | None = Field(default=None, gt=0)
    cashflowMonth: str | None = Field(default=None, pattern=r"^\d{4}-(0[1-9]|1[0-2])$")
    cashflowDelta: float | None = None


class HoldingMarksReplaceInput(NorthStarModel):
    """The complete set of marks committed for one holding."""

    marks: list[HoldingMarkRowInput]

    @model_validator(mode="after")
    def validate_unique_rows(self) -> "HoldingMarksReplaceInput":
        mark_ids = [mark.id for mark in self.marks if mark.id is not None]
        mark_dates = [mark.date for mark in self.marks]
        if len(mark_ids) != len(set(mark_ids)):
            raise ValueError("Holding marks contain duplicate IDs")
        if len(mark_dates) != len(set(mark_dates)):
            raise ValueError("A holding may only have one mark on each date")
        return self


class ExchangeRate(NorthStarModel):
    """One current or historical quote returned by the exchange-rate provider."""

    date: date
    base: CurrencyCode
    quote: CurrencyCode
    rate: float = Field(gt=0)


class ExchangeRates(NorthStarModel):
    """Supported exchange rates for one base currency on one effective date."""

    base: CurrencyCode
    date: date
    rates: dict[CurrencyCode, float]


class HoldingUpdateInput(NorthStarModel):
    """Editable fields for an existing holding."""

    label: str = Field(min_length=1, max_length=200)
    profileId: int = Field(gt=0)
    beneficiaryProfileId: int | None = Field(default=None, gt=0)
    assetTypeId: str = Field(min_length=1)
    accountHolder: str = Field(min_length=1, max_length=200)
    accessibleNow: bool
    isPension: bool = False
    costBasis: float | None = Field(default=None, ge=0)
    costBasisCurrency: CurrencyCode | None = None

    @model_validator(mode="after")
    def validate_cost_basis(self) -> "HoldingUpdateInput":
        if (self.costBasis is None) != (self.costBasisCurrency is None):
            raise ValueError("Cost basis requires both an amount and currency")
        return self

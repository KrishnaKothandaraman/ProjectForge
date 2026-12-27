"""Endpoint tests for the local North Star API."""

from __future__ import annotations

import json
import tempfile
import unittest
from datetime import date
from pathlib import Path

from backend.app import create_app
from backend.models import CurrencyCode, ExchangeRates
from backend.stores.file_finance_store import FileFinanceStore


def write_fixture_documents(data_dir: Path) -> None:
    """Create the smallest valid document pair the file store can operate on."""
    financial_data = {
        "meta": {"currency": "GBP"},
        "knobs": [
            {
                "profileId": 1,
                "currency": "GBP",
                "fire": {"target": 1_000_000, "multiple": 25, "annualSpending": 40_000, "inflationPercent": 2, "monthlySpendingBaseline": 3_333, "liabilities": 0},
                "cashflow": {"postTaxAnnualIncome": 80_000, "investmentRate": 0.4},
                "scenarios": [{"id": "expected", "label": "Expected", "equityGrowth": 5, "incomeGrowth": 2}],
            },
            {
                "profileId": 2,
                "currency": "INR",
                "fire": {"target": 20_000_000, "multiple": 25, "annualSpending": 800_000, "inflationPercent": 2, "monthlySpendingBaseline": 66_666.67, "liabilities": 0},
                "cashflow": {"postTaxAnnualIncome": 0, "investmentRate": 0},
                "scenarios": [{"id": "expected", "label": "Expected", "equityGrowth": 5, "incomeGrowth": 2}],
            },
        ],
        "assetTypes": [{"id": "cash", "label": "Cash"}],
        "profiles": [
            {"id": 1, "label": "Personal", "status": "Active"},
            {"id": 2, "label": "Family", "status": "Separate"},
        ],
        "holdings": [
            {"id": 101, "label": "Brokerage", "profileId": 1, "assetTypeId": "cash", "accountHolder": "User", "accessibleNow": True, "costBasis": 400, "costBasisCurrency": "GBP"},
            {"id": 102, "label": "Pension", "profileId": 1, "assetTypeId": "cash", "accountHolder": "User", "accessibleNow": False, "isPension": True},
        ],
        "holdingMarks": [{"id": "existing-mark", "holdingId": 101, "date": "2026-09-01", "amount": 500, "currency": "GBP"}],
    }
    cashflow_data = {
        "cashflowCategories": [
            {"id": "income-salary", "label": "Salary", "kind": "income"},
            {"id": "expense-food", "label": "Food", "kind": "expense", "colour": "#5de0b2"},
            {"id": "expense-rent", "label": "Rent", "kind": "expense", "colour": "#8cb7ff"},
            {"id": "expense-travel", "label": "Travel", "kind": "expense", "colour": "#ffc069"},
        ],
        "cashflowEntries": [
            {"id": "existing-entry", "profileId": 1, "date": "2026-09-01", "amount": 12.5, "currency": "GBP", "kind": "expense", "categoryId": "expense-food", "holdingId": None, "comment": "Lunch"},
        ],
    }
    (data_dir / "financialData.json").write_text(json.dumps(financial_data), encoding="utf-8")
    (data_dir / "cashflowData.json").write_text(json.dumps(cashflow_data), encoding="utf-8")


class StubExchangeRateProvider:
    def __init__(self) -> None:
        self.requested_bases: list[CurrencyCode] = []
        self.requested_dates: list[date | None] = []

    def get_rates(self, base: CurrencyCode, rate_date: date | None = None) -> ExchangeRates:
        self.requested_bases.append(base)
        self.requested_dates.append(rate_date)
        usd_rates = {
            CurrencyCode.GBP: 0.75,
            CurrencyCode.USD: 1.0,
            CurrencyCode.INR: 83.0,
            CurrencyCode.AED: 3.6725,
            CurrencyCode.HKD: 7.8,
        }
        rates = {currency: rate / usd_rates[base] for currency, rate in usd_rates.items()}
        return ExchangeRates(base=base, date=rate_date or date(2026, 10, 24), rates=rates)


class BackendApiTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary_directory = tempfile.TemporaryDirectory()
        self.data_dir = Path(self.temporary_directory.name)
        write_fixture_documents(self.data_dir)
        self.store = FileFinanceStore(self.data_dir)
        self.rate_provider = StubExchangeRateProvider()
        self.client = create_app(self.store, self.rate_provider).test_client()

    def tearDown(self) -> None:
        self.temporary_directory.cleanup()

    def test_monthly_allocation_can_be_saved_reassigned_and_cleared(self) -> None:
        path = "/api/profiles/1/cashflow-marks/2026-09"
        created = self.client.put(path, json={"holdingId": 101, "markDate": "2026-09-30"})
        self.assertEqual(created.status_code, 200)
        self.assertEqual(created.json["holdingId"], 101)
        self.assertEqual(created.json["cashflowDelta"], -12.5)
        self.assertEqual(created.json["cashflowMonth"], "2026-09")
        self.assertEqual(created.json["cashflowProfileId"], 1)
        first_mark = next(mark for mark in self.store.get_financial_data().holdingMarks if mark.id == created.json["id"])
        self.assertEqual(first_mark.amount, 487.5)
        self.assertEqual(first_mark.date.isoformat(), "2026-09-30")
        self.client.post("/api/holding-marks", json={"holdingId": 102, "date": "2026-09-01", "amount": 100, "currency": "GBP"})
        reassigned = self.client.put(path, json={"holdingId": 102, "markDate": "2026-09-30"})
        self.assertEqual(reassigned.status_code, 200)
        self.assertNotIn("monthlyAllocations", self.client.get("/api/cashflow-data").json)
        marks = self.store.get_financial_data().holdingMarks
        self.assertFalse(any(mark.holdingId == 101 and mark.date.isoformat() == "2026-09-30" for mark in marks))
        self.assertEqual(next(mark.amount for mark in marks if mark.id == reassigned.json["id"]), 87.5)
        self.assertEqual(self.client.delete(path).status_code, 204)
        self.assertFalse(any(mark.id == reassigned.json["id"] for mark in self.store.get_financial_data().holdingMarks))

    def test_monthly_allocation_rejects_other_profiles_holdings_and_bad_months(self) -> None:
        self.assertEqual(self.client.put("/api/profiles/2/cashflow-marks/2026-09", json={"holdingId": 101, "markDate": "2026-09-30"}).status_code, 400)
        self.assertEqual(self.client.put("/api/profiles/1/cashflow-marks/2026-13", json={"holdingId": 101, "markDate": "2026-09-30"}).status_code, 400)
        self.assertFalse(any(mark.cashflowMonth for mark in self.store.get_financial_data().holdingMarks))

    def test_monthly_allocation_does_not_overwrite_a_recorded_mark(self) -> None:
        response = self.client.put("/api/profiles/1/cashflow-marks/2026-09", json={"holdingId": 101, "markDate": "2026-09-01"})

        self.assertEqual(response.status_code, 400)
        self.assertIn("already exists", response.json["error"])
        self.assertEqual(self.store.get_financial_data().holdingMarks[0].amount, 500)

    def test_get_financial_data_returns_the_financial_document(self) -> None:
        response = self.client.get("/api/financial-data")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["meta"], {"currency": "GBP"})
        self.assertEqual(response.json["holdings"][0]["id"], 101)

    def test_put_planning_knobs_updates_assumptions_and_preserves_scenarios(self) -> None:
        response = self.client.put("/api/profiles/1/planning-knobs", json={
            "currency": "USD",
            "fire": {
                "target": 1_250_000,
                "multiple": 25,
                "annualSpending": 50_000,
                "inflationPercent": 2.5,
                "monthlySpendingBaseline": 4_000,
                "liabilities": 12_000,
            },
            "cashflow": {
                "postTaxAnnualIncome": 95_000,
                "investmentRate": 0.55,
            },
        })

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["fire"]["target"], 1_250_000)
        self.assertEqual(response.json["currency"], "USD")
        self.assertEqual(response.json["cashflow"]["investmentRate"], 0.55)
        persisted = self.store.get_financial_data().knobs
        personal = next(knobs for knobs in persisted if knobs.profileId == 1)
        family = next(knobs for knobs in persisted if knobs.profileId == 2)
        self.assertEqual(personal.fire.liabilities, 12_000)
        self.assertEqual(personal.currency, CurrencyCode.USD)
        self.assertEqual(personal.scenarios[0].id, "expected")
        self.assertEqual(family.fire.target, 20_000_000)
        self.assertEqual(family.currency, CurrencyCode.INR)

    def test_put_planning_knobs_rejects_an_invalid_investment_rate(self) -> None:
        response = self.client.put("/api/profiles/1/planning-knobs", json={
            "currency": "GBP",
            "fire": {
                "target": 1_250_000,
                "multiple": 25,
                "annualSpending": 50_000,
                "inflationPercent": 2.5,
                "monthlySpendingBaseline": 4_000,
                "liabilities": 0,
            },
            "cashflow": {
                "postTaxAnnualIncome": 95_000,
                "investmentRate": 1.1,
            },
        })

        self.assertEqual(response.status_code, 400)
        self.assertIn("less than or equal to 1", response.json["error"])

    def test_put_planning_knobs_rejects_a_target_that_disagrees_with_the_multiple(self) -> None:
        response = self.client.put("/api/profiles/1/planning-knobs", json={
            "currency": "GBP",
            "fire": {
                "target": 1_500_000,
                "multiple": 25,
                "annualSpending": 50_000,
                "inflationPercent": 2.5,
                "monthlySpendingBaseline": 4_000,
                "liabilities": 0,
            },
            "cashflow": {
                "postTaxAnnualIncome": 95_000,
                "investmentRate": 0.5,
            },
        })

        self.assertEqual(response.status_code, 400)
        self.assertIn("FIRE target must equal annual spending", response.json["error"])

    def test_put_planning_knobs_rejects_an_unknown_profile(self) -> None:
        response = self.client.put("/api/profiles/999/planning-knobs", json={
            "currency": "GBP",
            "fire": {
                "target": 1_250_000,
                "multiple": 25,
                "annualSpending": 50_000,
                "inflationPercent": 2.5,
                "monthlySpendingBaseline": 4_000,
                "liabilities": 0,
            },
            "cashflow": {
                "postTaxAnnualIncome": 95_000,
                "investmentRate": 0.5,
            },
        })

        self.assertEqual(response.status_code, 400)
        self.assertEqual(response.json, {"error": "Profile does not exist"})

    def test_get_cashflow_data_returns_the_cashflow_document(self) -> None:
        response = self.client.get("/api/cashflow-data")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["cashflowEntries"][0]["id"], "existing-entry")
        self.assertEqual(response.json["cashflowCategories"][1]["id"], "expense-food")

    def test_get_expense_categories_defaults_to_document_order(self) -> None:
        response = self.client.get("/api/profiles/1/expense-categories")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(
            [category["id"] for category in response.json],
            ["expense-food", "expense-rent", "expense-travel"],
        )

    def test_put_expense_category_order_persists_and_returns_the_ordered_categories(self) -> None:
        response = self.client.put("/api/profiles/1/expense-categories/order", json={
            "categoryIds": ["expense-travel", "expense-food"],
        })

        self.assertEqual(response.status_code, 200)
        self.assertEqual(
            [category["id"] for category in response.json],
            ["expense-travel", "expense-food", "expense-rent"],
        )
        self.assertEqual(
            [category.id for category in self.store.get_expense_categories(1)],
            ["expense-travel", "expense-food", "expense-rent"],
        )

        persisted = json.loads((self.data_dir / "profileCategoryOrder.json").read_text(encoding="utf-8"))
        self.assertEqual(persisted["profileCategoryOrders"], [
            {"profileId": 1, "categoryId": "expense-travel", "sortOrder": 0},
            {"profileId": 1, "categoryId": "expense-food", "sortOrder": 1},
        ])

    def test_put_expense_category_order_rejects_duplicate_or_non_expense_ids(self) -> None:
        duplicate = self.client.put("/api/profiles/1/expense-categories/order", json={
            "categoryIds": ["expense-food", "expense-food"],
        })
        non_expense = self.client.put("/api/profiles/1/expense-categories/order", json={
            "categoryIds": ["income-salary"],
        })

        self.assertEqual(duplicate.status_code, 400)
        self.assertIn("duplicate IDs", duplicate.json["error"])
        self.assertEqual(non_expense.status_code, 400)
        self.assertEqual(non_expense.json, {"error": "Unknown expense category: income-salary"})

    def test_new_expense_category_is_appended_after_the_saved_order(self) -> None:
        self.client.put("/api/profiles/1/expense-categories/order", json={
            "categoryIds": ["expense-rent", "expense-food", "expense-travel"],
        })
        created = self.client.post("/api/cashflow-entries", json={
            "profileId": 1,
            "date": "2026-09-21",
            "amount": 28.75,
            "currency": "GBP",
            "kind": "expense",
            "newCategoryLabel": "Books",
        })

        self.assertEqual(created.status_code, 201)
        ordered = self.client.get("/api/profiles/1/expense-categories")
        self.assertEqual(
            [category["id"] for category in ordered.json],
            ["expense-rent", "expense-food", "expense-travel", "expense-books"],
        )

    def test_deleted_category_order_rows_are_ignored_without_renumbering(self) -> None:
        (self.data_dir / "profileCategoryOrder.json").write_text(json.dumps({
            "profileCategoryOrders": [
                {"profileId": 1, "categoryId": "expense-deleted", "sortOrder": 0},
                {"profileId": 1, "categoryId": "expense-rent", "sortOrder": 8},
            ],
        }), encoding="utf-8")

        ordered = self.store.get_expense_categories(1)

        self.assertEqual(
            [category.id for category in ordered],
            ["expense-rent", "expense-food", "expense-travel"],
        )

    def test_get_profile_holdings_defaults_to_document_order(self) -> None:
        response = self.client.get("/api/profiles/1/holdings")

        self.assertEqual(response.status_code, 200)
        self.assertEqual([holding["id"] for holding in response.json], [101, 102])

    def test_patch_holding_preserves_cost_basis_when_not_supplied(self) -> None:
        response = self.client.patch("/api/holdings/101", json={
            "label": "Brokerage account", "profileId": 1, "assetTypeId": "cash",
            "accountHolder": "User", "accessibleNow": True,
        })

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["costBasis"], 400)
        self.assertEqual(response.json["costBasisCurrency"], "GBP")
        self.assertEqual(self.store.get_financial_data().holdings[0].costBasis, 400)

    def test_patch_holding_updates_pension_classification(self) -> None:
        response = self.client.patch("/api/holdings/102", json={
            "label": "Pension", "profileId": 1, "assetTypeId": "cash",
            "accountHolder": "User", "accessibleNow": False, "isPension": False,
        })

        self.assertEqual(response.status_code, 200)
        self.assertFalse(response.json["isPension"])
        self.assertFalse(self.store.get_financial_data().holdings[1].isPension)

    def test_put_holding_order_persists_for_the_profile(self) -> None:
        response = self.client.put("/api/profiles/1/holdings/order", json={
            "holdingIds": [102, 101],
        })

        self.assertEqual(response.status_code, 200)
        self.assertEqual([holding["id"] for holding in response.json], [102, 101])
        self.assertEqual([holding.id for holding in self.store.get_profile_holdings(1)], [102, 101])
        persisted = json.loads((self.data_dir / "profileHoldingOrder.json").read_text(encoding="utf-8"))
        self.assertEqual(persisted["profileHoldingOrders"], [
            {"profileId": 1, "holdingId": 102, "sortOrder": 0},
            {"profileId": 1, "holdingId": 101, "sortOrder": 1},
        ])

    def test_put_holding_order_rejects_duplicate_or_unrelated_ids(self) -> None:
        duplicate = self.client.put("/api/profiles/1/holdings/order", json={
            "holdingIds": [101, 101],
        })
        unknown = self.client.put("/api/profiles/1/holdings/order", json={
            "holdingIds": [999],
        })

        self.assertEqual(duplicate.status_code, 400)
        self.assertIn("duplicate IDs", duplicate.json["error"])
        self.assertEqual(unknown.status_code, 400)
        self.assertEqual(unknown.json, {"error": "Unknown holding for profile: 999"})

    def test_get_exchange_rates_returns_supported_quotes_for_the_base(self) -> None:
        response = self.client.get("/api/exchange-rates?base=usd")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["base"], "USD")
        self.assertEqual(response.json["rates"]["GBP"], 0.75)
        self.assertEqual(self.rate_provider.requested_bases, [CurrencyCode.USD])
        self.assertEqual(self.rate_provider.requested_dates, [None])

    def test_get_exchange_rates_accepts_a_historical_date(self) -> None:
        response = self.client.get("/api/exchange-rates?base=gbp&date=2026-01-20")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["date"], "2026-01-20")
        self.assertEqual(self.rate_provider.requested_bases, [CurrencyCode.GBP])
        self.assertEqual(self.rate_provider.requested_dates, [date(2026, 1, 20)])

    def test_get_exchange_rates_rejects_an_invalid_historical_date(self) -> None:
        response = self.client.get("/api/exchange-rates?base=gbp&date=yesterday-ish")

        self.assertEqual(response.status_code, 400)
        self.assertIn("Invalid exchange-rate request", response.json["error"])

    def test_post_cashflow_entry_creates_and_persists_a_new_category(self) -> None:
        response = self.client.post("/api/cashflow-entries", json={
            "profileId": 1,
            "date": "2026-09-21",
            "amount": 28.75,
            "currency": "USD",
            "kind": "expense",
            "newCategoryLabel": "Books",
            "comment": "  New release  ",
        })

        self.assertEqual(response.status_code, 201)
        self.assertTrue(response.json["id"])
        self.assertEqual(response.json["categoryId"], "expense-books")
        self.assertEqual(response.json["comment"], "New release")
        persisted = self.store.get_cashflow_data()
        self.assertEqual(persisted.cashflowEntries[-1].id, response.json["id"])
        self.assertTrue(any(category.id == "expense-books" for category in persisted.cashflowCategories))

    def test_post_bulk_cashflow_entries_creates_the_reviewed_batch_atomically(self) -> None:
        response = self.client.post("/api/cashflow-entries/bulk", json={
            "entries": [
                {"profileId": 1, "date": "2026-09-21", "amount": 10, "currency": "GBP", "kind": "expense", "categoryId": "expense-food", "comment": "Lunch"},
                {"profileId": 1, "date": "2026-09-22", "amount": 15, "currency": "INR", "kind": "expense", "newCategoryLabel": "Books", "comment": "Novel"},
            ],
        })

        self.assertEqual(response.status_code, 201)
        self.assertEqual(len(response.json["entries"]), 2)
        persisted = self.store.get_cashflow_data()
        self.assertEqual(len(persisted.cashflowEntries), 3)
        self.assertTrue(any(category.id == "expense-books" for category in persisted.cashflowCategories))

    def test_post_cashflow_entry_rejects_an_invalid_payload(self) -> None:
        response = self.client.post("/api/cashflow-entries", json={
            "profileId": 1,
            "date": "2026-09-21",
            "amount": 10,
            "currency": "GBP",
            "kind": "savings",
        })

        self.assertEqual(response.status_code, 400)
        self.assertIn("Savings entries require a destination holding", response.json["error"])

    def test_recurring_saving_creates_the_plan_first_outcome_and_entry_atomically(self) -> None:
        response = self.client.post("/api/recurring-investments", json={
            "entry": {
                "profileId": 1,
                "date": "2026-09-01",
                "amount": 1000,
                "currency": "GBP",
                "kind": "savings",
                "holdingId": 101,
                "comment": "Monthly brokerage contribution",
            },
            "schedule": {"startDate": "2026-09-01", "endDate": None, "dayOfMonth": 1},
        })

        self.assertEqual(response.status_code, 201)
        investment_id = response.json["investment"]["id"]
        entry_id = response.json["entry"]["id"]
        self.assertEqual(response.json["occurrence"]["status"], "completed")
        self.assertEqual(response.json["entry"]["recurringInvestmentId"], investment_id)
        self.assertEqual(response.json["entry"]["scheduledFor"], "2026-09-01")
        persisted = self.store.get_cashflow_data()
        self.assertEqual(persisted.recurringInvestments[0].id, investment_id)
        self.assertEqual(persisted.recurringInvestmentOccurrences[0].cashflowEntryId, entry_id)
        self.assertEqual(persisted.cashflowEntries[-1].categoryId, "savings-savings")

    def test_recurring_occurrences_can_be_completed_or_skipped_but_not_twice(self) -> None:
        created = self.client.post("/api/recurring-investments", json={
            "entry": {"profileId": 1, "date": "2026-09-01", "amount": 1000, "currency": "GBP", "kind": "savings", "holdingId": 101},
            "schedule": {"startDate": "2026-09-01", "dayOfMonth": 1},
        })
        investment_id = created.json["investment"]["id"]

        completed = self.client.post(f"/api/recurring-investments/{investment_id}/occurrences/2026-10-01/complete", json={
            "date": "2026-10-03", "amount": 950, "currency": "USD", "comment": "Settled late",
        })
        skipped = self.client.post(f"/api/recurring-investments/{investment_id}/occurrences/2026-11-01/skip", json={
            "reason": "Emergency fund top-up",
        })
        duplicate = self.client.post(f"/api/recurring-investments/{investment_id}/occurrences/2026-10-01/skip", json={
            "reason": "Nope",
        })

        self.assertEqual(completed.status_code, 201)
        self.assertEqual(completed.json["status"], "completed")
        self.assertEqual(skipped.status_code, 201)
        self.assertEqual(skipped.json["missedReason"], "Emergency fund top-up")
        self.assertEqual(duplicate.status_code, 400)
        self.assertIn("already has an outcome", duplicate.json["error"])
        persisted = self.store.get_cashflow_data()
        october_entry = next(entry for entry in persisted.cashflowEntries if entry.scheduledFor == date(2026, 10, 1))
        self.assertEqual((october_entry.date, october_entry.amount, october_entry.currency.value), (date(2026, 10, 3), 950, "USD"))

    def test_recurring_plan_can_be_changed_and_stopped_without_losing_outcomes(self) -> None:
        created = self.client.post("/api/recurring-investments", json={
            "entry": {"profileId": 1, "date": "2026-09-01", "amount": 1000, "currency": "GBP", "kind": "savings", "holdingId": 101},
            "schedule": {"startDate": "2026-09-01", "dayOfMonth": 1},
        })
        plan = f"/api/recurring-investments/{created.json['investment']['id']}"

        changed = self.client.patch(plan, json={"amount": 1200, "dayOfMonth": 15, "endDate": "2026-10-20"})
        self.assertEqual(changed.status_code, 200)
        self.assertEqual((changed.json["amount"], changed.json["dayOfMonth"], changed.json["endDate"]), (1200, 15, "2026-10-20"))

        repeated = self.client.post(f"{plan}/occurrences/2026-09-15/skip", json={"reason": "Already paid"})
        self.assertIn("already has an outcome", repeated.json["error"])
        october = self.client.post(f"{plan}/occurrences/2026-10-15/skip", json={"reason": "Holiday"})
        self.assertEqual((october.status_code, october.json["expectedAmount"]), (201, 1200))
        stopped = self.client.post(f"{plan}/occurrences/2026-11-15/skip", json={"reason": "Stopped"})
        self.assertIn("outside", stopped.json["error"])

        self.assertEqual(self.client.patch(plan, json={"amount": 1200, "dayOfMonth": 15, "endDate": "2026-08-01"}).status_code, 400)
        self.assertEqual(self.client.patch("/api/recurring-investments/unknown", json={"amount": 1, "dayOfMonth": 1}).status_code, 400)
        self.assertEqual(len(self.store.get_cashflow_data().recurringInvestmentOccurrences), 2)

    def test_deleting_a_recurring_saving_removes_its_completed_outcome(self) -> None:
        created = self.client.post("/api/recurring-investments", json={
            "entry": {"profileId": 1, "date": "2026-09-01", "amount": 1000, "currency": "GBP", "kind": "savings", "holdingId": 101},
            "schedule": {"startDate": "2026-09-01", "dayOfMonth": 1},
        })

        deleted = self.client.delete(f"/api/cashflow-entries/{created.json['entry']['id']}")

        self.assertEqual(deleted.status_code, 204)
        persisted = self.store.get_cashflow_data()
        self.assertEqual(persisted.recurringInvestmentOccurrences, [])
        self.assertEqual(len(persisted.recurringInvestments), 1)

    def test_post_holding_mark_replaces_a_mark_for_the_same_holding_and_date(self) -> None:
        response = self.client.post("/api/holding-marks", json={
            "holdingId": 101,
            "date": "2026-09-01",
            "amount": 675,
            "currency": "AED",
            "comment": "  Revised close  ",
        })

        self.assertEqual(response.status_code, 201)
        self.assertTrue(response.json["id"])
        self.assertEqual(response.json["currency"], "AED")
        self.assertEqual(response.json["comment"], "Revised close")
        marks = self.store.get_financial_data().holdingMarks
        self.assertEqual([(mark.holdingId, str(mark.date), mark.amount) for mark in marks], [(101, "2026-09-01", 675.0)])

    def test_put_holding_marks_atomically_edits_adds_and_removes_rows(self) -> None:
        response = self.client.put("/api/holdings/101/marks", json={"marks": [
            {"id": "existing-mark", "date": "2026-09-02", "amount": 550, "currency": "USD", "comment": "Updated"},
            {"id": None, "date": "2026-10-01", "amount": 625, "currency": "GBP"},
        ]})

        self.assertEqual(response.status_code, 200)
        self.assertEqual(len(response.json), 2)
        self.assertEqual(response.json[0]["id"], "existing-mark")
        self.assertTrue(response.json[1]["id"])
        persisted = self.store.get_financial_data().holdingMarks
        self.assertEqual(
            [(mark.id, str(mark.date), mark.amount, mark.currency.value) for mark in persisted],
            [("existing-mark", "2026-09-02", 550.0, "USD"), (response.json[1]["id"], "2026-10-01", 625.0, "GBP")],
        )

        removed = self.client.put("/api/holdings/101/marks", json={"marks": [
            {"id": response.json[1]["id"], "date": "2026-10-01", "amount": 625, "currency": "GBP"},
        ]})
        self.assertEqual(removed.status_code, 200)
        self.assertEqual([mark["id"] for mark in removed.json], [response.json[1]["id"]])
        self.assertEqual([mark.id for mark in self.store.get_financial_data().holdingMarks], [response.json[1]["id"]])

    def test_put_holding_marks_rejects_duplicate_dates_without_writing(self) -> None:
        response = self.client.put("/api/holdings/101/marks", json={"marks": [
            {"id": "existing-mark", "date": "2026-09-01", "amount": 500, "currency": "GBP"},
            {"id": None, "date": "2026-09-01", "amount": 600, "currency": "GBP"},
        ]})

        self.assertEqual(response.status_code, 400)
        self.assertIn("one mark on each date", response.json["error"])
        self.assertEqual([mark.id for mark in self.store.get_financial_data().holdingMarks], ["existing-mark"])

    def test_patch_cashflow_entry_updates_and_persists_the_existing_entry(self) -> None:
        response = self.client.patch("/api/cashflow-entries/existing-entry", json={
            "profileId": 1,
            "date": "2026-09-02",
            "amount": 16.25,
            "currency": "USD",
            "kind": "expense",
            "categoryId": "expense-food",
            "comment": "Dinner",
        })

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.json["id"], "existing-entry")
        self.assertEqual(response.json["amount"], 16.25)
        self.assertEqual(response.json["currency"], "USD")
        self.assertEqual(self.store.get_cashflow_data().cashflowEntries[0].comment, "Dinner")

    def test_patch_cashflow_entry_returns_400_when_the_entry_does_not_exist(self) -> None:
        response = self.client.patch("/api/cashflow-entries/missing-entry", json={
            "profileId": 1,
            "date": "2026-09-02",
            "amount": 16.25,
            "currency": "GBP",
            "kind": "expense",
            "categoryId": "expense-food",
        })

        self.assertEqual(response.status_code, 400)
        self.assertEqual(response.json, {"error": "Cash-flow entry does not exist"})

    def test_delete_cashflow_entry_removes_it_from_the_store(self) -> None:
        response = self.client.delete("/api/cashflow-entries/existing-entry")

        self.assertEqual(response.status_code, 204)
        self.assertEqual(self.store.get_cashflow_data().cashflowEntries, [])

    def test_delete_cashflow_entry_returns_400_when_the_entry_does_not_exist(self) -> None:
        response = self.client.delete("/api/cashflow-entries/missing-entry")

        self.assertEqual(response.status_code, 400)
        self.assertEqual(response.json, {"error": "Cash-flow entry does not exist"})


if __name__ == "__main__":
    unittest.main()

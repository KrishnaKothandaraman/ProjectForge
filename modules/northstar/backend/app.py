"""Flask API that reads and changes the local North Star data."""

from __future__ import annotations

import re
from datetime import date
from urllib.parse import urlsplit

from flask import Flask, jsonify, request
from pydantic import ValidationError

from backend.models import CashflowEntryInput, CashflowImportResult, CashflowKind, CashflowMarkInput, CurrencyCode, ExpenseCategoryOrderInput, HoldingMarkInput, HoldingMarksReplaceInput, HoldingOrderInput, HoldingUpdateInput, PlanningKnobsInput, RecurringInvestmentCompletionInput, RecurringInvestmentSkipInput, RecurringInvestmentUpdateInput, RecurringSavingsInput
from backend.utils.exchange_rates import ExchangeRateError, ExchangeRateProvider, FrankfurterExchangeRateProvider
from backend.utils.data_dir import data_dir
from backend.utils.data_files import describe
from backend.utils.bulk_cashflow import parse_bulk_cashflow_entries
from backend.stores.file_finance_store import DataFileError, FileFinanceStore
from backend.stores.finance_store import FinanceStore


def create_app(store: FinanceStore | None = None, rate_provider: ExchangeRateProvider | None = None) -> Flask:
    app = Flask(__name__)
    app.config["MAX_CONTENT_LENGTH"] = 5 * 1024 * 1024
    finance_store = store or FileFinanceStore(data_dir())
    exchange_rates = rate_provider or FrankfurterExchangeRateProvider()

    @app.before_request
    def only_from_this_machine():
        """Refuse other websites, which can reach a local server through the browser."""
        if urlsplit(f"//{request.host}").hostname not in ("127.0.0.1", "localhost"):
            return jsonify({"error": "Unknown host"}), 403
        if request.headers.get("Origin") not in (None, f"http://{request.host}"):
            return jsonify({"error": "Requests from other websites are refused"}), 403

    @app.errorhandler(DataFileError)
    def data_file_error(error: DataFileError):
        return jsonify({"error": str(error)}), 500

    def write_error(error: Exception):
        return jsonify({"error": describe(error) if isinstance(error, ValidationError) else str(error)}), 400

    def document_response(document):
        return jsonify(document.model_dump(mode="json"))

    def documents_response(documents):
        return jsonify([document.model_dump(mode="json") for document in documents])

    @app.get("/api/financial-data")
    def financial_data():
        return document_response(finance_store.get_financial_data())

    @app.put("/api/profiles/<int:profile_id>/planning-knobs")
    def update_planning_knobs(profile_id: int):
        try:
            knobs = PlanningKnobsInput.model_validate(request.get_json())
            return document_response(finance_store.update_planning_knobs(profile_id, knobs))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.get("/api/cashflow-data")
    def cashflow_data():
        return document_response(finance_store.get_cashflow_data())

    @app.put("/api/profiles/<int:profile_id>/cashflow-marks/<month>")
    def upsert_cashflow_mark(profile_id: int, month: str):
        try:
            if not re.fullmatch(r"\d{4}-(0[1-9]|1[0-2])", month):
                raise ValueError("Month must use YYYY-MM format")
            allocation = CashflowMarkInput.model_validate(request.get_json())
            financial = finance_store.get_financial_data()
            cashflow = finance_store.get_cashflow_data()
            previous = next((mark for mark in financial.holdingMarks if mark.cashflowProfileId == profile_id and mark.cashflowMonth == month), None)
            prior_marks = [mark for mark in financial.holdingMarks if mark.holdingId == allocation.holdingId and mark.date < allocation.markDate and mark.id != (previous.id if previous else None)]
            prior_mark = max(prior_marks, key=lambda mark: mark.date, default=None)
            profile_knobs = next((knobs for knobs in financial.knobs if knobs.profileId == profile_id), None)
            if profile_knobs is None:
                raise ValueError("Profile does not exist")
            currency = prior_mark.currency if prior_mark else profile_knobs.currency
            pension_ids = {holding.id for holding in financial.holdings if holding.isPension}
            relevant_entries = [entry for entry in cashflow.cashflowEntries if entry.profileId == profile_id and entry.date.strftime("%Y-%m") == month and not (entry.kind is CashflowKind.SAVINGS and entry.holdingId in pension_ids)]
            rates = exchange_rates.get_rates(currency, allocation.markDate).rates if any(entry.currency != currency for entry in relevant_entries) else {currency: 1.0}
            net_flow = 0.0
            for entry in relevant_entries:
                sign = 1 if entry.kind is CashflowKind.INCOME else -1
                net_flow += sign * entry.amount / rates[entry.currency]
            saved = finance_store.upsert_cashflow_mark(profile_id, month, allocation.holdingId, allocation.markDate, round(net_flow, 2), currency)
            return document_response(saved)
        except (ValidationError, ValueError) as error:
            return write_error(error)
        except ExchangeRateError as error:
            return jsonify({"error": str(error)}), 502

    @app.delete("/api/profiles/<int:profile_id>/cashflow-marks/<month>")
    def delete_cashflow_mark(profile_id: int, month: str):
        try:
            if not re.fullmatch(r"\d{4}-(0[1-9]|1[0-2])", month):
                raise ValueError("Month must use YYYY-MM format")
            finance_store.delete_cashflow_mark(profile_id, month)
            return "", 204
        except ValueError as error:
            return write_error(error)

    @app.get("/api/profiles/<int:profile_id>/expense-categories")
    def expense_categories(profile_id: int):
        try:
            return documents_response(finance_store.get_expense_categories(profile_id))
        except ValueError as error:
            return write_error(error)

    @app.put("/api/profiles/<int:profile_id>/expense-categories/order")
    def replace_expense_category_order(profile_id: int):
        try:
            ordering = ExpenseCategoryOrderInput.model_validate(request.get_json())
            return documents_response(finance_store.replace_expense_category_order(profile_id, ordering.categoryIds))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.get("/api/profiles/<int:profile_id>/holdings")
    def profile_holdings(profile_id: int):
        try:
            return documents_response(finance_store.get_profile_holdings(profile_id))
        except ValueError as error:
            return write_error(error)

    @app.put("/api/profiles/<int:profile_id>/holdings/order")
    def replace_holding_order(profile_id: int):
        try:
            ordering = HoldingOrderInput.model_validate(request.get_json())
            return documents_response(finance_store.replace_holding_order(profile_id, ordering.holdingIds))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.get("/api/exchange-rates")
    def get_exchange_rates():
        try:
            base = CurrencyCode(request.args.get("base", CurrencyCode.GBP.value).upper())
            requested_date = date.fromisoformat(request.args["date"]) if request.args.get("date") else None
            return document_response(exchange_rates.get_rates(base, requested_date))
        except ValueError as error:
            return jsonify({"error": f"Invalid exchange-rate request: {error}"}), 400
        except ExchangeRateError as error:
            return jsonify({"error": str(error)}), 502

    @app.post("/api/cashflow-entries")
    def create_cashflow_entry():
        try:
            entry = CashflowEntryInput.model_validate(request.get_json())
            return document_response(finance_store.create_cashflow_entry(entry)), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.post("/api/recurring-investments")
    def create_recurring_investment():
        try:
            recurring = RecurringSavingsInput.model_validate(request.get_json())
            return document_response(finance_store.create_recurring_savings(recurring)), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.patch("/api/recurring-investments/<investment_id>")
    def update_recurring_investment(investment_id: str):
        try:
            update = RecurringInvestmentUpdateInput.model_validate(request.get_json())
            return document_response(finance_store.update_recurring_investment(investment_id, update))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.post("/api/recurring-investments/<investment_id>/occurrences/<scheduled_for>/complete")
    def complete_recurring_investment(investment_id: str, scheduled_for: str):
        try:
            completion = RecurringInvestmentCompletionInput.model_validate(request.get_json())
            occurrence_date = date.fromisoformat(scheduled_for)
            return document_response(finance_store.complete_recurring_investment(investment_id, occurrence_date, completion)), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.post("/api/recurring-investments/<investment_id>/occurrences/<scheduled_for>/skip")
    def skip_recurring_investment(investment_id: str, scheduled_for: str):
        try:
            skipped = RecurringInvestmentSkipInput.model_validate(request.get_json())
            occurrence_date = date.fromisoformat(scheduled_for)
            return document_response(finance_store.skip_recurring_investment(investment_id, occurrence_date, skipped)), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.post("/api/holding-marks")
    def create_holding_mark():
        try:
            mark = HoldingMarkInput.model_validate(request.get_json())
            return document_response(finance_store.create_holding_mark(mark)), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.post("/api/cashflow-entries/bulk")
    def create_cashflow_entries():
        try:
            batch = parse_bulk_cashflow_entries(request.get_json())
            return document_response(CashflowImportResult(entries=finance_store.create_cashflow_entries(batch.entries))), 201
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.patch("/api/cashflow-entries/<entry_id>")
    def update_cashflow_entry(entry_id: str):
        try:
            entry = CashflowEntryInput.model_validate(request.get_json())
            return document_response(finance_store.update_cashflow_entry(entry_id, entry))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.delete("/api/cashflow-entries/<entry_id>")
    def delete_cashflow_entry(entry_id: str):
        try:
            finance_store.delete_cashflow_entry(entry_id)
            return "", 204
        except ValueError as error:
            return write_error(error)

    @app.patch("/api/holdings/<int:holding_id>")
    def update_holding(holding_id: int):
        try: return document_response(finance_store.update_holding(holding_id, HoldingUpdateInput.model_validate(request.get_json())))
        except (ValidationError, ValueError) as error: return write_error(error)

    @app.patch("/api/holding-marks/<mark_id>")
    def update_holding_mark(mark_id: str):
        try: return document_response(finance_store.update_holding_mark(mark_id, HoldingMarkInput.model_validate(request.get_json())))
        except (ValidationError, ValueError) as error: return write_error(error)

    @app.put("/api/holdings/<int:holding_id>/marks")
    def replace_holding_marks(holding_id: int):
        try:
            marks = HoldingMarksReplaceInput.model_validate(request.get_json())
            return documents_response(finance_store.replace_holding_marks(holding_id, marks))
        except (ValidationError, ValueError) as error:
            return write_error(error)

    @app.delete("/api/holding-marks/<mark_id>")
    def delete_holding_mark(mark_id: str):
        try: finance_store.delete_holding_mark(mark_id); return "", 204
        except ValueError as error: return write_error(error)

    return app

"""Validation boundary for browser-reviewed bulk cashflow submissions."""

from backend.models import BulkCashflowEntryInput


def parse_bulk_cashflow_entries(payload: object) -> BulkCashflowEntryInput:
    """Parse the JSON batch submitted after the browser staging review."""

    return BulkCashflowEntryInput.model_validate(payload)

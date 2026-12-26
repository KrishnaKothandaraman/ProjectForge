"""Exchange-rate provider contract and Frankfurter implementation."""

from __future__ import annotations

import json
from datetime import date
from time import monotonic
from typing import Protocol
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import Request, urlopen

from backend.models import CurrencyCode, ExchangeRate, ExchangeRates


SUPPORTED_CURRENCIES = tuple(CurrencyCode)


class ExchangeRateError(RuntimeError):
    """Raised when exchange rates cannot be retrieved or validated."""


class ExchangeRateProvider(Protocol):
    """Returns supported quote rates for a requested base currency."""

    def get_rates(self, base: CurrencyCode, rate_date: date | None = None) -> ExchangeRates: ...


class FrankfurterExchangeRateProvider:
    """Fetches and briefly caches current or dated rates from Frankfurter v2."""

    def __init__(self, cache_seconds: int = 3600, timeout_seconds: float = 5) -> None:
        self._cache_seconds = cache_seconds
        self._timeout_seconds = timeout_seconds
        self._cache: dict[tuple[CurrencyCode, date | None], tuple[float, ExchangeRates]] = {}

    def get_rates(self, base: CurrencyCode, rate_date: date | None = None) -> ExchangeRates:
        cache_key = (base, rate_date)
        cached = self._cache.get(cache_key)
        if cached and monotonic() - cached[0] < self._cache_seconds:
            return cached[1]

        query_parameters = {"base": base.value, "quotes": ",".join(code.value for code in SUPPORTED_CURRENCIES)}
        if rate_date is not None:
            query_parameters["date"] = rate_date.isoformat()
        query = urlencode(query_parameters)
        request = Request(
            f"https://api.frankfurter.dev/v2/rates?{query}",
            headers={"Accept": "application/json", "User-Agent": "northstar-local/0.1"},
        )
        try:
            with urlopen(request, timeout=self._timeout_seconds) as response:
                payload = json.load(response)
            rows = [ExchangeRate.model_validate(row) for row in payload]
        except (HTTPError, URLError, TimeoutError, json.JSONDecodeError, ValueError, TypeError) as error:
            raise ExchangeRateError(f"Unable to retrieve exchange rates: {error}") from error

        rates = {row.quote: row.rate for row in rows if row.base is base and row.quote in SUPPORTED_CURRENCIES}
        missing = set(SUPPORTED_CURRENCIES) - set(rates)
        if missing:
            missing_codes = ", ".join(sorted(code.value for code in missing))
            raise ExchangeRateError(f"Exchange-rate response omitted: {missing_codes}")
        result = ExchangeRates(base=base, date=max(row.date for row in rows), rates=rates)
        if len(self._cache) >= 1000:
            self._cache.clear()
        self._cache[cache_key] = (monotonic(), result)
        return result

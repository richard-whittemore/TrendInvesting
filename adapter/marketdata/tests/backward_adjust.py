"""The backward (QuantConnect-style) adjustment, kept as an independent
check of ``adjust.forward_factors``: the tests compare the day-to-day returns
of both forms, which must agree (docs/manual/market-data.md, "Adjusting"). Production never calls it; the encoder uses the forward form.
Only the factor arithmetic is independent: the dividend's cash conversion,
the date and number checks and the recording's path are adjust's and
history's own.

Convention: adjust.py. Adjusted price = raw price x the product of the
factors of all events dated after the bar, so the series is adjusted to the
last recorded session.
"""
import datetime as dt
import os

from marketdata import adjust, history, nyse_calendar, record


def load(directory, first, last):
    """[(session, bars)] oldest first for the trading days in first..last.
    Raises Gap for a trading day with no recording or a recording with no bars."""
    out, day = [], first
    while day <= last:
        if nyse_calendar.is_trading_day(day):
            path = history._path(directory, day)
            if not os.path.exists(path):
                raise history.Gap("no recording for {}".format(day.isoformat()))
            bars = record.read(path)["bars"]
            if not bars:
                raise history.Gap("recording for {} has no bars".format(day.isoformat()))
            out.append((day, bars))
        day += dt.timedelta(days=1)
    return out


def adjusted_closes(history, ticker, splits, dividends, rates=None):
    """[(session, adjusted close)] for ``ticker`` over ``history``
    ([(session, bars)] oldest first, as load returns)."""
    closes = []   # (session index, session, raw close)
    for i, (day, bars) in enumerate(history):
        for row in bars:
            if row.get("T") == ticker:
                if closes and closes[-1][0] == i:
                    raise adjust.CannotAdjust("{} has more than one bar on {}".format(ticker, day))
                if not adjust.positive(row.get("c")):
                    raise adjust.CannotAdjust("{} has close {!r} on {}".format(ticker, row.get("c"), day))
                closes.append((i, day, row["c"]))
    if not closes:
        raise adjust.CannotAdjust("{} has no bars in the history".format(ticker))
    if [i for i, _, _ in closes] != list(range(closes[0][0], closes[-1][0] + 1)):
        raise adjust.CannotAdjust("{} is missing sessions between its first and last bar".format(ticker))
    first_day, last_day = history[0][0], history[-1][0]
    by_day = {day: (i, c) for i, day, c in closes}
    splits_by_date = []   # (date, factor)
    for r in splits:
        if r.get("ticker") != ticker:
            continue
        d = adjust._date(r.get("execution_date"))
        if not first_day < d <= last_day:
            continue
        frm, to = r.get("split_from"), r.get("split_to")
        if not adjust.positive(frm) or not adjust.positive(to):
            raise adjust.CannotAdjust("{} split on {} has ratio {!r}:{!r}".format(ticker, d, frm, to))
        splits_by_date.append((d, frm / to))
    events = list(splits_by_date)   # (date, factor)
    cash_by_date = {}   # ex-date -> total cash; one factor per date, not one per row
    for r in dividends:
        if r.get("ticker") != ticker:
            continue
        d = adjust._date(r.get("ex_dividend_date"))
        if not closes[0][1] < d <= last_day:
            continue
        cash = adjust._cash_usd(r, ticker, d, rates)
        cash_by_date[d] = cash_by_date.get(d, 0.0) + cash
    for d, cash in sorted(cash_by_date.items()):
        pos = next(i for i, (day, _) in enumerate(history) if day >= d)   # first session on or after D
        prior_day = history[pos - 1][0] if pos > 0 else None
        if prior_day is None or prior_day not in by_day:
            if not any(day < d for _, day, _ in closes):
                continue   # no bars before the ex-date: nothing to adjust
            raise adjust.CannotAdjust("{} has no close on the session before ex-date {}".format(ticker, d))
        prior_close = by_day[prior_day][1]
        for sd, f in splits_by_date:
            if prior_day < sd <= d:
                prior_close *= f   # onto the ex-date share basis
        if cash >= prior_close:
            raise adjust.CannotAdjust("{} dividend {} on {} is not below the prior close {}".format(ticker, cash, d, prior_close))
        events.append((d, (prior_close - cash) / prior_close))
    out = []
    for _, day, raw in closes:
        factor = 1.0
        for d, f in events:
            if day < d:
                factor *= f
        out.append((day, raw * factor))
    return out

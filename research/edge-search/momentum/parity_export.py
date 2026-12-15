# Research script, not production code. The helper file of the remaining
# parity runs (docs/research/parity-2026-10.md, "Remaining scope, plan,
# 2026-10-19"), uploaded to the QuantConnect project beside main.py, since
# the Free plan holds 32,000 characters a file and minimum_lot.py is close to
# it. It builds the order-tag exports cmd/parity reads, and ports two Go
# rules the backtests never had, line for line, so that a run can trade them:
#   ira_plan    internal/orderplan/ira.go PlanIRA (and LimitPrice in
#               orderplan.go): whole shares from the previous close, the
#               rebalance band, sells first;
#   scale_buys  internal/orderplan/ira.go ScaleBuys: every buy scaled to the
#               budget, with the fee-aware fallback.
# Each operation is written in Go's order, so the two give the same floats.
# It imports nothing from QuantConnect: the algorithm is passed in.
import json
import math
from fractions import Fraction

#: Order-tag prefixes cmd/parity reads.
PARITY_PREFIX = "PARITY1 "
GLIDE_PREFIX = "GLIDE1 "
LOT_PREFIX = "LOTPARITY1 "
IRA_PREFIX = "IRAPARITY1 "
#: The tag of every order the IRA path places: IRAORD1 <month> <phase>.
IRA_ORDER_PREFIX = "IRAORD1 "
#: The IRAPARITY1 export's version (internal/parity.IRAVersion). Version 1
#: put a refused order among the placed ones under QuantConnect's
#: placeholder ID and recorded no unfinished month; version 2 did not record
#: which unpriced names were targets (pending), version 3 not their security
#: IDs (pending_ids).
IRA_VERSION = 4
#: Tags attach never overwrites: an export, whose only copy it is, and a
#: working IRA order's, whose month and phase the comparison reads.
_KEPT_TAGS = (PARITY_PREFIX, GLIDE_PREFIX, LOT_PREFIX, IRA_PREFIX, IRA_ORDER_PREFIX)


def _dumps(record):
    return json.dumps(record, separators=(",", ":"), allow_nan=False)


def namer(symbols):
    """name(sym): its ticker, or its security ID when two of ``symbols``
    share the ticker; a symbol not in ``symbols`` is its ticker."""
    tickers = {}
    for sym in symbols:
        tickers.setdefault(str(getattr(sym, "Value", sym)), set()).add(sym)

    def name(sym):
        t = str(getattr(sym, "Value", sym))
        return t if len(tickers.get(t, ())) <= 1 else str(getattr(sym, "ID", sym))
    return name


def attach(algo, tag, dummy=False, keep=False):
    """Put ``tag`` on the newest open order (UpdateTag changes no fill),
    unless its tag is one of _KEPT_TAGS, which would be lost (AGENTS.md rule
    6); with none to use, or when ``dummy``, on a 1-share SPY limit order at
    1% of its price, cancelled at once. A carrier QuantConnect refuses (no
    order ID of its own) is not in the orders listing: it is not logged, and
    is counted lost unless ``keep`` (the caller keeps the tag to send
    again). Returns whether the tag was logged."""
    done = False
    if not dummy:
        tickets = sorted(algo.Transactions.GetOpenOrderTickets(), key=lambda t: t.OrderId)
        free = bool(tickets) and not str(getattr(tickets[-1], "Tag", "") or "").startswith(_KEPT_TAGS)
        done = free and bool(tickets[-1].UpdateTag(tag).IsSuccess)
    if not done:
        price = float(algo.Securities[algo.spy].Price)
        ticket = algo.LimitOrder(algo.spy, 1, round(max(price, 1.0) * 0.01, 2), tag=tag)
        ticket.Cancel()
        algo.export_dummies = getattr(algo, "export_dummies", 0) + 1
        if int(getattr(ticket, "OrderId", 0)) <= 0:
            if not keep:
                algo.export_lost = getattr(algo, "export_lost", 0) + 1
            return False
    algo.export_logged = getattr(algo, "export_logged", 0) + 1
    algo.export_bytes = getattr(algo, "export_bytes", 0) + len(tag)
    return True


def stat(algo):
    """The exports' end statistic; lost counts the IRA records still held
    back too."""
    return "logged={} bytes={} dummies={} lost={}".format(
        getattr(algo, "export_logged", 0), getattr(algo, "export_bytes", 0), getattr(algo, "export_dummies", 0),
        getattr(algo, "export_lost", 0) + len(getattr(algo, "ira_backlog", [])))


def _month(algo):
    return "{:04d}-{:02d}".format(algo.Time.year, algo.Time.month)


# --- momentum export: parity_log.py's, unchanged (a test compares the source)

def parity_marks(ranked, sectors, top_n, sector_cap):
    """The mark defensive_book gives each ranked name: P picked, C skipped
    by the sector cap, - once the book is full (defensive_book's loop,
    names with no sector uncapped)."""
    marks, picks, counts = {}, 0, {}
    for sym in ranked:
        sec = sectors.get(sym) if sectors else None
        if picks >= top_n:
            marks[sym] = "-"
        elif sector_cap and sec is not None and counts.get(sec, 0) >= sector_cap:
            marks[sym] = "C"
        else:
            marks[sym] = "P"
            picks += 1
            if sec is not None:
                counts[sec] = counts.get(sec, 0) + 1
    return marks


def parity_record(month, index, columns, spy, risk_off, spy_close, spy_mean, spy_n, members, ranked, scores,
                  vol, sectors, targets, counts, top_n, sector_cap, sample=5):
    """The export of one rebalance, as the order-tag payload.

    ``index`` is the history's rows as YYYY-MM-DD, ``columns`` maps a symbol
    to its closes on those rows (NaN for none), ``counts`` each member's
    close count. ``ranked`` is every scored member, best first. Names are
    tickers; a ticker two members share is written as its security ID."""
    tickers = {}
    for sym in list(members) + list(ranked) + [spy] + list(targets):
        tickers.setdefault(str(getattr(sym, "Value", sym)), set()).add(sym)
    name = lambda sym: (str(getattr(sym, "Value", sym)) if len(tickers[str(getattr(sym, "Value", sym))]) == 1
                        else str(getattr(sym, "ID", sym)))
    marks = parity_marks(ranked, sectors, top_n, sector_cap)
    sec = lambda sym: (sectors.get(sym) if sectors else None)
    short = [s for s in members if s not in scores]
    gapped = [s for s in ranked if s in columns and any(x != x for x in columns[s][-counts.get(s, 0):])]
    chosen = [s for s in ranked if marks[s] == "P"]
    chosen += [s for s in ranked if marks[s] == "C"][:sample]
    chosen += [s for s in ranked if marks[s] == "-"][:sample]
    chosen += short[:sample] + gapped[:sample]
    closes = {name(spy): [float(x) if x == x else None for x in columns[spy]]}
    for sym in chosen:
        if name(sym) not in closes:
            col = columns.get(sym)
            closes[name(sym)] = ([float(x) if x == x else None for x in col] if col is not None
                                 else [None] * len(index))
    record = {
        "month": month, "risk_off": bool(risk_off), "spy_close": float(spy_close), "spy_mean": float(spy_mean),
        "spy_n": int(spy_n), "members": len(members), "scored": len(ranked), "index": list(index),
        "ranked": [[name(s), float(scores[s]), float(vol.get(s, 0.0)),
                    None if sec(s) is None else int(sec(s)), marks[s]] for s in ranked],
        "weights": {name(s): float(w) for s, w in targets.items()},
        "short": {name(s): int(counts.get(s, 0)) for s in short},
        "closes": closes,
    }
    return PARITY_PREFIX + json.dumps(record, separators=(",", ":"), allow_nan=False)


def momentum_export(algo, closes, spy, risk_off, mom, vol, ranked, book):
    """parity_log.py's _parity_export for ``book``, the momentum book."""
    index = [t.strftime("%Y-%m-%d") for t in closes.index]
    columns = {s: [float(x) for x in closes[s]] for s in closes.columns}
    counts = {s: sum(1 for x in col if x == x) for s, col in columns.items()}
    spy_mean = spy.iloc[-algo.TREND_DAYS:].mean() if len(spy) else 0.0
    tag = parity_record(_month(algo), index, columns, algo.spy, risk_off, spy.iloc[-1], spy_mean, len(spy),
                        algo.members, ranked, mom, vol, algo.sectors if algo.SECTOR_CAP else None, book, counts,
                        algo.TOP_N, algo.SECTOR_CAP, algo.PARITY_SAMPLE)
    attach(algo, tag)


# --- glide path

def glide_record(month, day, glide, start_age, measure_from, age, b, book, targets, name):
    """A rebalance's bond share ``b``, the owner's ``age`` it was read at,
    the momentum ``book`` and the combined ``targets``."""
    return GLIDE_PREFIX + _dumps({
        "month": month, "date": day, "glide": glide, "start_age": float(start_age),
        "measure_from": measure_from, "age": float(age), "b": float(b),
        "book": {name(s): float(w) for s, w in book.items()},
        "targets": {name(s): float(w) for s, w in targets.items()}})


def glide_export(algo, targets, closes, spy, risk_off, mom, vol, ranked):
    """After the month's trades: the glide record of this rebalance (on a
    cancelled order), and in a planned month first the momentum export of
    its book (on the newest open order). ``targets`` are what was traded."""
    last = getattr(algo, "glide_last", None)
    algo.glide_last = None
    if last is None or not algo.GLIDE_PARITY:
        return
    book, b, age = last
    if (algo.Time.year, algo.Time.month) in tuple(tuple(m) for m in algo.PARITY_MONTHS):
        momentum_export(algo, closes, spy, risk_off, mom, vol, ranked, book)
    name = namer(list(book) + list(targets))
    y, m = algo.MEASURE_FROM[0], algo.MEASURE_FROM[1]
    attach(algo, glide_record(_month(algo), algo.Time.strftime("%Y-%m-%d"), algo.GLIDE, algo.PATH_START_AGE,
                              "{:04d}-{:02d}".format(y, m), age, b, book, targets, name), dummy=True)


# --- D7-L

def _canonical(held, symbols):
    """``held`` keyed by the symbol objects of ``symbols`` where they are the
    same security. LEAN's symbols are equal by security ID, but a holding's
    can keep the ticker a stock had when it was bought while the
    universe's carries the new one, and the export names by ticker."""
    same = {s: s for s in symbols}
    return {same.get(s, s): q for s, q in held.items()}


def lot_record(month, mode, nlv, risk_off, ranked, scores, vol, sectors, prices, held, targets, skipped, kept,
               name):
    """D7-L's inputs (every ranked name, best first, with score, volatility
    and sector; raw closes; net liquidation; holdings) and its result (the
    targets, None when withheld; the names skipped and kept)."""
    sec = lambda s: (sectors.get(s) if sectors else None)
    return LOT_PREFIX + _dumps({
        "month": month, "mode": mode, "nlv": float(nlv), "risk_off": bool(risk_off),
        "ranked": [[name(s), float(scores[s]), float(vol.get(s, 0.0)), None if sec(s) is None else int(sec(s))]
                   for s in ranked],
        "prices": {name(s): float(prices[s]) for s in ranked if s in prices},
        "held": {name(s): int(q) for s, q in held.items()},
        "weights": None if targets is None else {name(s): float(w) for s, w in targets.items()},
        "skipped": [name(s) for s in skipped], "kept": sorted(name(s) for s in kept)})


def lot_export(algo):
    """The D7-L record of this rebalance, in a planned month or when D7-L
    skipped, kept or withheld. Holdings are read now, at 8:00, before the
    month's orders fill at the open."""
    last = getattr(algo, "lot_last", None)
    algo.lot_last = None
    if last is None:
        return
    ranked, vol, risk_off, longs, nlv, book, skipped, kept = last
    planned = (algo.Time.year, algo.Time.month) in tuple(tuple(m) for m in algo.LOT_PARITY_MONTHS)
    if not (planned or skipped or kept or book is None):
        return
    held = _canonical({s: algo.Portfolio[s].Quantity for s in longs}, ranked)
    ranked_set = set(ranked)
    held = {s: q for s, q in held.items() if s in ranked_set}
    name = namer(list(ranked) + list(book or {}) + [algo.spy])
    attach(algo, lot_record(_month(algo), algo.MIN_LOT, nlv, risk_off, ranked, algo.lot_scores, vol,
                            algo.sectors if algo.SECTOR_CAP else None, algo.raw_close, held, book, skipped, kept,
                            name))


# --- IRA execution (ADR 0026, point 2, "IRA execution")

def limit_price(side, reference, band):
    """orderplan.LimitPrice: the band's edge, rounded to a cent toward the
    reference, never past it."""
    if side == "buy":
        return max(math.floor(reference * (1 + band) * 100) / 100, reference)
    return min(math.ceil(reference * (1 - band) * 100) / 100, reference)


def ira_plan(targets, held, prices, nlv, band, price_band, working):
    """orderplan.PlanIRA on names: (sells, buys, skipped) in ascending name
    order, each order [name, shares, limit], each skip [name, side, reason,
    shares]."""
    sells, buys, skipped = [], [], []
    for inst in sorted(set(targets) | set(held)):
        price, h, t = prices[inst], held.get(inst, 0), targets.get(inst, 0.0)
        if t == 0 and h == 0:
            continue
        if t == 0:
            shares = -float(h)
        elif h == 0:
            shares = t * nlv / price
        else:
            value = h * price
            if not abs(value / nlv - t) > band * t:
                continue
            shares = (t * nlv - value) / price
        delta = math.trunc(shares)
        quantity, side = int(delta), "buy"
        if shares < 0:
            side = "sell"
            quantity = min(-quantity, h - working.get(inst, 0))
        if quantity <= 0:
            reason = "held-by-working-sells" if side == "sell" and delta != 0 else "below-one-share"
            skipped.append([inst, side, reason, abs(shares)])
            continue
        (sells if side == "sell" else buys).append([inst, quantity, limit_price(side, price, price_band)])
    return sells, buys, skipped


def ira_plan_fractional(targets, held, prices, nlv, band, price_band, working):
    """orderplan.planFractionalIRA at increment "1" (ADR 0026, D7-F): the
    band on the exact held value (event.QuantityValue), orders in exact
    decimals floored to whole units; skips record exact shares."""
    sells, buys, skipped = [], [], []
    for inst in sorted(set(targets) | set(held)):
        price, h, t = prices[inst], held.get(inst, 0), targets.get(inst, 0.0)
        if t == 0 and h == 0:
            continue
        if t > 0 and h > 0 and not abs(float(h * _money(price)) / nlv - t) > band * t:
            continue
        value = _money(t) * _money(nlv) - h * _money(price)
        side = "buy"
        if value < 0:
            side, value = "sell", -value
        shares = value / _money(price)
        quantity = math.floor(shares)
        reason = "below-one-share"
        if side == "sell":
            available = max(h - working.get(inst, 0), 0)
            if quantity > 0 and available < 1 and working.get(inst, 0) > 0:
                reason = "held-by-working-sells"
            quantity = min(quantity, available)
        if quantity == 0:
            skipped.append([inst, side, reason, float(shares)])
            continue
        (sells if side == "sell" else buys).append([inst, quantity, limit_price(side, price, price_band)])
    return sells, buys, skipped


def _scaled(buys, scale, fees):
    kept, total = [], 0.0
    for inst, q, limit in buys:
        q = int(math.floor(q * scale))
        if q > 0:
            kept.append([inst, q, limit])
            total += q * limit + fees
    return kept, total


def scale_buys(buys, budget, fees):
    """orderplan.ScaleBuys: (kept, skipped, scale); each skip [name, shares
    it was scaled to]."""
    total = at_limit = 0.0
    for _, q, limit in buys:
        total += q * limit + fees
        at_limit += q * limit
    if total <= budget:
        return [list(b) for b in buys], [], 1.0
    if not buys:                          # Go: budget / 0 is -Inf, floored at 0
        return [], [], 0.0
    scale = max(budget / total, 0.0)
    kept, cost = _scaled(buys, scale, fees)
    if cost > budget:
        scale = max((budget - len(buys) * fees) / at_limit, 0.0)
        kept, _ = _scaled(buys, scale, fees)
    skipped = [[inst, q * scale] for inst, q, _ in buys if math.floor(q * scale) < 1]
    return kept, skipped, scale


def _money(value):
    """orderplan.moneyRat: a monetary float's shortest decimal, exactly."""
    return Fraction(repr(float(value)))


def _reservation(q, limit, fees, slack):
    """event.BuyReservation for a whole-share-increment D7-F buy: the value
    at the limit rounded up to a cent, plus the fees and the rounding slack."""
    value = math.ceil(q * _money(limit) * 100) / Fraction(100)
    return value + _money(fees) + _money(slack)


def _fractional_at(buys, ratio, fees, slack):
    kept, exact, monetary = [], Fraction(0), 0.0
    for inst, q, limit in buys:
        n = math.floor(q * ratio)            # fractional_increment "1": whole units
        if n > 0:
            kept.append([inst, n, limit])
            cost = _reservation(n, limit, fees, slack)
            exact += cost
            monetary += float(cost)
    return kept, exact, monetary


def _running_fits(kept, budget, fees, slack):
    cash = budget
    for _, n, limit in kept:
        cost = float(_reservation(n, limit, fees, slack))
        if cost > cash:
            return False
        cash -= cost
    return True


def scale_buys_fractional(buys, budget, fees, slack):
    """orderplan.scaleFractionalBuys at increment "1" (ADR 0026, D7-F,
    "Scaling", "Per-execution rounding reserve"): exact ratios on the budget
    less each buy's slack, the fee correction, then a bounded search. Returns
    scale_buys's three and the exact ratio. No buys: scale 1, as ScaleBuys."""
    if not buys:
        return [], [], 1.0, Fraction(1)
    at_limit = sum((_reservation(q, limit, fees, slack) - _money(fees) - _money(slack)
                    for _, q, limit in buys), Fraction(0))
    total = at_limit + len(buys) * _money(fees)
    cash = _money(max(budget, 0.0))
    sizing = max(cash - len(buys) * _money(slack), Fraction(0))
    ratio = min(sizing / total, Fraction(1)) if total else Fraction(0)
    kept, exact, monetary = _fractional_at(buys, ratio, fees, slack)
    if exact > cash:
        rest = max(sizing - len(buys) * _money(fees), Fraction(0))
        ratio = min(rest / at_limit, Fraction(1)) if at_limit else Fraction(0)
        kept, exact, monetary = _fractional_at(buys, ratio, fees, slack)
    if exact > cash or monetary > budget or not _running_fits(kept, budget, fees, slack):
        low, high, kept = Fraction(0), ratio, []
        for _ in range(128):
            mid = (low + high) / 2
            cand, e, m = _fractional_at(buys, mid, fees, slack)
            if e <= cash and m <= budget and _running_fits(cand, budget, fees, slack):
                low, kept = mid, cand
            else:
                high = mid
        ratio = low
    scale = float(ratio)
    if ratio < 1 and scale == 1.0:
        scale = math.nextafter(1.0, 0.0)
    skipped = [[inst, float(q * ratio)] for inst, q, _ in buys if math.floor(q * ratio) < 1]
    return kept, skipped, scale, ratio


def _previous_close(algo, closes, sym):
    """The last close of the rebalance's history, else the security's
    price; None when neither is positive."""
    if sym in closes.columns:
        col = closes[sym].dropna()
        if len(col) and float(col.iloc[-1]) > 0:
            return float(col.iloc[-1])
    secs = algo.Securities
    has = secs.ContainsKey(sym) if hasattr(secs, "ContainsKey") else sym in secs
    sec = secs[sym] if has else None
    if sec is not None and getattr(sec, "HasData", True) and float(sec.Price) > 0:
        return float(sec.Price)
    return None


#: Sessions the buys may wait for every bought security to have a price
#: (one added to the universe at the rebalance has none until its first
#: bar); after that a buy whose security still has none is not placed and
#: is recorded as unplaced.
PRICE_WAIT = 5


def _priced(algo, sym):
    secs = algo.Securities
    has = secs.ContainsKey(sym) if hasattr(secs, "ContainsKey") else sym in secs
    return has and bool(secs[sym].HasData) and float(secs[sym].Price) > 0


def _open_sells(algo):
    """Every sell still working, whatever its tag or month: each is netted
    from the holding it sells, and each holds the buys until it is terminal
    or set aside (_holding_sells; ADR 0026 point 2, "IRA execution")."""
    return [t for t in algo.Transactions.GetOpenOrderTickets()
            if float(t.Quantity) < 0 and float(t.Quantity) - float(t.QuantityFilled) < 0]


def _age_sells(algo):
    """Once a session, at 8:00: count each sell still working. A market
    order working at 8:00 on the PRICE_WAIT-th session it worked through had
    no price at any of those opens; each session at whose 8:00 it was
    working counts, so its own day is the first when it was placed before
    8:00 (LEAN's sale at a delisting) and not when this phase placed it."""
    today = algo.Time.date()
    if getattr(algo, "sells_aged", None) == today:
        return
    algo.sells_aged = today
    ages = algo.sell_ages = getattr(algo, "sell_ages", {})
    for t in _open_sells(algo):
        ages[t.OrderId] = ages.get(t.OrderId, 0) + 1


def _holding_sells(algo):
    """The sells that hold the buys: every sell still working, but one with
    no price for PRICE_WAIT sessions, which cannot complete, is set aside
    and holds none; the buys are scaled to the cash on hand, so its proceeds
    are never counted (ADR 0026, amendment of 2026-10-18, the owner's
    decision on a sell that cannot complete)."""
    ages = getattr(algo, "sell_ages", {})
    return [t for t in _open_sells(algo) if ages.get(t.OrderId, 0) < PRICE_WAIT]


def ira_sizing(algo):
    """True for D7-F, else False; ValueError on other sizing: D7-F at
    increment "1", buffer fraction in [0, 0.05] (ADR 0026, 2026-10-31),
    slack in [0.01, 1] (event.ValidRoundingSlack); no buffer whole-share."""
    g = lambda k, d=None: getattr(algo, k, d)
    d7f, f, s = g("SHARE_QUANTITY", "whole") == "fractional", g("CASH_BUFFER_FRACTION", 0.0), g("ROUNDING_SLACK")
    if (g("SHARE_QUANTITY", "whole") not in ("whole", "fractional") or not 0 <= f <= (0.05 if d7f else 0)
            or d7f and (g("FRACTIONAL_INCREMENT") != "1" or not isinstance(s, (int, float)) or not 0.01 <= s <= 1)):
        raise ValueError(f"IRA sizing {g('SHARE_QUANTITY')!r} {g('FRACTIONAL_INCREMENT')!r} buffer {f!r} slack {s!r}")
    return d7f


def _d7f_fields(algo, cash, buffer, ratio):
    """A D7-F record's sizing (ADR 0026, D7-F)."""
    return {"cash": cash, "cash_buffer_fraction": algo.CASH_BUFFER_FRACTION, "cash_buffer": buffer,
            "rounding_slack": algo.ROUNDING_SLACK, "share_quantity": "fractional",
            "fractional_increment": algo.FRACTIONAL_INCREMENT, "scale_ratio": str(ratio)}


def ira_rebalance(algo, targets, closes):
    """Trade the month's book as the IRA planner does: plan from the account
    now (as of the previous close), send the sells, and plan the buys at
    once when no sell is placed or still working; they are sent once every
    bought security has a price. A target with no price at all waits in
    pending, outside the plan, as fresh_universe.py's unpriced targets do;
    a holding with none is sold by an order tagged as the month's unpriced
    sale. A month whose buys were never sent is recorded as unfinished
    first, its sells left working, which this month's plan nets."""
    fractional = ira_sizing(algo)
    _age_sells(algo)
    ira_unfinished(algo)
    month = _month(algo)
    held = _canonical({kvp.Key: int(kvp.Value.Quantity) for kvp in algo.Portfolio
                       if kvp.Value.Invested and kvp.Value.IsLong}, targets)
    syms = list(targets) + [s for s in held if s not in targets]
    name = namer(syms + [algo.spy])
    prices, unpriced = {}, []
    for s in syms:
        p = _previous_close(algo, closes, s)
        if p is None:
            unpriced.append(s)
        else:
            prices[s] = p
    working = {}
    for t in _open_sells(algo):
        left = -(float(t.Quantity) - float(t.QuantityFilled))
        working[name(t.Symbol)] = working.get(name(t.Symbol), 0) + int(left)
    nlv = float(algo.Portfolio.TotalPortfolioValue)
    plan_targets = {name(s): w for s, w in targets.items() if s in prices}
    plan_held = {name(s): q for s, q in held.items() if s in prices}
    plan_prices = {name(s): p for s, p in prices.items()}
    planner = ira_plan_fractional if fractional else ira_plan
    sells, buys, skipped = planner(plan_targets, plan_held, plan_prices, nlv, algo.REBALANCE_BAND,
                                   algo.PRICE_BAND, working)
    algo.pending, algo.pending_tickets = {s: targets[s] for s in unpriced if s in targets}, {}
    placed, refused, reserved = [], [], []
    for s in unpriced:
        if s not in targets:
            algo.Transactions.CancelOpenOrders(s)
            reserved.append(s)
    _sell_unpriced(algo, reserved, month, name, placed, refused)
    sym_of = {name(s): s for s in syms}
    for inst, q, _ in sells:
        _place(placed, refused, algo.MarketOrder(sym_of[inst], -q, tag=IRA_ORDER_PREFIX + month + " sell"), inst,
               "sell")
    waiting = bool(sells) or any(p[1] == "unpriced" for p in placed) or bool(_holding_sells(algo))
    algo.ira = {"month": month, "day": algo.Time.date(), "decision": algo.Time.strftime("%Y-%m-%d"), "nlv": nlv,
                "targets": plan_targets, "held": plan_held, "prices": plan_prices, "working": working,
                "unpriced": [name(s) for s in unpriced], "pending": [name(s) for s in unpriced if s in targets],
                "sells": sells, "buys": buys, "skipped": skipped,
                "sym_of": sym_of, "wait": algo.EXEC_DELAY if waiting else 0, "waited": 0, "for_sells": 0,
                "for_price": 0, "placed": placed, "refused": refused, "done": False, "reserved": reserved,
                "name": name, "pending_ids": {name(s): str(getattr(s, "ID", s)) for s in unpriced if s in targets}}
    if not waiting:
        if all(_priced(algo, sym_of[b[0]]) for b in buys):
            _ira_buys(algo)
        else:
            algo.ira["for_price"] = 1             # the next session's buy phase sends them


def _sell_unpriced(algo, reserved, month, name, placed, refused):
    """Sell each unpriced holding in ``reserved`` (its orders cancelled) in
    the shares no sell still working on it holds, so that a cancel not yet
    confirmed never sells it twice (CONTEXT.md, a sell sized net of every
    working or pending sell; ADR 0026 point 5). A name stays reserved while
    a sell still works on it, and the shares that sell held are sold once
    it has ended unfilled."""
    for s in list(reserved):
        working = sum(int(-(float(t.Quantity) - float(t.QuantityFilled))) for t in _open_sells(algo) if t.Symbol == s)
        free = int(algo.Portfolio[s].Quantity) - working
        if free > 0:
            _place(placed, refused, algo.MarketOrder(s, -free, tag=IRA_ORDER_PREFIX + month + " unpriced"), name(s),
                   "unpriced")
        if not working:
            reserved.remove(s)


def _place(placed, refused, ticket, inst, phase):
    """Record an order's ID by the name the export uses (the orders listing
    names a stock by its latest ticker, which a renamed stock no longer
    shares with the backtest's); an order QuantConnect refused has no ID of
    its own, so it is recorded apart, with the reason it gave."""
    order_id = getattr(ticket, "OrderId", None)
    if order_id is None:
        return
    if int(order_id) > 0:
        placed.append([inst, phase, int(order_id)])
        return
    response = getattr(getattr(ticket, "SubmitRequest", None), "Response", None)
    refused.append([inst, phase, str(getattr(response, "ErrorMessage", "") or "")])


def ira_buy_phase(algo):
    """Each session at 8:00: once EXEC_DELAY sessions have passed since the
    rebalance (none when it had no sell), no sell of any month still holds
    them (_holding_sells) and every bought security has a price (for at most PRICE_WAIT
    sessions), budget and send its buys. The sessions waited for each
    reason are counted, so that waited = the delay + for_sells + for_price."""
    _age_sells(algo)
    if getattr(algo, "ira_backlog", None):
        ira_export(algo, None)
    q = getattr(algo, "ira", None)
    if not q or q["done"] or algo.Time.date() == q["day"]:
        return
    q["waited"] += 1
    _sell_unpriced(algo, q["reserved"], q["month"], q["name"], q["placed"], q["refused"])
    if q["waited"] < q["wait"]:
        return
    if _holding_sells(algo):
        q["for_sells"] += 1
        return
    if q["for_price"] < PRICE_WAIT and not all(_priced(algo, q["sym_of"][b[0]]) for b in q["buys"]):
        q["for_price"] += 1
        return
    _ira_buys(algo)


def _record(algo, q):
    record = {k: q[k] for k in ("month", "decision", "nlv", "targets", "held", "prices", "working", "unpriced",
                                "sells", "buys", "skipped", "waited", "for_sells", "for_price", "placed",
                                "refused", "pending", "pending_ids")}
    record.update({"v": IRA_VERSION, "buy_session": algo.Time.strftime("%Y-%m-%d"), "delay": algo.EXEC_DELAY,
                   "band": algo.REBALANCE_BAND, "price_band": algo.PRICE_BAND, "max_fees": algo.MAX_FEES})
    return record


def ira_export(algo, record):
    """Send ``record`` (None: nothing new) after every IRA record held back,
    oldest first, each on its own cancelled carrier. A record whose carrier
    QuantConnect refuses is held back and sent again before the next one, at
    each session's buy phase and at the run's end, so that a phase replaced
    by the next rebalance never loses its only export (AGENTS.md rule 6)."""
    algo.ira_backlog = getattr(algo, "ira_backlog", []) + ([IRA_PREFIX + _dumps(record)] if record else [])
    while algo.ira_backlog and attach(algo, algo.ira_backlog[0], dummy=True, keep=True):
        algo.ira_backlog.pop(0)


def ira_unfinished(algo):
    """Record a month whose buys were never sent, as unfinished, on the
    session it was given up (the next rebalance's, or the run's end), so
    that its plan and orders are not lost; once. Any record held back is
    sent first."""
    q = getattr(algo, "ira", None)
    if not q or q["done"]:
        ira_export(algo, None)
        return
    record = _record(algo, q)
    record.update({"budget": 0.0, "scale": 0.0, "kept": [], "scaled_skipped": [], "unplaced": [],
                   "unfinished": True})
    if ira_sizing(algo):
        # No buy phase: cash and ratio 0; sized to be planned as D7-F.
        record.update(_d7f_fields(algo, 0.0, float(algo.CASH_BUFFER_FRACTION * q["nlv"]), Fraction(0)))
    q["done"] = True
    ira_export(algo, record)


def _ira_buys(algo):
    q = algo.ira
    cash = budget = float(algo.Portfolio.Cash)
    d7f = ira_sizing(algo)
    if d7f:
        # ADR 0026, 2026-10-31: max(0, cash - fraction x decision NLV)
        # (orderplan.CashBuffer); each buy carries the slack.
        buffer = float(algo.CASH_BUFFER_FRACTION * q["nlv"])
        budget = max(budget - buffer, 0.0)
        kept, scaled_skipped, scale, ratio = scale_buys_fractional(q["buys"], budget, algo.MAX_FEES,
                                                                    algo.ROUNDING_SLACK)
    else:
        kept, scaled_skipped, scale = scale_buys(q["buys"], budget, algo.MAX_FEES)
    unplaced = []
    for inst, n, _ in kept:
        if _priced(algo, q["sym_of"][inst]):
            _place(q["placed"], q["refused"],
                   algo.MarketOrder(q["sym_of"][inst], n, tag=IRA_ORDER_PREFIX + q["month"] + " buy"), inst, "buy")
        else:
            unplaced.append(inst)
    record = _record(algo, q)
    record.update({"budget": budget, "scale": scale, "kept": [[i, n] for i, n, _ in kept],
                   "scaled_skipped": scaled_skipped, "unplaced": unplaced, "unfinished": False})
    if d7f:
        record.update(_d7f_fields(algo, cash, buffer, ratio))
    q["done"] = True
    ira_export(algo, record)

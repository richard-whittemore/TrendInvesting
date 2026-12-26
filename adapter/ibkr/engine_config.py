"""The engine's hashed target-weight configuration, read for the adapter's limit check (ADR 0026 point 3).

ADR 0026 point 3: the adapter checks the same values, from the same hashed
configuration, before calling IBKR. load_limits reads the file the engine
runs with, derives its hash exactly as the engine does and returns its
limits only when that hash equals the configuration hash the run's
journal header records. Anything else raises ConfigurationRefused, and
the adapter sends nothing (fail closed).

configuration_hash is a port of the engine's TargetWeightConfigurationHash
(ADR 0016's derivation): SHA-256 over "target-weight-configuration/v" +
the schema version + "\n" + the canonical JSON of the payload, hex encoded
and prefixed "sha256:". Invariants the port keeps, each pinned against the
engine's golden hashes in tests/test_engine_config.py:
- the canonical encoder writes every field of a struct, zero or omitted
  ones included, with object keys sorted and arrays in order;
- floats are written as Go's strconv.FormatFloat(f, 'g', -1, 64);
- the execution section is the fixed map the engine builds, not the
  struct: fractional_increment and rounding_slack_per_order only under the
  fractional quantity rule, cash_buffer_fraction and account_type only
  when set;
- a field the engine does not know is refused, as the engine's strict
  decoder refuses it.
A field added to the engine's configuration must be added to _SCHEMA here;
until it is, a file carrying it is refused, never hashed wrongly.
"""
import hashlib
import json
from datetime import timedelta
from decimal import Decimal

from limits import Limits


class ConfigurationRefused(ValueError):
    """The engine's configuration cannot be used: unreadable, unknown to this port, or its hash differs."""


SCHEMA_VERSION = 7
FRACTIONAL_SCHEMA_VERSION = 8
FRACTIONAL = "fractional"
MINIMUM_LOT = "minimum-lot"
DEFAULT_FRACTIONAL_INCREMENT = "0.0001"
DEFAULT_ROUNDING_SLACK = 0.10
DEFAULT_MOMENTUM_CASH_BUFFER = 0.01
MOMENTUM = "momentum"
LIVE = "live"
CASH_ACCOUNT = "cash-account"
ACCOUNT_TYPE_CASH = "cash"
ACCOUNT_TYPE_MARGIN = "margin"
CASH_RULES = ("settled-cash", "total-cash", CASH_ACCOUNT)

# Each struct's JSON field names and kinds, as the engine declares them
# (internal/event/target_weight_configuration.go).
_SCHEMA = {
    "payload": {"strategy_id": "str", "account_id": "str", "mode": "str", "adapter": "str",
                "boost": "boost", "momentum": "momentum", "glide": "glide", "limits": "limits"},
    "boost": {"instrument_id": "str", "invested_fraction": "float", "boost_size": "float", "rsi_period": "int",
              "rsi_entry": "float", "trend_days": "int", "exit_sma": "int", "warm_up_start": "str"},
    "momentum": {"rule": "str", "listing_type": "str", "universe_size": "int", "min_price": "float",
                 "score_lookback": "int", "score_skip": "int", "volatility_returns": "int", "top_n": "int",
                 "sector_cap": "int", "inverse_volatility": "bool", "invested": "float",
                 "trend_instrument": "str", "trend_closes": "int", "risk_off_instrument": "str",
                 "risk_off_fraction": "float", "rebalance_band": "float", "universe_source": "str",
                 "sector_sources": ["str"], "universe_input": "str", "max_unlabelled_share": "float"},
    "glide": {"anchors": ["anchor"], "retirement_age_years": "int", "bond_funds": ["bond_fund"], "birth": "str"},
    "anchor": {"age_years": "int", "share": "float"},
    "bond_fund": {"instrument_id": "str", "fraction": "float"},
    "limits": {"max_exposure": "float", "max_orders_per_decision": "int", "max_order_fraction": "float",
               "price_band": "float", "excess_liquidity_warning": "float", "excess_liquidity_urgent": "float",
               "excess_liquidity_stale_minutes": "int"},
}
_EXECUTION = {"cash_buffer_fraction": "float", "cash_rule": "str", "account_type": "str", "share_quantity": "str",
              "fractional_increment": "str", "rounding_slack_per_order": "float", "max_fees_per_order": "float",
              "max_snapshot_age_minutes": "int"}


def go_float(value):
    """value as Go's strconv.FormatFloat(value, 'g', -1, 64) writes it: shortest digits, exponent form below 1e-4 or from 1e6."""
    value = float(value)
    if value == 0:
        return "-0" if str(value).startswith("-") else "0"
    sign = "-" if value < 0 else ""
    digits_tuple = Decimal(repr(abs(value))).normalize().as_tuple()
    digits = "".join(str(d) for d in digits_tuple.digits)
    point = len(digits) + digits_tuple.exponent  # position of the decimal point
    exp = point - 1
    if exp < -4 or exp >= 6:
        mantissa = digits[0] + ("." + digits[1:] if len(digits) > 1 else "")
        return "{}{}e{}{:02d}".format(sign, mantissa, "-" if exp < 0 else "+", abs(exp))
    if point <= 0:
        return sign + "0." + "0" * (-point) + digits
    if point >= len(digits):
        return sign + digits + "0" * (point - len(digits))
    return sign + digits[:point] + "." + digits[point:]


_GO_ESCAPES = {"<": "\\u003c", ">": "\\u003e", "&": "\\u0026", "\u2028": "\\u2028", "\u2029": "\\u2029"}


def _string(value):
    """value quoted as Go's encoding/json.Marshal quotes it: HTML characters and U+2028/U+2029 escaped."""
    quoted = json.dumps(value, ensure_ascii=False)
    return "".join(_GO_ESCAPES.get(ch, ch) for ch in quoted)


def _canonical(value):
    """Canonical JSON of an already-shaped value: dicts sorted by key, floats as Go writes them."""
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        return go_float(value)
    if isinstance(value, str):
        return _string(value)
    if isinstance(value, list):
        return "[" + ",".join(_canonical(v) for v in value) + "]"
    if isinstance(value, dict):
        return "{" + ",".join(_string(k) + ":" + _canonical(value[k]) for k in sorted(value)) + "}"
    raise ConfigurationRefused("cannot encode {!r}".format(value))


def _scalar(kind, value, where):
    if kind == "str":
        if value is None:
            return ""
        if isinstance(value, str):
            return value
    elif kind == "bool":
        if value is None:
            return False
        if isinstance(value, bool):
            return value
    elif kind == "int":
        if value is None:
            return 0
        if isinstance(value, int) and not isinstance(value, bool):
            return value
    elif kind == "float":
        if value is None:
            return 0.0
        if isinstance(value, (int, float)) and not isinstance(value, bool):
            return float(value)
    raise ConfigurationRefused("{} must be {}, not {!r}".format(where, kind, value))


def _shape(kind, value, where):
    """value filled out to the engine's struct: every field present, zero when absent."""
    if isinstance(kind, list):
        if value is None:
            return []
        if not isinstance(value, list):
            raise ConfigurationRefused("{} must be a list".format(where))
        return [_shape(kind[0], v, "{}[{}]".format(where, i)) for i, v in enumerate(value)]
    if kind in _SCHEMA:
        fields = _SCHEMA[kind]
        if value is None:
            value = {}
        if not isinstance(value, dict):
            raise ConfigurationRefused("{} must be an object".format(where))
        unknown = sorted(set(value) - set(fields) - ({"execution"} if kind == "payload" else set()))
        if unknown:
            raise ConfigurationRefused("{} has fields the engine does not know: {}".format(where, ", ".join(unknown)))
        return {name: _shape(k, value.get(name), "{}.{}".format(where, name)) for name, k in fields.items()}
    return _scalar(kind, value, where)


def _execution(raw):
    if raw is None:
        raw = {}
    if not isinstance(raw, dict):
        raise ConfigurationRefused("execution must be an object")
    unknown = sorted(set(raw) - set(_EXECUTION))
    if unknown:
        raise ConfigurationRefused("execution has fields the engine does not know: {}".format(", ".join(unknown)))
    values = {}
    for name, kind in _EXECUTION.items():
        optional = name in ("cash_buffer_fraction", "rounding_slack_per_order")
        values[name] = None if optional and raw.get(name) is None else _scalar(kind, raw.get(name), "execution." + name)
    return values


def configuration_hash(payload):
    """The engine's configuration hash of payload, a decoded configuration file (ADR 0016)."""
    if not isinstance(payload, dict):
        raise ConfigurationRefused("the configuration must be a JSON object")
    shaped = _shape("payload", payload, "configuration")
    ex = _execution(payload.get("execution"))
    fractional = ex["share_quantity"] == FRACTIONAL
    execution = {"cash_rule": ex["cash_rule"], "share_quantity": ex["share_quantity"],
                 "max_fees_per_order": ex["max_fees_per_order"],
                 "max_snapshot_age_minutes": ex["max_snapshot_age_minutes"]}
    if fractional:
        execution["fractional_increment"] = ex["fractional_increment"] or DEFAULT_FRACTIONAL_INCREMENT
        slack = ex["rounding_slack_per_order"]
        execution["rounding_slack_per_order"] = DEFAULT_ROUNDING_SLACK if slack is None else slack
    if ex["account_type"]:
        execution["account_type"] = ex["account_type"]
    if ex["cash_buffer_fraction"] is not None:
        execution["cash_buffer_fraction"] = ex["cash_buffer_fraction"]
    shaped["execution"] = execution
    version = FRACTIONAL_SCHEMA_VERSION if fractional else SCHEMA_VERSION
    data = "target-weight-configuration/v{}\n".format(version) + _canonical(shaped)
    return "sha256:" + hashlib.sha256(data.encode("utf-8")).hexdigest()


def check_account_type(payload, ex):
    """Refuse the account-type and cash-rule combinations the engine refuses at load (ADR 0026, amendment of 2026-12-25).

    Permitted: cash with cash-account; margin or no type with total-cash or
    settled-cash. A Boost configuration states no account type. A live
    momentum configuration states its type, and a live cash-account one is
    refused until sales the run cannot see are covered. A cash-account
    configuration is D7-F only: with minimum-lot (D7-L) it is refused, fail
    closed, as the engine refuses it (ADR 0026, note of 2026-12-26,
    "cash-account is D7-F only").
    """
    rule, account_type = ex["cash_rule"], ex["account_type"]
    if payload.get("strategy_id") != MOMENTUM:
        if account_type:
            raise ConfigurationRefused("a boost configuration states no execution account type, not {!r}".format(
                account_type))
        return
    if rule not in CASH_RULES:
        raise ConfigurationRefused("execution cash rule {!r} is not one of {}".format(rule, ", ".join(CASH_RULES)))
    if account_type not in ("", ACCOUNT_TYPE_CASH, ACCOUNT_TYPE_MARGIN):
        raise ConfigurationRefused("execution account type {!r} is not cash or margin".format(account_type))
    if (rule == CASH_ACCOUNT) != (account_type == ACCOUNT_TYPE_CASH):
        raise ConfigurationRefused("execution cash rule {!r} with account type {!r} is not a permitted combination".format(
            rule, account_type))
    if rule == CASH_ACCOUNT and ex["share_quantity"] == MINIMUM_LOT:
        # Double quotes, as the engine's %q prints them: the manual quotes one
        # message for both (docs/manual/momentum.md, "From targets to orders:
        # the order planner").
        raise ConfigurationRefused('execution cash rule "{}" with share quantity "{}" is refused: a cash-account '
                                   'configuration is D7-F ("{}") only'.format(rule, MINIMUM_LOT, FRACTIONAL))
    if payload.get("mode") == LIVE:
        if not account_type:
            raise ConfigurationRefused("a live momentum configuration names its account type (cash or margin)")
        if rule == CASH_ACCOUNT:
            raise ConfigurationRefused("a live cash-account configuration is refused until sales the run cannot see "
                                       "are covered")


def load_limits(path, journal_hash):
    """The limits of the engine's configuration at path, if its hash equals journal_hash; else ConfigurationRefused.

    The engine's load-time default is applied first, as the engine applies
    it before hashing: a momentum file with no cash_buffer_fraction gets 0.01.
    """
    try:
        with open(path, encoding="utf-8") as handle:
            payload = json.load(handle)
    except (OSError, ValueError) as err:
        raise ConfigurationRefused("cannot read the engine configuration {}: {}".format(path, err)) from None
    if not isinstance(payload, dict):
        raise ConfigurationRefused("the engine configuration {} is not a JSON object".format(path))
    if payload.get("strategy_id") == MOMENTUM:
        execution = payload.setdefault("execution", {})
        if isinstance(execution, dict) and execution.get("cash_buffer_fraction") is None:
            execution["cash_buffer_fraction"] = DEFAULT_MOMENTUM_CASH_BUFFER
    got = configuration_hash(payload)
    if got != journal_hash:
        raise ConfigurationRefused("the engine configuration {} has hash {}, but the run's journal records {}".format(
            path, got, journal_hash))
    lim = _shape("limits", payload.get("limits"), "limits")
    ex = _execution(payload.get("execution"))
    check_account_type(payload, ex)
    return Limits(max_exposure=lim["max_exposure"], max_orders_per_decision=lim["max_orders_per_decision"],
                  max_order_fraction=lim["max_order_fraction"], price_band=lim["price_band"],
                  max_snapshot_age=timedelta(minutes=ex["max_snapshot_age_minutes"]),
                  cash_account=payload.get("strategy_id") == MOMENTUM,
                  max_fees_per_order=ex["max_fees_per_order"], cash_rule=ex["cash_rule"])

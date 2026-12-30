"""Which of IBKR's reports, as the adapter records them, this build can read: every version ever written, no other.

A fill and an order lifecycle report are read back long after they were
written: from each earlier run's durable log of the chain (ADR 0027), the
outbox, the held reports and the settlements. So a reader takes every version
kinds.VENUE_REPORT_VERSIONS lists for the report's quantity scale, and
refuses any other rather than guess what it means (ADR 0015; fail closed,
AGENTS.md). Today's versions are what the adapter writes, never all it reads.
"""
from quantities import valid_scale
from wire import kinds


def reads(event_type, version, payload):
    """Whether version is one the adapter has ever written for an event_type report at the payload's quantity scale.

    An unknown scale never falls back to whole shares (ADR 0026, D7-F).
    """
    if type(version) is not int or not isinstance(payload, dict):
        return False
    scale = payload.get("quantity_scale", 0)
    return valid_scale(scale) and version in kinds.VENUE_REPORT_VERSIONS[event_type][scale]


def listed(event_type):
    """Every version the adapter has ever written for event_type, at any quantity scale, in order."""
    return sorted({v for versions in kinds.VENUE_REPORT_VERSIONS[event_type].values() for v in versions})


def unlisted(input_id, event_type, version, payload, *, shown=None):
    """What to say of a report of IBKR's at a version this build does not know, and the way out; "" for any other record.

    It names the input, the order when the report gives one, and the
    version (docs/manual/order-lifecycle.md, "After a refused report"). A
    report at a known version that does not validate is not one: no other
    build reads it. When supplied, shown(field, value) formats only the
    diagnostic, after the version decision (ADR 0028).
    """
    if event_type not in kinds.VENUE_REPORT_VERSIONS or (type(version) is int and version in listed(event_type)):
        return ""
    order = payload.get("client_order_id") if isinstance(payload, dict) else None
    if shown is not None:
        input_id = shown("id", input_id)
        version = shown("schema_version", version)
        if isinstance(order, str) and order:
            order = shown("client_order_id", order)
    named = "on order {}".format(order) if isinstance(order, str) and order else "which names no order"
    return ("input {} is a report from IBKR, {} version {}, {}, and this build reads only versions {} of it. Treat the "
            "order as sent: look for it at IBKR first. Then install the adapter and data job build that reads version "
            "{}, and an engine that reads it, and do the usual fresh run, stating the book you read at IBKR "
            "(docs/manual/order-lifecycle.md, \"After a refused report\")".format(
                input_id, event_type, version, named, " and ".join(map(str, listed(event_type))), version))


def problem(input_id, event_type, version, payload, *, shown=None):
    """Why a record is a report of IBKR's this build does not read (unlisted, or a version and scale that disagree), or ""."""
    if event_type not in kinds.VENUE_REPORT_VERSIONS or reads(event_type, version, payload):
        return ""
    unread = unlisted(input_id, event_type, version, payload, shown=shown)
    if unread:
        return unread
    if shown is not None:
        input_id = shown("id", input_id)
        version = shown("schema_version", version)
    return "input {} is {} version {}, whose version and quantity_scale disagree".format(input_id, event_type, version)

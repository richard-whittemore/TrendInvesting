"""The event types and schema versions the adapter writes and reads, from the one table (adapter/marketdata/kinds.py).

A module unpacks or indexes the pair it uses, so it does not write the
version a second time (ADR 0015). account.py, cli.py and loop.py still hold
some versions of their own. Nothing of the adapter is imported here, so every
module of it can import this one.
"""
import importlib.util
import os

_LOADED = {}


def marketdata_module(name):
    """The data job's module adapter/marketdata/<name>.py, loaded from its file, once per process.

    The adapter is installed beside it in the same layout (provision.sh
    adapter), so the data job and the adapter share one reader of the
    engine's durable log and of a stream file (engine_log.py), one NYSE
    calendar (nyse_calendar.py) and one table of the inputs a stream delivers (kinds.py).
    """
    if name not in _LOADED:
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "marketdata", name + ".py")
        spec = importlib.util.spec_from_file_location("marketdata_" + name, path)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        _LOADED[name] = module
    return _LOADED[name]


kinds = marketdata_module("kinds")

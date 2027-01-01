"""The saved order-ID high-water mark: the highest IBKR order ID this engine's client ID has used, kept on disk.

IBKR's API order IDs restart low and have come back on later days, so the
sender places each order above every ID its client ID has used
(docs/manual/ibkr-adapter.md, "The saved order number"). The report journal
knows only the IDs in the runs read at start (relay.run_logs), which leaves
out an older run whose orders have all ended. This file holds the rest: it
lies beside the pending file and no run's end touches it.

The rules, each failing closed (AGENTS.md):
  - an ID is saved before the order it numbers is handed to IB Gateway
    (reserve), so a stop in between wastes the ID and never uses it twice;
  - a save that fails sends nothing (OrderIDNotSaved);
  - the mark never goes down;
  - no file means no mark yet (the first start of a version that keeps
    one), and the journal's highest ID is the floor alone; a file that is
    there but is not exactly what this module writes refuses the start
    (OrderIDMarkInvalid) and is left as it was.

IBKR assigns order IDs per client ID (orders.order_key), so the file names
the client ID its mark belongs to, and another's is refused: taking its mark
over would lose it for the client that wrote it. It names no account: the
mark only rises, so one carried to another account is at worst too high,
which is safe.

The file is one JSON object with exactly these keys: version (1), client_id,
and order_id, 1 to MAX_ORDER_ID. It is read and written only while the
adapter holds the pending file's lock (relay.Relay.holds).
"""
import json

from flex import _write_whole
from relay import HandoverUnconfirmed
from sender import MAX_ORDER_ID

MARK_SUFFIX = ".order-id"
MARK_VERSION = 1
FIELDS = ("client_id", "order_id", "version")


class OrderIDMarkInvalid(ValueError):
    """The saved order-ID mark cannot be read, is not this client ID's, or cannot be saved at start; the adapter does not start."""


class OrderIDNotSaved(HandoverUnconfirmed):
    """An order's IBKR order ID could not be saved as used, so this hand-over gave IB Gateway nothing.

    Raised after the relay's mark "about to send", so that mark stays and the
    adapter stops for a person; handed_over is False, which the relay records
    for resolve's resend or not-handed-over decision, as for
    relay.HandoverStalled. Whether the ID reached the disk is not known (a
    save can fail after its rename), and need not be: either way it numbered
    no order.
    """

    handed_over = False

    def __init__(self, client_order_id, order_id, path, why):
        Exception.__init__(self, (
            "order {0}: IBKR order ID {1} could not be saved as used in {2} ({3}), so nothing was handed to IB Gateway "
            "in this attempt. The file may or may not hold {1} now. The order is not taken as sent and nothing else is "
            "sent. With the cause mended and the adapter stopped, first check IBKR's open orders, executions and "
            "order history for orderRef {0}. If any check is incomplete or unclear, leave the adapter stopped and ask. "
            "If IBKR shows the order at all, run sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE "
            "{0} --sent --reason \"IBKR shows the order\". "
            "If there is no trace and the order was committed in today's session (New York date) "
            "and is still wanted, run sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE {0} "
            "--resend --reason \"Order ID save failed and IBKR shows no order\". Add --journal ENGINE_LOG if a fill, "
            "cancel or refusal released the order. The permission is dated and expires that day. If there is no trace "
            "and either it is a later day or the order is no longer wanted, run sudo -u ti-trader python3 "
            "adapter/ibkr/relay.py resolve PENDING_FILE {0} --not-handed-over --reason \"Order ID save failed and "
            "IBKR shows no order\". If the relay did not record the failed hand-over, --not-handed-over is refused. "
            "Leave the adapter stopped and ask. After --not-handed-over, or after --sent for an order IBKR shows "
            "cancelled, expired or with no trace, follow the manual to settle the engine side (docs/manual/ibkr-adapter.md, \"The engine side of an order IBKR will never report on\")."
        ).format(client_order_id, order_id, path, why))
        self.client_order_id = client_order_id


class OrderIDMark:
    """client_id's saved mark at path; owns_lock returns whether the adapter holds the pending file's lock."""

    def __init__(self, path, client_id, owns_lock):
        self.path = path
        self._client_id = client_id
        self._owns_lock = owns_lock
        # None until load has read the file: nothing is saved over a mark not read.
        self._mark = None

    def load(self):
        """Read the saved mark and return it, 0 when there is no file.

        OrderIDMarkInvalid for anything not written here, or without the lock.
        """
        if not self._owns_lock():
            raise self._invalid("it is not read while this adapter does not hold its exclusive lock")
        try:
            with open(self.path, encoding="utf-8") as f:
                saved = json.load(f, object_pairs_hook=_once)
        except FileNotFoundError:
            self._mark = 0
            return 0
        except (OSError, ValueError, RecursionError) as err:
            raise self._invalid("it cannot be read ({})".format(err)) from None
        if (not isinstance(saved, dict) or tuple(sorted(saved)) != FIELDS
                or any(type(value) is not int for value in saved.values()) or saved["version"] != MARK_VERSION
                or not 1 <= saved["order_id"] <= MAX_ORDER_ID):
            raise self._invalid("it is not a mark as this adapter writes one")
        if saved["client_id"] != self._client_id:
            raise self._invalid("it is the mark of client ID {}, and this adapter is client ID {}".format(
                saved["client_id"], self._client_id))
        self._mark = saved["order_id"]
        return self._mark

    def raise_to(self, order_id):
        """Save order_id, an ID the journal or a held report names, if it is above the mark; OrderIDMarkInvalid if it cannot be saved."""
        if self._mark is not None and order_id <= self._mark:
            return
        try:
            self._save(order_id)
        except (OSError, ValueError) as err:
            raise OrderIDMarkInvalid(
                "the highest order ID journalled, {}, could not be saved in {} ({}); the adapter does not start "
                "(docs/manual/ibkr-adapter.md, \"The saved order number\")".format(order_id, self.path, err)) from None

    def reserve(self, order_id, client_order_id):
        """Save order_id as used, durably, before client_order_id's order is placed under it; OrderIDNotSaved otherwise."""
        try:
            self._save(order_id)
        except (OSError, ValueError) as err:
            raise OrderIDNotSaved(client_order_id, order_id, self.path, err) from err

    def _save(self, order_id):
        """Write order_id as the mark: synced, renamed into place, its folder synced. ValueError unless it is a rise."""
        if self._mark is None:
            raise ValueError("the saved mark has not been read")
        if not self._owns_lock():
            raise ValueError("this adapter does not hold its exclusive lock")
        if type(order_id) is not int or not self._mark < order_id <= MAX_ORDER_ID:
            raise ValueError("an order ID to save is above the mark, {}, and at most {}".format(
                self._mark, MAX_ORDER_ID))
        _write_whole(self.path, json.dumps(
            {"version": MARK_VERSION, "client_id": self._client_id, "order_id": order_id}, separators=(",", ":")))
        self._mark = order_id

    def _invalid(self, why):
        return OrderIDMarkInvalid(
            "the saved order-ID mark {}: {}. Without it the adapter cannot tell which order IDs it has used, so it "
            "does not start and nothing is sent (docs/manual/ibkr-adapter.md, \"The saved order number\")".format(
                self.path, why))


def _once(pairs):
    """A JSON object's pairs as a dict; ValueError for a key given twice, whose first value json would drop."""
    keys = [key for key, _ in pairs]
    if len(set(keys)) != len(keys):
        raise ValueError("a key is given twice")
    return dict(pairs)

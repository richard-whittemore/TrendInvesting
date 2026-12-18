"""The Massive stand-in's replies pass the same page checks ti-data applies to
Massive's own, so a rehearsal fails only for what it is meant to catch
(manual, Market data, Recording)."""

import datetime as dt
import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(os.path.dirname(HERE)))

from adapter.marketdata import massive, steps  # noqa: E402

spec = importlib.util.spec_from_file_location("massive_standin", os.path.join(HERE, "massive-standin.py"))
standin = importlib.util.module_from_spec(spec)
spec.loader.exec_module(standin)


class StandinReplies(unittest.TestCase):
    def test_grouped_reply_passes_the_page_checks(self):
        path = "/v2/aggs/grouped/locale/us/market/stocks/2026-12-17"
        body = standin.reply(path)
        self.assertIsNone(massive.check_page(path, body))
        self.assertEqual(body["resultsCount"], len(body["results"]))

    def test_grouped_reply_passes_the_session_bar_checks(self):
        session = dt.date(2026, 12, 17)
        body = standin.reply("/v2/aggs/grouped/locale/us/market/stocks/" + session.isoformat())
        self.assertEqual(steps.grouped_bars(body, session), body["results"])

    def test_reference_replies_pass_the_page_checks(self):
        for path in ("/v3/reference/splits", "/v3/reference/dividends"):
            with self.subTest(path=path):
                self.assertIsNone(massive.check_page(path, standin.reply(path)))

    def test_ti_data_still_refuses_a_grouped_reply_without_its_count(self):
        path = "/v2/aggs/grouped/locale/us/market/stocks/2026-12-17"
        body = dict(standin.reply(path))
        body.pop("resultsCount", None)
        with self.assertRaises(massive.MarketDataError):
            massive.check_page(path, body)

    def test_unknown_endpoint_has_no_reply(self):
        self.assertIsNone(standin.reply("/v2/aggs/ticker/SPY/range/1/day/2026-01-01/2026-12-17"))


if __name__ == "__main__":
    unittest.main()

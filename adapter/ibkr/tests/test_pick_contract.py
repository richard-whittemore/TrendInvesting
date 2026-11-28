"""Synthetic journal contracts at the sending boundary (ADR 0026 point 3)."""
import hashlib
import json
import sys
import tempfile
import unittest
from datetime import date
from decimal import Decimal
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
from engine_double import LoggedEngine
import relay
from sender import UnsendableOrder, request_shape, release_to_request


class PickContractTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = str(Path(directory.name) / 'engine.log')
        self.order = dict(client_order_id='pick-1', account_id='DU0000000', instrument_id='XYZ',
                          side='buy', quantity=12345, quantity_scale=10000, limit_price=12,
                          mode='paper', send=True)
        self.engine = LoggedEngine(self.path, {'release': [dict(type=relay.RELEASED, payload=self.order)]})

    def append(self, ident, event_type='market.mark.recorded', version=3, **changes):
        contract = dict(con_id=101, exchange='SMART', primary_exchange='NASDAQ', currency='USD')
        contract.update(changes)
        payload = dict(instrument_id='XYZ', price=12, contract=contract)
        raw = json.dumps(payload, separators=(',', ':')).encode()
        self.engine.decide(dict(id=ident, type=event_type, schema_version=version, envelope_version=1,
                                sequence=self.engine.next_sequence, payload=payload,
                                payload_hash=hashlib.sha256(raw).hexdigest(), source='test',
                                configuration_hash=self.engine.configuration_hash,
                                strategy_version=self.engine.strategy_version,
                                event_time='2026-10-17T13:30:00Z', recorded_at='2026-10-17T13:30:00Z'))

    def request(self, con_ids=None, lookup=None):
        return release_to_request(self.order, 'paper', con_ids or {}, date(2026, 10, 17),
                                  recorded_contracts=lookup or relay.ReleasedContracts(self.path))

    def test_mark_only_fractional_request_and_minimal_ibkr_contract(self):
        self.append('mark')
        self.append('release', 'market.session.closed')
        request = self.request()
        self.assertEqual(request.con_id, 101)
        self.assertEqual(request.quantity, Decimal('1.2345'))
        self.assertEqual(request.quantity_scale, 10000)
        contract, _ = request_shape(request)
        self.assertEqual(vars(contract), dict(conId=101, symbol='XYZ', secType='STK', currency='USD', exchange='SMART'))

    def test_latest_mark_before_release_excludes_later_mark(self):
        self.append('first', con_id=101)
        self.append('second', con_id=202)
        self.append('release', 'market.session.closed')
        self.append('after', con_id=303)
        self.assertEqual(self.request().con_id, 202)

    def test_configured_contract_agrees_or_refuses_both_ids(self):
        self.append('mark')
        self.append('release', 'market.session.closed')
        self.assertEqual(self.request({'XYZ': 101}).con_id, 101)
        with self.assertRaisesRegex(UnsendableOrder, 'IBKR resolved it to conId 101, but the configuration names 202'):
            self.request({'XYZ': 202})

    def test_legacy_marks_do_not_name_a_contract(self):
        self.append('v1', version=1)
        self.append('v2', version=2)
        self.append('release', 'market.session.closed')
        with self.assertRaisesRegex(UnsendableOrder, 'neither the configuration nor a recorded mark'):
            self.request()
        self.assertEqual(self.request({'XYZ': 404}).con_id, 404)

    def test_invalid_recorded_contract_is_refused_even_when_configured(self):
        for changes in (dict(exchange='NYSE'), dict(currency='CAD'), dict(con_id=0),
                        dict(primary_exchange=''), dict(con_id=True), dict(con_id=1.5)):
            with self.subTest(changes=changes):
                self.setUp()
                self.append('invalid', **changes)
                self.append('release', 'market.session.closed')
                for configured in ({}, {'XYZ': 101}):
                    with self.assertRaisesRegex(UnsendableOrder, 'invalid recorded contract'):
                        self.request(configured)

    def test_index_reused_until_log_changes_and_release_keeps_its_contract(self):
        self.append('mark')
        self.append('release', 'market.session.closed')
        lookup = relay.ReleasedContracts(self.path)
        with mock.patch.object(relay, '_committed_groups', wraps=relay._committed_groups) as read:
            self.assertEqual(self.request(lookup=lookup).con_id, 101)
            self.assertEqual(self.request(lookup=lookup).con_id, 101)
            self.assertEqual(read.call_count, 1)
            self.append('later', con_id=202)
            self.assertEqual(self.request(lookup=lookup).con_id, 101)
            self.assertEqual(read.call_count, 2)

"""Check the IRA dry-run gate against synthetic durable records (ADR 0026, ADR 0027)."""
import hashlib
import importlib.util
import json
import re
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
DATA = ROOT / 'cmd/engine/testdata'
# The plain month log only: a variant (a held book, a refused order) carries a
# suffix after its rules version (docs/manual/shadow-replay.md).
MONTH = max((p for p in (DATA / 'shadow-replay').glob('momentum-*.log')
             if re.fullmatch(r'momentum-\d+\.\d+\.\d+', p.stem)),
            key=lambda p: tuple(map(int, p.stem.removeprefix('momentum-').split('.'))))
# The configuration the latest committed log was recorded with: D7-F, since a
# D7-L configuration is refused at start (ADR 0026, point 2 "D7-L").
CONFIG = DATA / 'momentum-d7f-dry-run.json'
CLOSE = '2025-01-31T21:00:00Z'
SPEC = importlib.util.spec_from_file_location('engine_log', ROOT / 'adapter/marketdata/engine_log.py')
log = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(log)


def compact(obj):
    return json.dumps(obj, separators=(',', ':')).encode()


def synthetic_log(path, header, groups):
    """Recompute the chain so a bad decision fails its own check (ADR 0027)."""
    chain = log.chain_seed(header)
    lines = [compact(header)]
    n = 0
    for group in groups:
        for _, kind, env in group:
            n += 1
            raw = compact(env['payload'])
            env['payload_hash'] = hashlib.sha256(raw).hexdigest()
            chain = log.chain_next(chain, kind, env, raw)
            commit = dict(sequence=n, record_hash='sha256:' + chain.hex())
            lines.append(compact(dict(record=dict(commit, kind=kind, envelope=env))))
        lines.append(compact(dict(commit=commit)))
    path.write_bytes(b'\n'.join(lines) + b'\n')
    return commit['record_hash']


class MonthGate(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.checker = Path(temp.name) / 'check'
        subprocess.run(['go', 'build', '-o', cls.checker, './scripts/ira-month-check'], cwd=ROOT, check=True)

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.folder = Path(temp.name)
        self.config = self.folder / 'trad-ira.config'
        self.config.write_bytes(CONFIG.read_bytes())
        self.path = self.folder / 'month.log'
        self.path.write_bytes(MONTH.read_bytes())

    def check(self, failure=None, close=CLOSE, stamp='test-build'):
        before = {p: p.read_bytes() for p in self.folder.iterdir()}
        result = subprocess.run([self.checker, self.config, stamp, self.path, close],
                                text=True, capture_output=True, timeout=15)
        self.assertEqual(before, {p: p.read_bytes() for p in self.folder.iterdir()})
        if failure:
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stderr, f'IRA rehearsal pending: {failure}\n')
        else:
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(CLOSE, result.stdout)

    def test_installed_identity_and_month_end(self):
        self.check()
        self.check('installed strategy version differs', stamp='other')
        self.check('month-end close and following session not proved', close='2025-01-30T21:00:00Z')
        self.check('month-end close and following session not proved', close='2025-01-31T20:00:00Z')
        original = self.config.read_bytes()
        config = json.loads(original)
        config['limits']['max_order_fraction'] = 0.5
        self.config.write_bytes(compact(config))
        self.check('installed configuration or hash differs')
        config = json.loads(original)
        config['mode'] = 'paper'
        self.config.write_bytes(compact(config))
        self.check('expected a valid Momentum dry-run configuration')

    def test_committed_records_only(self):
        self.path.write_bytes(MONTH.read_bytes().split(b'{"stopped":')[0] + b'{"record":')
        self.check()
        raw = MONTH.read_bytes()
        line = next(i for i, row in enumerate(raw.splitlines(), 1) if b'"send":false' in row)
        self.path.write_bytes(raw.replace(b'"send":false', b'"send":true', 1))
        self.check(f'invalid durable log at line {line}')

    def test_clean_decision_and_order_links(self):
        for kind, change, failure in [
            ('market.session.calendar', {'sessions': ['2025-01-31']}, 'month-end close and following session not proved'),
            ('account.snapshot', {'account_id': 'different'}, 'invalid input or different account'),
            ('account.snapshot', {'account_id': None}, 'invalid input or different account'),
            ('strategy.targets.decided', {'outcome': 'withheld'}, 'withheld decision or picks'),
            ('strategy.targets.decided', {'withheld_picks': [{}]}, 'withheld decision or picks'),
            ('risk.order.released', {'send': True, 'tag': 'other'}, 'release without send=false'),
            ('risk.order.released', {'send': None}, 'release without send=false'),
            ('risk.order.released', {'plan_id': 'order-planned:missing'}, 'release does not name its earlier plan'),
            ('strategy.order.planned', {'client_order_id': ''}, 'missing, duplicate or inconsistent order identity'),
        ]:
            with self.subTest(change=change):
                month = log.read(MONTH)
                row = next(e for g in month.groups for _, _, e in g if e['type'] == kind)
                row['payload'].update(change)
                synthetic_log(self.path, month.header, month.groups)
                self.check(failure)

    def test_duplicate_decision_collision_broken_reference_and_refusal_scope(self):
        for problem, failure in [
            ('decision', 'duplicate decision'),
            ('identity', 'missing, duplicate or inconsistent order identity'),
            ('reference', 'unresolved order reference'),
            ('refused', 'order refused for this decision'),
            ('other month', None),
        ]:
            with self.subTest(problem=problem):
                month = log.read(MONTH)
                group = next(g for g in month.groups if any(e['type'] == 'strategy.targets.decided' for _, _, e in g))
                target, plan, released = [next(r for r in group if r[2]['type'] == kind) for kind in
                                          ('strategy.targets.decided', 'strategy.order.planned', 'risk.order.released')]
                if problem == 'decision':
                    group.append(target)
                elif problem == 'identity':
                    group.append(plan)
                elif problem == 'reference':
                    plan[2]['causation_id'] = 'order-planned:missing'
                else:
                    released[2]['type'] = 'risk.order.refused'
                    released[2]['id'] = released[2]['id'].replace('released', 'refused')
                    if problem == 'other month':
                        released[2]['payload']['tag'] = 'other'
                synthetic_log(self.path, month.header, month.groups)
                self.check(failure)

    def test_approval_must_be_second_and_bind_the_predecessor(self):
        month = log.read(MONTH)
        prev = self.folder / 'earlier.log'
        first = month.groups[0][0][2]
        earlier = dict(first, event_time='2024-12-01T21:00:00Z')
        final = synthetic_log(prev, month.header, [[(0, 'input', earlier)]])
        approval = dict(account_id='trad-ira', previous_log=prev.name, previous_log_final_hash=final,
                        incident_id='', approved_by='synthetic-owner', approved_at='2025-01-02T13:00:00Z',
                        boost=None, momentum=dict(rebalance_in_progress=None), incident_in_force=None,
                        starting_book=dict(positions=[], total_cash=10000, currency='USD'))
        row = dict(first, id='approval', type='operator.run.approved', schema_version=8, payload=approval)
        month.groups.insert(1, [(0, 'input', row)])
        synthetic_log(self.path, month.header, month.groups)
        self.check()
        approval['previous_log_final_hash'] = 'sha256:' + '0' * 64
        synthetic_log(self.path, month.header, month.groups)
        self.check('approval final hash differs')
        approval['previous_log_final_hash'] = final
        month.groups.append(month.groups.pop(1))
        synthetic_log(self.path, month.header, month.groups)
        self.check('approval must be second')

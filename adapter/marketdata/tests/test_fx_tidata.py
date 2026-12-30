"""The momentum job records immutable ECB fixings; synthetic fixtures only."""
import datetime as dt
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import fx, record, steps, tidata
from marketdata.tests.test_encode import build, FIRST, LAST, IDENTITY
from marketdata.tests.test_fx import archive, synthetic_history
from marketdata.tests.test_fx_encode import set_currency, ranker
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import MomentumJob, encoded_bytes, sector_pages


class FXJobTest(unittest.TestCase):
    def invoke(self, job, get, now=None):
        out, err = io.StringIO(), io.StringIO()
        with mock.patch('sys.stdout', out), mock.patch('sys.stderr', err):
            code = tidata.main(job.argv('--backfill-from', '2026-11-23'), now=now or (lambda: after_settle(LAST)),
                               client_factory=lambda key: job.client, ranker=job.ranker,
                               sectors_get=sector_pages, fx_get=get)
        return code, err.getvalue()

    def test_fetches_history_records_and_outputs_skip_diagnostics(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=lambda reqs: [dict(session=r['universe']['session'], decision_session=False,
                                                           window=5, members=[]) for r in reqs])
            build(job.data)
            set_currency(job.data, 'ZZZ')
            calls = []
            def get(url):
                calls.append(url)
                return archive(synthetic_history('Date,USD,GBP\n2026-11-27,2,4\n')), url
            code, err = self.invoke(job, get)
            self.assertEqual(code, 0, err)
            for detail in ['excluded CCC', '2026-11-27', 'ZZZ', 'not covered', 'skipped']:
                self.assertIn(detail, err)
            self.assertEqual(calls, [fx.URL])
            path = next(job.data.glob(fx.KIND + '_*.json'))
            self.assertEqual(record.read(path)['source'], fx.SOURCE)
            code, err = self.invoke(job, get)
            self.assertEqual(code, 0, err)

    def test_a_skipped_dividend_is_written_beside_the_streams_for_the_dashboard(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=lambda reqs: [dict(session=r['universe']['session'], decision_session=False,
                                                           window=5, members=[]) for r in reqs])
            build(job.data)
            set_currency(job.data, 'ZZZ')
            code, err = self.invoke(job, lambda url: (archive(synthetic_history('Date,USD,GBP\n2026-11-27,2,4\n')), url))
            self.assertEqual(code, 0, err)
            path = job.streams / job.instance / tidata.SKIPPED_DIVIDENDS
            lines = [json.loads(line) for line in path.read_text().splitlines()]
            self.assertEqual(len(lines), 1)
            self.assertEqual({k: lines[0][k] for k in ('skipped_dividend_version', 'ticker', 'ex_date', 'currency')},
                             {'skipped_dividend_version': 1, 'ticker': 'CCC', 'ex_date': '2026-11-27',
                              'currency': 'ZZZ'})
            self.assertIn('not covered', lines[0]['reason'])
            self.assertEqual(lines[0]['as_of'], LAST.isoformat())

    def test_a_firing_with_no_skips_removes_the_old_file_and_a_repeat_firing_leaves_it(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'USD')
            stale = job.streams / job.instance / tidata.SKIPPED_DIVIDENDS
            stale.parent.mkdir(parents=True)
            stale.write_text('{"skipped_dividend_version":1}\n')
            code, err = self.invoke(job, lambda url: (b'bad zip', url))
            self.assertEqual(code, 0, err)
            self.assertFalse(stale.exists())
            stale.write_text('{"skipped_dividend_version":1}\n')
            code, err = self.invoke(job, lambda url: (b'bad zip', url))   # the session is already published
            self.assertEqual(code, 0, err)
            self.assertEqual(stale.read_text(), '{"skipped_dividend_version":1}\n')

    def test_two_skipped_dividends_of_one_ticker_and_date_both_appear(self):
        with tempfile.TemporaryDirectory() as d:
            rows = [dict(ticker='CCC', ex_date='2026-11-27', currency='ZZZ', reason='ordinary'),
                    dict(ticker='CCC', ex_date='2026-11-27', currency='ZZZ', reason='special')]
            tidata._write_skipped_dividends(d, rows, dt.date(2026, 11, 30))
            lines = [json.loads(x) for x in (Path(d) / tidata.SKIPPED_DIVIDENDS).read_text().splitlines()]
            self.assertEqual([x['reason'] for x in lines], ['ordinary', 'special'])

    def test_a_failed_stream_write_leaves_the_list_and_the_retry_publishes_both(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=lambda reqs: [dict(session=r['universe']['session'], decision_session=False,
                                                           window=5, members=[]) for r in reqs])
            build(job.data)
            set_currency(job.data, 'ZZZ')
            get = lambda url: (archive(synthetic_history('Date,USD,GBP\n2026-11-27,2,4\n')), url)
            skips = job.streams / job.instance / tidata.SKIPPED_DIVIDENDS
            with mock.patch.object(tidata.encode, 'write_stream', side_effect=OSError('disk full')):
                code, err = self.invoke(job, get)
            self.assertNotEqual(code, 0)
            self.assertFalse(job.path(LAST).exists())
            first = skips.read_text()
            self.assertIn('CCC', first)
            code, err = self.invoke(job, get)
            self.assertEqual(code, 0, err)
            self.assertTrue(job.path(LAST).exists())
            self.assertEqual(skips.read_text(), first)

    def test_a_no_skip_firing_whose_stream_write_fails_keeps_the_last_list(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'USD')
            skips = job.streams / job.instance / tidata.SKIPPED_DIVIDENDS
            skips.parent.mkdir(parents=True, exist_ok=True)
            last = '{"as_of":"2026-11-25","currency":"ZZZ","ex_date":"2026-11-20","reason":"not covered","skipped_dividend_version":1,"ticker":"CCC"}\n'
            skips.write_text(last)
            with mock.patch.object(tidata.encode, 'write_stream', side_effect=OSError('disk full')):
                code, err = self.invoke(job, lambda url: (b'bad zip', url))
            self.assertNotEqual(code, 0)
            self.assertFalse(job.path(LAST).exists())
            self.assertEqual(skips.read_text(), last)

    def test_a_run_with_no_skipped_dividend_writes_no_skip_file(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'USD')
            code, err = self.invoke(job, lambda url: (b'bad zip', url))
            self.assertEqual(code, 0, err)
            self.assertFalse((job.streams / job.instance / tidata.SKIPPED_DIVIDENDS).exists())

    def test_bad_ecb_download_uses_recordings_or_refuses_missing_rate(self):
        for currency in ('USD', 'GBP'):
            with self.subTest(currency=currency), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                set_currency(job.data, currency)
                code, err = self.invoke(job, lambda url: (b'bad zip', url))
                self.assertIn('ECB', err)
                self.assertIn('continuing with recorded fixings', err)
                self.assertEqual(code, 0 if currency == 'USD' else 1, err)
                self.assertEqual(job.path(LAST).exists(), currency == 'USD')

    def test_clock_not_later_than_latest_recording_warns_and_uses_existing_rates(self):
        text = synthetic_history('Date,USD,GBP\n2026-11-26,2,4\n2026-11-27,2,4\n')
        for seconds in (0, 1):
            with self.subTest(seconds=seconds), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                set_currency(job.data, 'GBP')
                steps.run_fx(LAST, job.data, get=lambda url: (archive(text), url),
                             now=lambda: after_settle(LAST) + dt.timedelta(seconds=seconds))
                before = {p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}
                code, err = self.invoke(job, lambda url: (archive(text), url))
                self.assertEqual(code, 0, err)
                self.assertIn('system clock is behind the latest ECB recording', err)
                self.assertIn('continuing with recorded fixings', err)
                self.assertTrue(job.path(LAST).exists())
                self.assertEqual({p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}, before)

    def test_stale_archive_warns_and_publishes_from_existing_recordings(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            code, err = self.invoke(job, lambda url: (archive('Date,USD\n2026-11-26,2\n'), url))
            self.assertEqual(code, 0, err)
            self.assertIn('stale', err)
            self.assertIn('continuing with recorded fixings', err)
            self.assertTrue(job.path(LAST).exists())
            self.assertEqual(list(job.data.glob(fx.KIND + '_*.json')), [])

    def test_future_fixing_download_warns_and_usd_job_publishes(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'USD')
            text = synthetic_history('Date,USD\n2026-11-27,2\n') + '2026-12-01,2\n'
            code, err = self.invoke(job, lambda url: (archive(text), url))
            self.assertEqual(code, 0, err)
            self.assertIn('fixing dated after UTC fetch date', err)
            self.assertIn('continuing with recorded fixings', err)
            self.assertTrue(job.path(LAST).exists())
            self.assertEqual(list(job.data.glob(fx.KIND + '_*.json')), [])

    def test_fx_does_not_trigger_reencoding_even_in_legacy_manifest(self):
        from marketdata.tests.test_fx_encode import rates_record
        with tempfile.TemporaryDirectory() as d:
            path = rates_record(d)
            self.assertEqual(tidata._action_set(d), {})
            manifest = {'actions': {Path(path).name: 'old-digest'}}
            spans = [(LAST, LAST, 'published.jsonl')] * 20
            with mock.patch.object(tidata, '_verify_momentum') as verify:
                self.assertEqual(tidata._reencode_changed(manifest, spans, d, None, LAST, None, None, None, False), {})
            verify.assert_not_called()

    def test_sector_capture_precedes_ecb_failure(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            events = []
            def fail(url):
                events.append('fx')
                raise fx.MarketDataError('ECB outage')
            def capture(data, day, *args, **kwargs):
                events.append(day)
            with mock.patch.object(tidata, '_record_sectors', side_effect=capture):
                code, err = self.invoke(job, fail)
            self.assertEqual(code, 0, err)
            self.assertEqual(events, tidata.nyse_calendar.sessions(FIRST, LAST) + ['fx'])
            self.assertIn('ECB outage', err)
            self.assertTrue(job.path(LAST).exists())

    def test_preupgrade_file_missing_fx_names_fresh_run_remedy(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'EUR')
            with mock.patch.object(fx, 'usd', side_effect=lambda cash, currency, day, rates: cash):
                code, err = self.invoke(job, lambda url: (archive(synthetic_history('Date,USD\n2026-11-27,2\n')), url))
            self.assertEqual(code, 0, err)
            for path in job.data.glob(fx.KIND + '_*.json'):
                path.unlink()
            with self.assertRaisesRegex(tidata.Refused, 'fresh run.*Upgrading to dividend currency conversion'):
                tidata._verify_momentum([(LAST, LAST, str(job.path(LAST)))], str(job.data),
                                        mock.Mock(required=['SPY', 'IEF']),
                                        dt.date(2026, 11, 23), IDENTITY, 'engine.log', job.ranker)

    def test_missing_fx_evidence_advises_restoring_it_before_any_replacement(self):
        # Absent ECB recordings do not establish a pre-conversion run (docs/manual/market-data.md, "What can go
        # wrong, and what the step does"): the refusal stands, and its advice puts restoring the recordings first,
        # with all data timers stopped, since a later firing's fresh ECB recording breaks the restored chain.
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'EUR')
            text = synthetic_history('Date,USD\n2026-11-26,2\n2026-11-27,3\n')
            code, err = self.invoke(job, lambda url: (archive(text), url))
            self.assertEqual(code, 0, err)
            published = job.path(LAST).read_bytes()
            # CCC's EUR 1 dividend converts at the prior fixing of USD 2 per EUR
            # (docs/manual/market-data.md, "Dividend currencies" and "Adjusting").
            history = next(e['payload'] for e in job.envelopes(LAST) if e['type'] == 'market.close.history'
                           and e['payload']['instrument_id'] == 'CCC')
            closes = {row['session']: row['close'] for row in history['closes']}
            self.assertAlmostEqual(closes['2026-11-27'], 49 * 50 / (50 - 2))
            [path] = job.data.glob(fx.KIND + '_*.json')
            recording = path.read_bytes()
            path.unlink()
            job.fx_get = mock.Mock(side_effect=fx.MarketDataError('ECB outage'))
            code, out, message = job.main(after_settle(LAST))
            job.fx_get.assert_called_once_with(fx.URL)
            self.assertEqual((code, out), (1, ''), message)
            self.assertIn('ECB outage', message)
            self.assertIn('ti-data refused: Refused:', message)
            self.assertIn('needs ECB conversion input', message)
            self.assertFalse(path.exists())
            self.assertEqual(job.path(LAST).read_bytes(), published)
            self.assertRegex(message, r'check for the missing ECB recordings and, .*restore them first only from a '
                                      r'separate, unchanged copy of those recording files')
            self.assertRegex(message, r'never roll the server back to a snapshot for this')
            self.assertRegex(message, r'if no such copy exists, keep the data timers stopped and stop for a person')
            self.assertNotIn('from backup', message)
            self.assertRegex(message, r'every data timer stopped, running jobs finished and no start by hand')
            self.assertRegex(message, r'later firing has already written a new ECB recording.*stop for a person')
            self.assertRegex(message, r'only if .*written before dividend currency conversion.*fresh run')
            self.assertNotRegex(message, r'needs ECB conversion input \([^)]*\); replace the run')

            path.write_bytes(recording)
            code, out, err = job.main(after_settle(LAST))
            self.assertEqual(code, 0, err)
            self.assertIn('ECB outage', err)
            self.assertEqual(out.strip(), str(job.path(LAST)))
            self.assertEqual(job.path(LAST).read_bytes(), published)
            self.assertEqual(encoded_bytes(job.data, FIRST, LAST, FIRST, [], ranker), published)

    def test_fetch_outage_uses_existing_coverage_and_preserves_bytes(self):
        from marketdata.tests.test_fx_encode import rates_record
        for currency, covered in [('USD', False), ('GBP', True), ('GBP', False)]:
            with self.subTest(currency=currency, covered=covered), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                set_currency(job.data, currency)
                if covered:
                    rates_record(job.data)
                elif currency == 'GBP':
                    record.write(job.data, dict(kind=fx.KIND, source=fx.SOURCE, session='2026-11-25',
                                               fetched_at='2026-11-25T23:00:00Z', url=fx.URL,
                                               body=synthetic_history('Date,USD,GBP\n2026-11-25,2,4\n'), covered_before=None))
                def fail(url):
                    raise fx.MarketDataError('ECB network outage')
                code, err = self.invoke(job, fail)
                self.assertIn('ECB network outage', err)
                if currency == 'GBP' and not covered:
                    self.assertEqual(code, 1, err)
                    self.assertFalse(job.path(LAST).exists())
                else:
                    self.assertEqual(code, 0, err)
                    published = job.path(LAST).read_bytes()
                    code, err = self.invoke(job, fail)
                    self.assertEqual(code, 0, err)
                    self.assertEqual(job.path(LAST).read_bytes(), published)
                    if covered:
                        code, err = self.invoke(job, lambda url: (archive('Date,USD,GBP\n2026-11-26,2,4\n'), url))
                        self.assertEqual(code, 0, err)
                        self.assertEqual(job.path(LAST).read_bytes(), published)

    def test_download_size_limit_warns_and_usd_job_publishes(self):
        for target, limit in [('MAX_DOWNLOAD_BYTES', 1), ('MAX_CSV_BYTES', 1)]:
            with self.subTest(target=target), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                if target == 'MAX_DOWNLOAD_BYTES':
                    def get(url):
                        raise fx.MarketDataError('ECB download exceeded byte limit')
                else:
                    def get(url):
                        return archive(), url
                with mock.patch.object(fx, target, limit):
                    code, err = self.invoke(job, get)
                self.assertEqual(code, 0, err)
                self.assertIn('ECB', err)
                self.assertTrue(job.path(LAST).exists())


    def test_revised_and_withdrawn_histories_still_refuse(self):
        from marketdata.tests.test_fx_encode import rates_record
        for text in ('Date,USD,GBP\n2026-11-26,9,4\n2026-11-27,2,4\n',
                     'Date,USD,GBP\n2026-11-27,2,4\n'):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                rates_record(job.data)
                before = {p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}
                code, err = self.invoke(job, lambda url: (archive(text), url),
                                        now=lambda: dt.datetime(2026, 11, 30, 23, 30, 1, tzinfo=dt.timezone.utc))
                self.assertEqual(code, 1, err)
                self.assertIn('ECB', err)
                self.assertFalse(job.path(LAST).exists())
                self.assertEqual({p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}, before)


    def test_invalid_200_warns_and_uses_recordings(self):
        for response in (b'<html>maintenance</html>', archive('bad')):
            with self.subTest(response=response[:10]), tempfile.TemporaryDirectory() as d:
                job = MomentumJob(d, ranker=ranker)
                build(job.data)
                set_currency(job.data, 'GBP')
                steps.run_fx(LAST, job.data,
                             get=lambda url: (archive(synthetic_history('Date,USD,GBP\n2026-11-26,2,4\n2026-11-27,2,4\n')), url),
                             now=lambda: after_settle(LAST) - dt.timedelta(seconds=1))
                before = {p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}
                code, err = self.invoke(job, lambda url: (response, url))
                self.assertEqual(code, 0, err)
                self.assertIn('continuing with recorded fixings', err)
                self.assertTrue(job.path(LAST).exists())
                self.assertEqual({p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}, before)

    def test_incomplete_archive_warns_and_writes_no_fx(self):
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            code, err = self.invoke(job, lambda url: (archive('Date,USD\n2026-11-27,2\n'), url))
            self.assertEqual(code, 0, err)
            self.assertIn('incomplete ECB archive', err)
            self.assertIn('continuing with recorded fixings', err)
            self.assertTrue(job.path(LAST).exists())
            self.assertEqual(list(job.data.glob(fx.KIND + '_*.json')), [])

    def test_truncated_chunked_download_warns_and_uses_existing_coverage(self):
        import http.client
        from marketdata.tests.test_fx_encode import rates_record
        class Socket:
            def makefile(self, *args, **kwargs):
                return io.BytesIO(b'HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nabc')
        with tempfile.TemporaryDirectory() as d:
            job = MomentumJob(d, ranker=ranker)
            build(job.data)
            set_currency(job.data, 'GBP')
            rates_record(job.data)
            before = {p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}
            response = http.client.HTTPResponse(Socket())
            response.begin()
            response.geturl = lambda: fx.URL
            code, err = self.invoke(job, lambda url: fx.http_get(url, opener=lambda *a, **k: response))
            self.assertEqual(code, 0, err)
            self.assertIn('IncompleteRead', err)
            self.assertIn('continuing with recorded fixings', err)
            self.assertTrue(job.path(LAST).exists())
            self.assertEqual({p.name: p.read_bytes() for p in job.data.glob(fx.KIND + '_*.json')}, before)

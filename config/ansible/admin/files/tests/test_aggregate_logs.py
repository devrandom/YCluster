"""Tests for collect-model-stats log aggregation."""

import unittest
from unittest import mock

import importlib.util
import os
import sys

_HERE = os.path.dirname(os.path.abspath(__file__))
_FILES = os.path.dirname(_HERE)
for _p in (_HERE, _FILES, os.path.join(_FILES, 'ycluster')):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import types

# Stub psycopg2 (module-level import; not used by the aggregation helpers).
psycopg2 = types.ModuleType('psycopg2')
psycopg2.connect = lambda *a, **k: None
sys.modules['psycopg2'] = psycopg2
_HERE = os.path.dirname(os.path.abspath(__file__))
_STATSDIR = os.path.join(_HERE, '..')
_stats_path = os.path.join(_STATSDIR, 'collect-model-stats.py')
_spec = importlib.util.spec_from_file_location('collect_model_stats', _stats_path)
_stats = importlib.util.module_from_spec(_spec)
sys.modules['collect_model_stats'] = _stats
_spec.loader.exec_module(_stats)
from collect_model_stats import _bucket_entry, _parse_entry_timestamp, aggregate_logs

_mon_path = os.path.join(_FILES, '..', '..', 'monitoring', 'files', 'node-temps-collector.py')
_mon_spec = importlib.util.spec_from_file_location('node_temps_collector', _mon_path)
_mon = importlib.util.module_from_spec(_mon_spec)
sys.modules['node_temps_collector'] = _mon
_mon_spec.loader.exec_module(_mon)


class ParseTimestampTests(unittest.TestCase):
    def test_valid_iso(self):
        ts = _parse_entry_timestamp({'time': '2026-08-30T10:00:00Z'})
        self.assertIsNotNone(ts)

    def test_missing_time(self):
        self.assertIsNone(_parse_entry_timestamp({}))

    def test_bad_time(self):
        self.assertIsNone(_parse_entry_timestamp({'time': 'not-a-date'}))


class BucketEntryTests(unittest.TestCase):
    def test_accumulates(self):
        buckets = {}
        entry = {'user': 'a', 'model': 'm', 'duration_ms': 100,
                 'bytes_out': 50, 'time': '2026-08-30T10:00:00Z'}
        _bucket_entry(buckets, entry, 1000.0)
        _bucket_entry(buckets, entry, 1000.0)
        ((_, _, user, model), stats), = buckets.items()
        self.assertEqual(user, 'a')
        self.assertEqual(model, 'm')
        self.assertEqual(stats['request_count'], 2)
        self.assertEqual(stats['total_duration_ms'], 200)
        self.assertEqual(stats['total_bytes_out'], 100)


class AggregateLogsTests(unittest.TestCase):
    def test_skips_missing_model(self):
        result = aggregate_logs([{'time': '2026-08-30T10:00:00Z'}])
        self.assertEqual(result, [])

    def test_skips_bad_timestamp(self):
        result = aggregate_logs([{'model': 'm', 'time': 'bad'}])
        self.assertEqual(result, [])

    def test_groups_by_user_model(self):
        entries = [
            {'user': 'a', 'model': 'm', 'time': '2026-08-30T10:00:00Z',
             'duration_ms': 10, 'bytes_out': 1},
            {'user': 'b', 'model': 'm', 'time': '2026-08-30T10:00:00Z',
             'duration_ms': 20, 'bytes_out': 2},
        ]
        result = aggregate_logs(entries)
        self.assertEqual(len(result), 2)

class RequestLogDecodeTests(unittest.TestCase):
    def test_fetch_journal_logs_collects_request_logs(self):
        class FakeProcess:
            stdout = [
                b'{"MESSAGE": "{\\"msg\\": \\"request\\", \\"model\\": \\"m\\"}"}\n',
                b'{"MESSAGE": "{\\"msg\\": \\"other\\"}"}\n',
                b'not json\n',
            ]

            def wait(self):
                return 0

        with mock.patch.object(_stats.subprocess, 'Popen',
                               return_value=FakeProcess()):
            self.assertEqual(
                _stats.fetch_journal_logs(1000.0),
                [{'msg': 'request', 'model': 'm'}])

    def test_decodes_nested_request(self):
        raw = b'{"MESSAGE": "{\\"msg\\": \\"request\\", \\"model\\": \\"m\\"}"}\n'
        self.assertEqual(_stats._request_log_from_json(raw), {'msg': 'request', 'model': 'm'})

    def test_ignores_bad_or_non_request(self):
        self.assertIsNone(_stats._request_log_from_json(b'not json'))
        self.assertIsNone(_stats._request_log_from_json(b'{"MESSAGE": "not json"}'))
        self.assertIsNone(_stats._request_log_from_json(b'{"MESSAGE": "{\\"msg\\": \\"other\\"}"}'))
        self.assertIsNone(_stats._request_log_from_json(b'   '))


def _request_entry(**overrides):
    entry = {
        'msg': 'request',
        'time': '2026-08-30T10:00:00Z',
        'request_id': 'r1',
        'user': 'a',
        'model': 'm',
        'backend': 'http://backend',
        'backend_kind': 'vllm',
        'endpoint': '/v1/chat/completions',
        'stream': True,
        'status': 200,
        'outcome': 'completed',
        'attempts': 1,
        'duration_ms': 100,
        'bytes_out': 50,
        'token_accounting': {
            'version': 1,
            'eligible': True,
            'source': 'backend',
            'missing_reason': None,
            'input_tokens': 100,
            'cached_input_tokens': 0,
            'output_tokens': 20,
            'reasoning_output_tokens': None,
            'total_tokens': 120,
        },
    }
    entry.update(overrides)
    return entry


class BuildEventTests(unittest.TestCase):
    def test_builds_authoritative_event_and_keeps_reported_zero(self):
        event = _stats.build_event(_request_entry())
        self.assertEqual(event['request_id'], 'r1')
        self.assertTrue(event['eligible'])
        self.assertEqual(event['usage_source'], 'backend')
        self.assertEqual(event['input_tokens'], 100)
        self.assertEqual(event['cached_input_tokens'], 0)
        self.assertEqual(event['output_tokens'], 20)
        self.assertIsNone(event['reasoning_output_tokens'])
        self.assertEqual(event['total_tokens'], 120)

    def test_missing_usage_is_eligible_but_has_null_tokens(self):
        event = _stats.build_event(_request_entry(token_accounting={
            'version': 1,
            'eligible': True,
            'source': 'missing',
            'missing_reason': 'client_disconnected',
            'input_tokens': None,
            'cached_input_tokens': None,
            'output_tokens': None,
            'reasoning_output_tokens': None,
            'total_tokens': None,
        }))
        self.assertTrue(event['eligible'])
        self.assertEqual(event['usage_source'], 'missing')
        self.assertEqual(event['missing_reason'], 'client_disconnected')
        self.assertIsNone(event['input_tokens'])

    def test_without_token_accounting_is_not_applicable(self):
        entry = _request_entry()
        entry.pop('token_accounting')
        event = _stats.build_event(entry)
        self.assertFalse(event['eligible'])
        self.assertEqual(event['usage_source'], 'not_applicable')
        self.assertIsNone(event['input_tokens'])

    def test_missing_source_clears_tokens_and_keeps_reason(self):
        event = _stats.build_event(_request_entry(token_accounting={
            'eligible': True,
            'source': 'missing',
            'missing_reason': 'parse_error',
            'input_tokens': 99,
            'cached_input_tokens': 10,
            'output_tokens': 1,
            'reasoning_output_tokens': 0,
            'total_tokens': 100,
        }))
        self.assertTrue(event['eligible'])
        self.assertEqual(event['usage_source'], 'missing')
        self.assertEqual(event['missing_reason'], 'parse_error')
        for field in _stats.TOKEN_FIELDS:
            self.assertIsNone(event[field])

    def test_backend_source_without_components_is_downgraded_to_missing(self):
        event = _stats.build_event(_request_entry(token_accounting={
            'eligible': True,
            'source': 'backend',
            'input_tokens': None,
            'output_tokens': None,
            'total_tokens': 10,
        }))
        self.assertEqual(event['usage_source'], 'missing')
        for field in _stats.TOKEN_FIELDS:
            self.assertIsNone(event[field])

    def test_partial_core_components_downgrade_to_missing(self):
        event = _stats.build_event(_request_entry(token_accounting={
            'eligible': True,
            'source': 'backend',
            'input_tokens': 10,
            'output_tokens': None,
            'total_tokens': 10,
        }))
        self.assertEqual(event['usage_source'], 'missing')
        for field in _stats.TOKEN_FIELDS:
            self.assertIsNone(event[field])

    def test_invalid_core_token_downgrades_entire_report(self):
        event = _stats.build_event(_request_entry(token_accounting={
            'eligible': True,
            'source': 'backend',
            'input_tokens': -1,
            'cached_input_tokens': True,
            'output_tokens': 3,
        }))
        self.assertEqual(event['usage_source'], 'missing')
        self.assertIsNone(event['input_tokens'])
        self.assertIsNone(event['cached_input_tokens'])
        self.assertIsNone(event['output_tokens'])

    def test_requires_request_id_model_and_timestamp(self):
        for overrides in (
            {'request_id': ''},
            {'model': ''},
            {'time': 'not-a-date'},
        ):
            self.assertIsNone(_stats.build_event(_request_entry(**overrides)))


class BucketEventsTests(unittest.TestCase):
    def test_accumulates_tokens_coverage_and_retries(self):
        events = [
            _stats.build_event(_request_entry(
                request_id='r1', duration_ms=100, bytes_out=50)),
            _stats.build_event(_request_entry(
                request_id='r2', attempts=3, duration_ms=200, bytes_out=60,
                token_accounting={
                    'eligible': True, 'source': 'backend',
                    'input_tokens': 50, 'cached_input_tokens': 10,
                    'output_tokens': 10, 'reasoning_output_tokens': 5,
                    'total_tokens': 60,
                })),
            _stats.build_event(_request_entry(
                request_id='r3', token_accounting={
                    'eligible': True, 'source': 'missing',
                    'missing_reason': 'client_disconnected',
                    'input_tokens': None, 'cached_input_tokens': None,
                    'output_tokens': None, 'reasoning_output_tokens': None,
                })),
            _stats.build_event({k: v for k, v in _request_entry(request_id='r4', attempts=0).items()
                                if k != 'token_accounting'}),
        ]
        buckets = _stats.bucket_events(events)
        self.assertEqual(len(buckets), 1)
        (_, stats), = buckets
        self.assertEqual(stats['request_count'], 4)
        self.assertEqual(stats['accounting_requests'], 3)
        self.assertEqual(stats['usage_reported_requests'], 2)
        self.assertEqual(stats['usage_missing_requests'], 1)
        self.assertEqual(stats['input_tokens'], 150)
        self.assertEqual(stats['cached_input_tokens'], 10)
        self.assertEqual(stats['cached_input_reported_requests'], 2)
        self.assertEqual(stats['output_tokens'], 30)
        self.assertEqual(stats['reasoning_output_tokens'], 5)
        self.assertEqual(stats['reasoning_reported_requests'], 1)
        self.assertEqual(stats['retry_attempts'], 2)
        self.assertEqual(stats['total_duration_ms'], 500)
        self.assertEqual(stats['total_bytes_out'], 210)


class IdempotentInsertTests(unittest.TestCase):
    def test_only_newly_inserted_events_are_returned(self):
        class Cursor:
            def __init__(self):
                self.calls = []
                self.rows = [('r1',), None]

            def execute(self, sql, params=None):
                self.calls.append((sql, params))

            def fetchone(self):
                return self.rows.pop(0)

        cur = Cursor()
        events = [_stats.build_event(_request_entry(request_id='r1')),
                  _stats.build_event(_request_entry(request_id='r2'))]
        inserted = _stats.insert_events(cur, events)
        self.assertEqual([e['request_id'] for e in inserted], ['r1'])
        self.assertEqual(len(cur.calls), 2)
        self.assertIn('ON CONFLICT (request_id) DO NOTHING', cur.calls[0][0])
        self.assertIn('RETURNING request_id', cur.calls[0][0])
        self.assertEqual(len(cur.calls[0][1]), 21)


class HostCursorTests(unittest.TestCase):
    def test_cursor_is_scoped_by_host(self):
        self.assertEqual(
            _stats.host_cursor_key('s1'),
            '/cluster/stats/model_usage/last_processed_log_time/s1')

    def test_main_does_not_require_leader_and_writes_host_cursor(self):
        class Etcd:
            def __init__(self):
                self.puts = []

            def get(self, key):
                if key == _stats.ETCD_CREDS_KEY:
                    return (b'pw', None)
                return (None, None)

            def put(self, key, value):
                self.puts.append((key, value))

        class Cursor:
            def __init__(self):
                self.calls = []

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

            def execute(self, sql, params=None):
                self.calls.append((sql, params))

            def fetchone(self):
                return ('r1',)

        class Conn:
            def __init__(self):
                self.cur = Cursor()

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

            def cursor(self):
                return self.cur

            def close(self):
                pass

        conn = Conn()
        etcd = Etcd()
        entry = _request_entry()
        with mock.patch.object(_stats, 'get_etcd_client', return_value=etcd), \
                mock.patch.object(_stats, 'host_cursor_key', return_value='cursor/host'), \
                mock.patch.object(_stats, 'fetch_journal_logs', return_value=[entry]), \
                mock.patch.object(_stats, 'connect_db', return_value=conn) as connect:
            _stats.main()
        connect.assert_called_once_with('pw')
        self.assertTrue(any('INSERT INTO inference_usage_events' in sql
                            for sql, _ in conn.cur.calls))
        self.assertEqual(etcd.puts, [('cursor/host', str(_stats._parse_entry_timestamp(entry)))])

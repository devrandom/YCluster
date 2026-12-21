"""Tests for the `ycluster inference concurrency` CLI wrapper."""

import argparse
import contextlib
import io
import unittest
from unittest import mock

from ycluster.cli import inference


def parse(argv):
    parser = argparse.ArgumentParser()
    inference.register_inference_commands(parser.add_subparsers(dest='command'))
    return parser.parse_args(['inference', 'concurrency', *argv])


class ConcurrencyCLITests(unittest.TestCase):
    def test_ls_forwards(self):
        args = parse(['ls'])
        with mock.patch.object(inference, '_forward') as fwd:
            args.func(args)
        fwd.assert_called_once_with('concurrency', 'ls')

    def test_clear_forwards(self):
        args = parse(['clear', 'alice@example.com'])
        with mock.patch.object(inference, '_forward') as fwd:
            args.func(args)
        fwd.assert_called_once_with('concurrency', 'clear', 'alice@example.com')

    def test_set_puts_flags_before_user(self):
        args = parse(['set', '--max-concurrent', '16', '--max-queued', '8',
                      'alice@example.com'])
        with mock.patch.object(inference, '_forward') as fwd:
            args.func(args)
        fwd.assert_called_once_with(
            'concurrency', 'set',
            '--max-concurrent', '16', '--max-queued', '8',
            'alice@example.com')

    def test_set_single_flag(self):
        args = parse(['set', '--max-concurrent', '0', 'alice@example.com'])
        with mock.patch.object(inference, '_forward') as fwd:
            args.func(args)
        fwd.assert_called_once_with(
            'concurrency', 'set', '--max-concurrent', '0',
            'alice@example.com')

    def test_set_requires_a_limit(self):
        args = parse(['set', 'alice@example.com'])
        err = io.StringIO()
        with contextlib.redirect_stderr(err), \
                mock.patch.object(inference, '_forward') as fwd:
            with self.assertRaises(SystemExit) as raised:
                args.func(args)
        self.assertEqual(raised.exception.code, 2)
        fwd.assert_not_called()
        self.assertIn('--max-concurrent', err.getvalue())


if __name__ == '__main__':
    unittest.main()

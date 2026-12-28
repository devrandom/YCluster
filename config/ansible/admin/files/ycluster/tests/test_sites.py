"""Tests for the site registry and site-local address discovery."""

import argparse
import contextlib
import io
import json
import os
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock

from ycluster.cli import inventory as inventory_cli
from ycluster.cli import site as site_cli
from ycluster.utils import inventory as inventory
from ycluster.utils import sites


class _Meta:
    def __init__(self, key):
        self.key = key


class FakeClient:
    def __init__(self, values=None):
        self.values = {}
        for key, value in (values or {}).items():
            self.values[key] = value.encode() if isinstance(value, str) else value
        self.puts = []
        self.deletes = []

    def get(self, key):
        value = self.values.get(key)
        return (value, None) if value is not None else (None, None)

    def put(self, key, value):
        self.puts.append((key, value))
        self.values[key] = value.encode() if isinstance(value, str) else value

    def delete(self, key):
        self.deletes.append(key)
        self.values.pop(key, None)

    def get_prefix(self, prefix):
        return [(value, _Meta(key.encode())) for key, value in self.values.items()
                if key.startswith(prefix)]


def site_record(label, *subnets):
    return json.dumps({'label': label, 'subnets': list(subnets)})


class ValidationTests(unittest.TestCase):
    def test_site_label_rules(self):
        self.assertEqual(sites.validate_site_label('colo'), 'colo')
        for bad in ('bad.site', 'xc', 'Colo', 'col\no', '', None,
                    'a' * 64, '-colo', 'colo-'):
            with self.assertRaises(ValueError):
                sites.validate_site_label(bad)

    def test_validate_site_normalizes_ipv4(self):
        self.assertEqual(sites.validate_site('colo', '203.0.113.10'),
                         ('colo', '203.0.113.10'))
        for bad in ('not-an-ip', '2001:db8::1', None):
            with self.assertRaises(ValueError):
                sites.validate_site('colo', bad)

    def test_normalize_subnets(self):
        self.assertEqual(sites.normalize_subnets('203.0.113.0/24'),
                         ['203.0.113.0/24'])
        self.assertEqual(
            sites.normalize_subnets(['203.0.113.0/24', '203.0.113.0/24']),
            ['203.0.113.0/24'])
        for bad in ([], ['203.0.113.10/24'], ['2001:db8::/64'], ['nope'],
                    ['0.0.0.0/0']):
            with self.assertRaises(ValueError):
                sites.normalize_subnets(bad)


class RegistryTests(unittest.TestCase):
    def test_add_and_list(self):
        client = FakeClient()
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            record = sites.add_site('colo', ['203.0.113.0/24'])
            listed = sites.list_sites()
        self.assertEqual(record['label'], 'colo')
        self.assertEqual(listed[0]['label'], 'colo')
        self.assertEqual(listed[0]['subnets'], ['203.0.113.0/24'])

    def test_add_rejects_overlap_with_other_site(self):
        client = FakeClient({
            '/cluster/sites/site-a': site_record('site-a', '203.0.113.0/24')})
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            with self.assertRaises(ValueError):
                sites.add_site('site-b', ['203.0.113.128/25'])
        self.assertEqual(client.puts, [])

    def test_add_updates_same_label(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24')})
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            sites.add_site('colo', ['203.0.113.0/25'])
        self.assertEqual(json.loads(client.values['/cluster/sites/colo'])['subnets'],
                         ['203.0.113.0/25'])

    def test_add_rematches_stored_hardware_addresses(self):
        client = FakeClient({
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a'}),
            '/cluster/nodes/hardware/host-a': json.dumps(
                {'ipv4_addresses': ['203.0.113.9']}),
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            sites.add_site('colo', ['203.0.113.0/24'])
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertEqual((written['site'], written['site_ip']),
                         ('colo', '203.0.113.9'))

    def test_remove(self):
        client = FakeClient({'/cluster/sites/colo': site_record('colo')})
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            sites.remove_site('colo')
        self.assertEqual(client.deletes, ['/cluster/sites/colo'])
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            with self.assertRaises(KeyError):
                sites.remove_site('colo')

    def test_remove_clears_stale_site_from_allocations(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a',
                 'site': 'colo', 'site_ip': '203.0.113.9'}),
            '/cluster/nodes/by-hostname/empty': '',
            '/cluster/nodes/by-hostname/bad': 'not-json',
            '/cluster/nodes/by-hostname/list': '[]',
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            sites.remove_site('colo')
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertNotIn('site', written)
        self.assertNotIn('site_ip', written)

    def test_remove_rematches_remaining_sites(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/sites/lab': site_record('lab', '198.51.100.0/24'),
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a',
                 'site': 'colo', 'site_ip': '203.0.113.9'}),
            '/cluster/nodes/hardware/host-a': json.dumps(
                {'ipv4_addresses': ['203.0.113.9', '198.51.100.7']}),
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            sites.remove_site('colo')
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertEqual((written['site'], written['site_ip']),
                         ('lab', '198.51.100.7'))

    def test_list_sites_skips_malformed_records(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/sites/list': '[]',
            '/cluster/sites/nosubnets': json.dumps({'label': 'nosubnets',
                                                    'subnets': 'nope'}),
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            listed = sites.list_sites()
        self.assertEqual([s['label'] for s in listed], ['colo', 'nosubnets'])
        self.assertEqual(listed[1]['subnets'], [])


class MatchSiteTests(unittest.TestCase):
    SITES = [
        {'label': 'colo', 'subnets': ['203.0.113.0/24']},
        {'label': 'lab', 'subnets': ['198.51.100.0/24']},
    ]

    def test_first_matching_address_wins(self):
        self.assertEqual(
            sites.match_site(self.SITES,
                             ['10.0.1.5', '198.51.100.7', '203.0.113.9']),
            ('lab', '198.51.100.7'))
        self.assertIsNone(
            sites.match_site(self.SITES, ['10.0.1.5', 'not-an-ip', None]))

    def test_address_list_is_bounded(self):
        addresses = ['10.0.0.%d' % i for i in range(sites.MAX_ADDRESSES)]
        addresses.append('203.0.113.9')
        self.assertIsNone(sites.match_site(self.SITES, addresses))


class ApplyDiscoveredSiteTests(unittest.TestCase):
    def _client(self, allocation=None, **site_subnets):
        values = {}
        for label, subnets in site_subnets.items():
            values[f'/cluster/sites/{label}'] = site_record(label, *subnets)
        if allocation is not None:
            values['/cluster/nodes/by-hostname/host-a'] = json.dumps(allocation)
        return FakeClient(values)

    def test_sets_site_and_writes_both_keys(self):
        allocation = {'hostname': 'host-a', 'mac': 'mac-a', 'ip': '10.0.1.5'}
        client = self._client(allocation, colo=['203.0.113.0/24'])
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            result = sites.apply_discovered_site(
                'host-a', ['10.0.1.5', '203.0.113.9'])
        self.assertTrue(result['changed'])
        self.assertEqual((result['site'], result['site_ip']),
                         ('colo', '203.0.113.9'))
        expected = json.dumps(dict(allocation, site='colo',
                                   site_ip='203.0.113.9'))
        self.assertEqual(client.puts, [
            ('/cluster/nodes/by-hostname/host-a', expected),
            ('/cluster/nodes/by-mac/mac-a', expected),
        ])

    def test_unchanged_skips_writes(self):
        allocation = {'hostname': 'host-a', 'mac': 'mac-a',
                      'site': 'colo', 'site_ip': '203.0.113.9'}
        client = self._client(allocation, colo=['203.0.113.0/24'])
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            result = sites.apply_discovered_site('host-a', ['203.0.113.9'])
        self.assertFalse(result['changed'])
        self.assertEqual(client.puts, [])

    def test_clears_site_when_no_address_matches(self):
        allocation = {'hostname': 'host-a', 'mac': 'mac-a',
                      'site': 'colo', 'site_ip': '203.0.113.9'}
        client = self._client(allocation, colo=['203.0.113.0/24'])
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            result = sites.apply_discovered_site('host-a', ['10.0.1.5'])
        self.assertTrue(result['changed'])
        self.assertIsNone(result['site'])
        written = json.loads(client.puts[0][1])
        self.assertNotIn('site', written)
        self.assertNotIn('site_ip', written)

    def test_no_site_is_noop(self):
        allocation = {'hostname': 'host-a', 'mac': 'mac-a'}
        client = self._client(allocation, colo=['203.0.113.0/24'])
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            result = sites.apply_discovered_site('host-a', ['10.0.1.5'])
        self.assertFalse(result['changed'])
        self.assertEqual(client.puts, [])

    def test_requires_addresses(self):
        client = self._client({'hostname': 'host-a', 'mac': 'mac-a'})
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            with self.assertRaises(ValueError):
                sites.apply_discovered_site('host-a', [])

    def test_missing_allocation(self):
        client = self._client()
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            with self.assertRaises(KeyError):
                sites.apply_discovered_site('missing', ['203.0.113.9'])


class RematchSitesTests(unittest.TestCase):
    def test_matches_stored_addresses_and_skips_unknown_or_bad_records(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a'}),
            '/cluster/nodes/by-hostname/host-b': json.dumps(
                {'hostname': 'host-b', 'mac': 'mac-b'}),
            '/cluster/nodes/hardware/host-a': json.dumps(
                {'ipv4_addresses': ['10.0.1.5', '203.0.113.9']}),
            '/cluster/nodes/hardware/host-b': json.dumps(
                {'ipv4_addresses': ['10.0.1.6']}),
            '/cluster/nodes/hardware/orphan': json.dumps(
                {'ipv4_addresses': ['203.0.113.10']}),
            '/cluster/nodes/hardware/legacy': json.dumps({'cpu': 'EPYC'}),
            '/cluster/nodes/hardware/bad': 'not-json',
            '/cluster/nodes/hardware/list': '[]',
            '/cluster/nodes/hardware/empty': '',
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            changed = sites.rematch_sites()
        self.assertEqual(changed, ['host-a'])
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertEqual((written['site'], written['site_ip']),
                         ('colo', '203.0.113.9'))
        other = json.loads(client.values['/cluster/nodes/by-hostname/host-b'])
        self.assertNotIn('site', other)


class InventoryCollectSiteTests(unittest.TestCase):
    def test_collect_from_file_applies_site(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a'}),
        })
        facts = {'hostname': 'host-a', 'ipv4_addresses': ['203.0.113.9']}
        with tempfile.NamedTemporaryFile('w', suffix='.json',
                                         delete=False) as f:
            json.dump(facts, f)
            path = f.name
        try:
            with mock.patch.object(sites, 'get_etcd_client',
                                   return_value=client), \
                    mock.patch.object(inventory, 'get_etcd_client',
                                      return_value=client), \
                    mock.patch.object(inventory, 'get_asset', return_value={}), \
                    contextlib.redirect_stdout(io.StringIO()) as out:
                inventory_cli._collect(SimpleNamespace(
                    from_file=path, hostname='host-a', print_only=False))
        finally:
            os.unlink(path)
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertEqual((written['site'], written['site_ip']),
                         ('colo', '203.0.113.9'))
        self.assertIn('Site: colo -> 203.0.113.9 (host-a.colo.xc)',
                      out.getvalue())

    def test_collect_without_addresses_leaves_site_alone(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/nodes/by-hostname/host-a': json.dumps(
                {'hostname': 'host-a', 'mac': 'mac-a',
                 'site': 'colo', 'site_ip': '203.0.113.9'}),
        })
        facts = {'hostname': 'host-a'}
        with tempfile.NamedTemporaryFile('w', suffix='.json',
                                         delete=False) as f:
            json.dump(facts, f)
            path = f.name
        try:
            with mock.patch.object(sites, 'get_etcd_client',
                                   return_value=client), \
                    mock.patch.object(inventory, 'get_etcd_client',
                                      return_value=client), \
                    mock.patch.object(inventory, 'get_asset', return_value={}), \
                    contextlib.redirect_stdout(io.StringIO()):
                inventory_cli._collect(SimpleNamespace(
                    from_file=path, hostname='host-a', print_only=False))
        finally:
            os.unlink(path)
        written = json.loads(client.values['/cluster/nodes/by-hostname/host-a'])
        self.assertEqual(written['site'], 'colo')

    def test_apply_site_ignores_host_without_allocation(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client):
            self.assertIsNone(inventory_cli._apply_site(
                'missing', {'ipv4_addresses': ['203.0.113.9']}))

    def test_apply_site_warns_on_unusable_allocation(self):
        client = FakeClient({
            '/cluster/sites/colo': site_record('colo', '203.0.113.0/24'),
            '/cluster/nodes/by-hostname/host-a': '[]',
        })
        with mock.patch.object(sites, 'get_etcd_client', return_value=client), \
                contextlib.redirect_stderr(io.StringIO()) as err:
            self.assertIsNone(inventory_cli._apply_site(
                'host-a', {'ipv4_addresses': ['203.0.113.9']}))
        self.assertIn('site match for host-a skipped', err.getvalue())


class SiteCliTests(unittest.TestCase):
    def test_commands_registered(self):
        parser = argparse.ArgumentParser()
        site_cli.register_site_commands(parser.add_subparsers())
        args = parser.parse_args(['site', 'add', 'colo', '203.0.113.0/24'])
        self.assertEqual(args.label, 'colo')
        self.assertEqual(args.subnets, ['203.0.113.0/24'])
        args = parser.parse_args(['site', 'list', '--json'])
        self.assertTrue(args.as_json)
        args = parser.parse_args(['site', 'remove', 'colo'])
        self.assertEqual(args.label, 'colo')

    def test_add_list_remove(self):
        client = FakeClient()
        with mock.patch.object(sites, 'get_etcd_client', return_value=client), \
                contextlib.redirect_stdout(io.StringIO()) as out:
            site_cli.site_add(SimpleNamespace(label='colo',
                                              subnets=['203.0.113.0/24']))
        self.assertIn('site colo: 203.0.113.0/24', out.getvalue())

        with mock.patch.object(sites, 'get_etcd_client', return_value=client), \
                contextlib.redirect_stdout(io.StringIO()) as out:
            site_cli.site_list(SimpleNamespace(as_json=True))
        self.assertEqual(json.loads(out.getvalue())[0]['label'], 'colo')

        with mock.patch.object(sites, 'get_etcd_client', return_value=client), \
                contextlib.redirect_stdout(io.StringIO()) as out:
            site_cli.site_list(SimpleNamespace(as_json=False))
        self.assertIn('203.0.113.0/24', out.getvalue())

        with mock.patch.object(sites, 'get_etcd_client', return_value=client), \
                contextlib.redirect_stdout(io.StringIO()):
            site_cli.site_remove(SimpleNamespace(label='colo'))
        self.assertEqual(client.values, {})

    def test_add_and_remove_errors_exit(self):
        with mock.patch.object(sites, 'get_etcd_client',
                               return_value=FakeClient()), \
                mock.patch('sys.stderr'):
            with self.assertRaises(SystemExit):
                site_cli.site_add(SimpleNamespace(
                    label='bad.label', subnets=['203.0.113.0/24']))
            with self.assertRaises(SystemExit):
                site_cli.site_remove(SimpleNamespace(label='missing'))


if __name__ == '__main__':
    unittest.main()

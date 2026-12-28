"""Tests for hostname slot reservations."""

import json
import unittest

from ycluster.utils import host_reservation


class FakeClient:
    def __init__(self, get_results=None, prefix_results=None):
        self.get_results = get_results or {}
        self.prefix_results = prefix_results or {}
        self.puts = []
        self.deletes = []

    def get(self, key):
        return self.get_results.get(key, (None, None))

    def get_prefix(self, prefix):
        return self.prefix_results.get(prefix, [])

    def put(self, key, value):
        self.puts.append((key, value))

    def delete(self, key):
        self.deletes.append(key)


class ReservationValidationTests(unittest.TestCase):
    def test_valid_hostnames(self):
        for hostname in ('nas2', 'nv3', 's1', 'c10', 'nas10', 'd30'):
            self.assertEqual(
                host_reservation._validate_hostname(hostname), hostname)

    def test_invalid_hostnames(self):
        for hostname in ('', 'nas', 'bad!', 'NAS2', 'nas2x', 'nas11', 'zz1'):
            with self.assertRaises(ValueError):
                host_reservation._validate_hostname(hostname)


class ReservationStorageTests(unittest.TestCase):
    def test_reserve_writes_record(self):
        client = FakeClient()
        record = host_reservation.reserve_hostname(
            'nas2', note='kept for the off-cluster NAS', client=client)
        self.assertEqual(record['hostname'], 'nas2')
        self.assertEqual(record['note'], 'kept for the off-cluster NAS')
        self.assertIn('reserved_at', record)
        key, value = client.puts[0]
        self.assertEqual(key, '/cluster/nodes/reserved/nas2')
        self.assertEqual(json.loads(value), record)

    def test_reserve_refuses_existing_allocation(self):
        client = FakeClient(get_results={
            '/cluster/nodes/by-hostname/nas2': (b'{}', None)})
        with self.assertRaises(ValueError):
            host_reservation.reserve_hostname('nas2', client=client)
        self.assertEqual(client.puts, [])

    def test_release(self):
        client = FakeClient(get_results={
            '/cluster/nodes/reserved/nas2': (b'{}', None)})
        self.assertTrue(host_reservation.release_hostname('nas2', client=client))
        self.assertEqual(client.deletes, ['/cluster/nodes/reserved/nas2'])

        empty = FakeClient()
        self.assertFalse(host_reservation.release_hostname('nas2', client=empty))
        self.assertEqual(empty.deletes, [])


class ReservedListingTests(unittest.TestCase):
    def test_list_reserved_and_numbers(self):
        client = FakeClient(prefix_results={
            '/cluster/nodes/reserved/': [
                (json.dumps({'hostname': 'nas2'}).encode(),
                 type('Meta', (), {'key': b'/cluster/nodes/reserved/nas2'})()),
                (b'', type('Meta', (), {'key': b'/cluster/nodes/reserved/s3'})()),
                (b'not-json',
                 type('Meta', (), {'key': b'/cluster/nodes/reserved/nas3'})()),
            ]})
        reserved = host_reservation.list_reserved(client)
        self.assertEqual([h for h, _ in reserved], ['nas2', 'nas3'])
        self.assertEqual(reserved[1][1], {})
        self.assertEqual(host_reservation.reserved_numbers(client, 'nas'),
                         {2, 3})
        self.assertEqual(host_reservation.reserved_numbers(client, 's'), set())


if __name__ == '__main__':
    unittest.main()

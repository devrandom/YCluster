"""Hostname slot reservations.

etcd schema:
  /cluster/nodes/reserved/<hostname> -> JSON
      {"hostname": ..., "reserved_at": ..., "note": ...}

A reservation keeps a hostname number occupied for the auto-allocator
(get_next_hostname) without creating a node allocation, so it produces no
DHCP, DNS/hosts, Ansible inventory, or health entries.
"""

import json
import re
from datetime import datetime, UTC

from ..common.etcd_utils import get_etcd_client

RESERVED_PREFIX = '/cluster/nodes/reserved/'
BY_HOSTNAME_PREFIX = '/cluster/nodes/by-hostname/'

_HOSTNAME_RE = re.compile(r'^[a-z]{1,3}\d{1,3}$')
_MAX_INDEX = {
    's': 20,
    'c': 20,
    'm': 20,
    'nv': 20,
    'nas': 10,
    'x': 49,
    'd': 30,
}


def _validate_hostname(hostname):
    if not hostname or not _HOSTNAME_RE.match(hostname):
        raise ValueError(
            f"invalid hostname: '{hostname}' (expected a prefix and number, e.g. nas2)")
    prefix = hostname.rstrip('0123456789')
    max_index = _MAX_INDEX.get(prefix)
    if max_index is None:
        raise ValueError(f"invalid hostname prefix: '{prefix}'")
    if not 1 <= int(hostname[len(prefix):]) <= max_index:
        raise ValueError(
            f"invalid hostname: '{hostname}' (number must be 1-{max_index} for prefix '{prefix}')")
    return hostname


def list_reserved(client=None):
    """Return [(hostname, record), ...] sorted by hostname."""
    client = client or get_etcd_client()
    reserved = []
    for value, metadata in client.get_prefix(RESERVED_PREFIX) or []:
        if not value:
            continue
        hostname = metadata.key.decode().split('/')[-1]
        try:
            record = json.loads(value.decode())
        except ValueError:
            record = {}
        reserved.append((hostname, record))
    reserved.sort(key=lambda item: item[0])
    return reserved


def reserved_hostnames(client=None):
    """Return the set of reserved hostnames."""
    return {hostname for hostname, _ in list_reserved(client)}


def reserved_numbers(client, prefix):
    """Return reserved numeric suffixes for a hostname prefix (e.g. 'nas')."""
    numbers = set()
    for hostname in reserved_hostnames(client):
        if not hostname.startswith(prefix):
            continue
        try:
            numbers.add(int(hostname[len(prefix):]))
        except ValueError:
            continue
    return numbers


def reserve_hostname(hostname, note=None, client=None):
    """Reserve a hostname slot; returns the stored record.

    Raises ValueError for an invalid hostname or one that already has a
    node allocation.
    """
    _validate_hostname(hostname)
    client = client or get_etcd_client()
    existing, _ = client.get(f"{BY_HOSTNAME_PREFIX}{hostname}")
    if existing:
        raise ValueError(f"{hostname} already has a node allocation")
    record = {'hostname': hostname,
              'reserved_at': datetime.now(UTC).isoformat()}
    if note:
        record['note'] = note
    client.put(f"{RESERVED_PREFIX}{hostname}", json.dumps(record))
    return record


def release_hostname(hostname, client=None):
    """Remove a reservation; returns True if a record was deleted."""
    _validate_hostname(hostname)
    client = client or get_etcd_client()
    value, _ = client.get(f"{RESERVED_PREFIX}{hostname}")
    if not value:
        return False
    client.delete(f"{RESERVED_PREFIX}{hostname}")
    return True

"""
Site registry and site-local address matching.

etcd schema:
  /cluster/sites/<label> -> {"label": "...", "subnets": ["203.0.113.0/24"],
                             "updated_at": "..."}
  /cluster/nodes/by-hostname/<host> -> allocation, optional "site" + "site_ip"

A site is a named IPv4 network (a colo segment, a site LAN). Each node
reports its own IPv4 addresses through the inventory collector (hardware
facts, `ipv4_addresses`); rematch_sites() and apply_discovered_site() match
them against the registered site subnets and record the matching site label
and address on the allocation. The admin API's /api/hosts then serves
<hostname>.<site>.xc at site_ip, so same-site clients reach the node over the
site LAN instead of hairpinning through the WireGuard hub.
"""

import ipaddress
import json
import re
from datetime import datetime, UTC

from ..common.etcd_utils import get_etcd_client

SITES_PREFIX = '/cluster/sites/'
NODE_PREFIX = '/cluster/nodes/by-hostname/'
HARDWARE_PREFIX = '/cluster/nodes/hardware/'
CLUSTER_DOMAIN = 'xc'

# A site label becomes the second label of <hostname>.<site>.xc, so validate
# it as one lowercase DNS label before it can reach a hosts file.
SITE_LABEL_RE = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?')

# Upper bound on collected addresses, so a malformed or oversized hardware
# record cannot turn site matching into a large loop.
MAX_ADDRESSES = 32


def validate_site_label(label):
    """Validate a site label (one lowercase DNS label, not the cluster domain)."""
    if (not isinstance(label, str) or not SITE_LABEL_RE.fullmatch(label)
            or label == CLUSTER_DOMAIN):
        raise ValueError(
            f"invalid site label {label!r}: expected one lowercase DNS label "
            f"(e.g. 'colo'), not '{CLUSTER_DOMAIN}'")
    return label


def validate_site(site, site_ip):
    """Validate a site label and site-local IPv4 address; return both normalized.

    Raises ValueError on a bad label or anything that is not an IPv4 address
    (cluster DNS serves A records for node names).
    """
    site = validate_site_label(site)
    try:
        address = ipaddress.IPv4Address(site_ip)
    except (TypeError, ValueError):
        raise ValueError(
            f"invalid site IP {site_ip!r}: expected an IPv4 address "
            f"(cluster DNS serves A records)") from None
    return site, str(address)


def normalize_subnets(subnets):
    """Validate IPv4 CIDRs; return them canonical, deduped and ordered."""
    if isinstance(subnets, str):
        subnets = [subnets]
    networks = []
    for raw in subnets or []:
        try:
            net = ipaddress.IPv4Network(raw, strict=True)
        except (TypeError, ValueError) as e:
            raise ValueError(f"invalid site subnet {raw!r}: {e}") from None
        if net.prefixlen == 0:
            raise ValueError(
                f"invalid site subnet {raw!r}: 0.0.0.0/0 would match every node")
        if str(net) not in networks:
            networks.append(str(net))
    if not networks:
        raise ValueError("a site needs at least one IPv4 subnet")
    return sorted(networks, key=ipaddress.IPv4Network)


def list_sites(client=None):
    """Return all registered sites as [{'label', 'subnets', 'updated_at'}]."""
    client = client or get_etcd_client()
    sites = []
    for value, meta in client.get_prefix(SITES_PREFIX):
        if not value:
            continue
        try:
            record = json.loads(value.decode())
        except ValueError:
            continue
        if not isinstance(record, dict):
            continue
        subnets = record.get('subnets')
        if not isinstance(subnets, list):
            subnets = []
        label = record.get('label')
        if not label and meta is not None:
            label = meta.key.decode().removeprefix(SITES_PREFIX)
        if not label:
            continue
        sites.append({
            'label': label,
            'subnets': subnets,
            'updated_at': record.get('updated_at'),
        })
    sites.sort(key=lambda site: site['label'])
    return sites


def add_site(label, subnets):
    """Register (or update) a site and its subnets; returns the record."""
    label = validate_site_label(label)
    subnets = normalize_subnets(subnets)
    client = get_etcd_client()
    new_nets = [ipaddress.IPv4Network(net) for net in subnets]
    for other in list_sites(client):
        if other['label'] == label:
            continue
        for raw in other.get('subnets', []):
            try:
                net = ipaddress.IPv4Network(raw)
            except ValueError:
                continue
            for new_net in new_nets:
                if new_net.overlaps(net):
                    raise ValueError(
                        f"subnet {new_net} overlaps site "
                        f"'{other['label']}' ({net})")
    record = {
        'label': label,
        'subnets': subnets,
        'updated_at': datetime.now(UTC).isoformat(),
    }
    client.put(f"{SITES_PREFIX}{label}", json.dumps(record))
    rematch_sites(client)
    return record


def remove_site(label):
    """Remove a site; raises KeyError when it does not exist.

    Allocations that pointed at the site have their site fields cleared.
    """
    client = get_etcd_client()
    if not client.get(f"{SITES_PREFIX}{label}")[0]:
        raise KeyError(label)
    client.delete(f"{SITES_PREFIX}{label}")
    _clear_site(client, label)
    rematch_sites(client)


def _write_allocation(client, hostname, allocation):
    """Write an allocation to both lookup keys (by-mac only when it has a MAC)."""
    payload = json.dumps(allocation)
    client.put(f"{NODE_PREFIX}{hostname}", payload)
    if allocation.get('mac'):
        client.put(f"/cluster/nodes/by-mac/{allocation['mac']}", payload)


def _clear_site(client, label):
    """Drop site/site_ip from allocations that pointed at label."""
    for value, meta in client.get_prefix(NODE_PREFIX):
        if not value or meta is None:
            continue
        try:
            allocation = json.loads(value.decode())
        except ValueError:
            continue
        if not isinstance(allocation, dict) or allocation.get('site') != label:
            continue
        allocation.pop('site', None)
        allocation.pop('site_ip', None)
        hostname = meta.key.decode().removeprefix(NODE_PREFIX)
        _write_allocation(client, hostname, allocation)


def match_site(sites, addresses):
    """Return (site_label, address) for the first address in a site subnet.

    Addresses are checked in the order given (reporters list the default-route
    address first), so a host with several addresses resolves deterministically.
    """
    networks = []
    for site in sites:
        for subnet in site.get('subnets', []):
            try:
                networks.append((site['label'], ipaddress.IPv4Network(subnet)))
            except ValueError:
                continue
    for raw in (addresses or [])[:MAX_ADDRESSES]:
        try:
            address = ipaddress.IPv4Address(raw)
        except (TypeError, ValueError):
            continue
        for label, net in networks:
            if address in net:
                return label, str(address)
    return None


def _record_site(client, hostname, match):
    """Write (or clear) a node allocation's site fields; returns a report dict."""
    result = client.get(f"{NODE_PREFIX}{hostname}")
    if not result[0]:
        raise KeyError(hostname)
    allocation = json.loads(result[0].decode())
    if not isinstance(allocation, dict):
        raise ValueError(f"allocation for {hostname} is not a JSON object")
    old = (allocation.get('site'), allocation.get('site_ip'))
    new = match if match else (None, None)
    if old == new:
        return {'hostname': hostname, 'site': new[0], 'site_ip': new[1],
                'changed': False}
    if match:
        allocation['site'], allocation['site_ip'] = match
    else:
        allocation.pop('site', None)
        allocation.pop('site_ip', None)
    _write_allocation(client, hostname, allocation)
    return {'hostname': hostname, 'site': new[0], 'site_ip': new[1],
            'changed': True}


def apply_discovered_site(hostname, addresses, client=None):
    """Match the node's addresses to a site and store site/site_ip on its allocation.

    Clears a previously recorded site when none of the addresses falls in a
    registered site subnet (the node left its site or its address changed).
    Returns {'hostname', 'site', 'site_ip', 'changed'}; raises KeyError when
    the hostname has no allocation and ValueError when there is nothing to
    match (so a skipped report can never clear a live site record).
    """
    if isinstance(addresses, str):
        addresses = [addresses]
    addresses = list(addresses or [])
    if not addresses:
        raise ValueError("no IPv4 addresses to match against site subnets")
    client = client or get_etcd_client()
    return _record_site(client, hostname, match_site(list_sites(client), addresses))


def rematch_sites(client=None):
    """Recompute site fields for every node whose hardware facts carry addresses.

    The inventory collector stores `ipv4_addresses` in the node's hardware
    record; this replays those addresses against the current site registry so
    adding or removing a site takes effect without a fresh collection.
    Returns the hostnames whose allocation changed.
    """
    client = client or get_etcd_client()
    all_sites = list_sites(client)
    changed = []
    for value, meta in client.get_prefix(HARDWARE_PREFIX):
        if not value or meta is None:
            continue
        try:
            facts = json.loads(value.decode())
        except ValueError:
            continue
        if not isinstance(facts, dict):
            continue
        addresses = facts.get('ipv4_addresses') or []
        if not addresses:
            continue
        hostname = meta.key.decode().removeprefix(HARDWARE_PREFIX)
        try:
            result = _record_site(client, hostname,
                                  match_site(all_sites, addresses))
        except (KeyError, ValueError):
            continue
        if result['changed']:
            changed.append(hostname)
    return changed

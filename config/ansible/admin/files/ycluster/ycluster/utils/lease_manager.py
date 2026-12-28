#!/usr/bin/env python3
"""
DHCP Lease Manager - List and delete lease data from etcd
"""

import os
import sys
import json
import argparse
from datetime import datetime

from ..common.etcd_utils import get_etcd_client
from . import host_reservation

def _parse_records(client, prefix, label):
    records = []
    for value, metadata in client.get_prefix(prefix):
        if not value:
            continue
        try:
            data = json.loads(value.decode())
            key = metadata.key.decode().split('/')[-1]
            records.append((key, data))
        except Exception as e:
            print(f"Error parsing {label}: {e}")
    records.sort(key=lambda item: item[0])
    return records


def _format_allocated_at(value):
    if value == 'Unknown':
        return value
    try:
        dt = datetime.fromisoformat(value.replace('Z', '+00:00'))
        return dt.strftime('%Y-%m-%d %H:%M:%S')
    except (ValueError, TypeError):
        return value


def list_allocations():
    """List all node allocations from etcd"""
    try:
        client = get_etcd_client()
    except Exception as e:
        print(e)
        return

    print("\n=== Node Allocations ===")
    allocations = _parse_records(client, "/cluster/nodes/by-hostname/", "allocation")
    if not allocations:
        print("No allocations found")
    else:
        print(f"{'Hostname':<15} {'Type':<8} {'IP':<15} {'MAC':<17} {'Site':<22} {'Allocated At'}")
        print("-" * 102)

        for hostname, allocation in allocations:
            allocated_at = _format_allocated_at(allocation.get('allocated_at', 'Unknown'))
            site, site_ip = allocation.get('site'), allocation.get('site_ip')
            site_display = f"{site} {site_ip}" if site and site_ip else '-'
            print(f"{hostname:<15} {allocation.get('type', 'unknown'):<8} {allocation.get('ip', 'unknown'):<15} {allocation.get('mac', 'unknown'):<17} {site_display:<22} {allocated_at}")

    reserved = _parse_records(client, host_reservation.RESERVED_PREFIX, "reservation")
    if reserved:
        print("\n=== Reserved Hostnames ===")
        print(f"{'Hostname':<15} {'Reserved At':<20} {'Note'}")
        print("-" * 60)
        for hostname, record in reserved:
            reserved_at = _format_allocated_at(record.get('reserved_at', 'Unknown'))
            print(f"{hostname:<15} {reserved_at:<20} {record.get('note', '')}")

def _format_lease(lease, now):
    expires_str = lease.get('expires', 'Unknown')
    status = 'Unknown'

    if expires_str != 'Unknown':
        try:
            expires = datetime.fromisoformat(expires_str)
            expires_str = expires.strftime('%Y-%m-%d %H:%M:%S')
            status = 'Active' if expires > now else 'Expired'
        except (ValueError, TypeError):
            pass

    return expires_str, status


def list_leases():
    """List all DHCP leases from etcd"""
    try:
        client = get_etcd_client()
    except Exception as e:
        print(e)
        return

    print("\n=== DHCP Leases ===")
    leases = _parse_records(client, "/cluster/dhcp/leases/", "lease")
    if not leases:
        print("No leases found")
        return

    print(f"{'MAC Address':<17} {'IP':<15} {'Hostname':<15} {'Expires':<19} {'Status'}")
    print("-" * 85)

    now = datetime.now()
    for mac_key, lease in leases:
        expires_str, status = _format_lease(lease, now)
        hostname = lease.get('hostname', '')
        ip = lease.get('ip', 'unknown')

        # Display the MAC from lease data (with colons) if available, otherwise use key
        display_mac = lease.get('mac', mac_key)
        print(f"{display_mac:<17} {ip:<15} {hostname:<15} {expires_str:<19} {status}")

def delete_by_hostname(hostname):
    """Delete all etcd entries related to a hostname"""
    try:
        client = get_etcd_client()
    except Exception as e:
        print(e)
        return False
    
    print(f"Deleting all entries for hostname: {hostname}")
    
    # Get the allocation to find the MAC address
    allocation_data = client.get(f"/cluster/nodes/by-hostname/{hostname}")
    if not allocation_data[0]:
        print(f"No allocation found for hostname: {hostname}")
        return False
    
    try:
        allocation = json.loads(allocation_data[0].decode())
        mac = allocation['mac']
        # Normalize MAC to lowercase without separators for etcd keys
        normalized_mac = mac.lower().replace(':', '').replace('-', '')
        ip = allocation['ip']
        
        print(f"Found allocation: {hostname} -> {ip} (MAC: {mac})")
        
        keys_to_delete = [
            f"/cluster/nodes/by-hostname/{hostname}",
            f"/cluster/nodes/by-mac/{normalized_mac}",
            f"/cluster/dhcp/leases/{normalized_mac}"
        ]
        
        deleted_count = 0
        for key in keys_to_delete:
            try:
                result = client.delete(key)
                if result:
                    print(f"Deleted: {key}")
                    deleted_count += 1
                else:
                    print(f"Not found: {key}")
            except Exception as e:
                print(f"Error deleting {key}: {e}")
        
        print(f"Successfully deleted {deleted_count} entries for {hostname}")
        return deleted_count > 0
        
    except Exception as e:
        print(f"Error processing allocation data: {e}")
        return False

def delete_by_mac(mac):
    """Delete all etcd entries related to a MAC address"""
    try:
        client = get_etcd_client()
    except Exception as e:
        print(e)
        return False
    
    # Normalize MAC address
    normalized_mac = mac.lower().replace(':', '').replace('-', '')
    
    print(f"Deleting all entries for MAC: {mac} (normalized: {normalized_mac})")
    
    # Get the allocation to find the hostname
    allocation_data = client.get(f"/cluster/nodes/by-mac/{normalized_mac}")
    if not allocation_data[0]:
        print(f"No allocation found for MAC: {mac}")
        # Still try to delete lease entry using normalized MAC
        try:
            result = client.delete(f"/cluster/dhcp/leases/{normalized_mac}")
            if result:
                print(f"Deleted lease entry for MAC: {mac}")
                return True
            else:
                print(f"No lease found for MAC: {mac}")
                return False
        except Exception as e:
            print(f"Error deleting lease: {e}")
            return False
    
    try:
        allocation = json.loads(allocation_data[0].decode())
        _print_allocation_found(allocation, mac)
        keys = _mac_delete_keys(allocation['hostname'], normalized_mac)
        return _delete_keys(client, keys, "MAC", mac)
    except Exception as e:
        print(f"Error processing allocation data: {e}")
        return False

def _print_allocation_found(allocation, mac):
    print(f"Found allocation: {allocation['hostname']} -> {allocation['ip']} (MAC: {mac})")


def _mac_delete_keys(hostname, normalized_mac):
    return [
        f"/cluster/nodes/by-hostname/{hostname}",
        f"/cluster/nodes/by-mac/{normalized_mac}",
        f"/cluster/dhcp/leases/{normalized_mac}"
    ]


def _delete_keys(client, keys, label, source):
    deleted_count = 0
    for key in keys:
        try:
            result = client.delete(key)
            if result:
                print(f"Deleted: {key}")
                deleted_count += 1
            else:
                print(f"Not found: {key}")
        except Exception as e:
            print(f"Error deleting {key}: {e}")
    print(f"Successfully deleted {deleted_count} entries for {label} {source}")
    return deleted_count > 0


def _looks_like_mac(target):
    return ':' in target or len(target.replace(':', '').replace('-', '')) == 12


def _delete_target(target):
    """Delete by MAC when the target looks like one, else by hostname."""
    if _looks_like_mac(target):
        return delete_by_mac(target)
    return delete_by_hostname(target)


def main():
    parser = argparse.ArgumentParser(description='DHCP Lease Manager')
    subparsers = parser.add_subparsers(dest='command', help='Available commands')

    subparsers.add_parser('allocations', help='List all node allocations')
    subparsers.add_parser('leases', help='List all DHCP leases')
    subparsers.add_parser('all', help='List both allocations and leases')

    delete_parser = subparsers.add_parser('delete', help='Delete entries')
    delete_parser.add_argument('target', help='Hostname or MAC address to delete')

    args = parser.parse_args()
    if not args.command:
        parser.print_help()
        return

    # Some etcd/http libraries honor proxy env; direct cluster traffic does not.
    os.environ.pop('http_proxy', None)
    os.environ.pop('https_proxy', None)

    if args.command == 'all':
        list_allocations()
        list_leases()
    elif args.command == 'allocations':
        list_allocations()
    elif args.command == 'leases':
        list_leases()
    elif args.command == 'delete':
        if _delete_target(args.target):
            print("Deletion completed successfully")
        else:
            print("Deletion failed")
            sys.exit(1)

if __name__ == '__main__':
    main()

"""
Site-local DNS names: the site registry.

A site is a named IPv4 network (a colo segment, a site LAN). Declare it once
with `ycluster site add <label> <cidr>...`. Nodes report their own IPv4
addresses through the inventory collector (`ycluster inventory collect`,
which stores `ipv4_addresses` in the hardware facts); the cluster matches
them against the site subnets and records the matching `site` + `site_ip` on
the node allocation. The admin API serves <hostname>.<site>.xc at that
address (see docs/operations/wireguard.md).
"""

import json
import sys

from ..utils import sites


def register_site_commands(subparsers):
    p = subparsers.add_parser('site', help='Site-local DNS names (site registry)')
    p.set_defaults(func=lambda args: args.parser.print_help(), parser=p)
    sub = p.add_subparsers(dest='site_command', help='Site commands')

    add_p = sub.add_parser('add', help='Declare a site and the IPv4 subnet(s) it covers')
    add_p.add_argument('label', help='Site label (one lowercase DNS label, e.g., colo)')
    add_p.add_argument('subnets', nargs='+', metavar='CIDR',
                       help='IPv4 network(s) of the site (e.g., 203.0.113.0/24)')
    add_p.set_defaults(func=site_add)

    list_p = sub.add_parser('list', help='List declared sites')
    list_p.add_argument('--json', dest='as_json', action='store_true')
    list_p.set_defaults(func=site_list)

    rm_p = sub.add_parser('remove', help='Remove a declared site')
    rm_p.add_argument('label')
    rm_p.set_defaults(func=site_remove)


def site_add(args):
    try:
        record = sites.add_site(args.label, args.subnets)
    except ValueError as e:
        print(f"Error: {e}", file=sys.stderr)
        sys.exit(1)
    print(f"site {record['label']}: {', '.join(record['subnets'])}")


def site_list(args):
    all_sites = sites.list_sites()
    if args.as_json:
        print(json.dumps(all_sites, indent=2))
        return
    if not all_sites:
        print("No sites declared (ycluster site add <label> <cidr>...)")
        return
    print(f"{'LABEL':<12} {'SUBNETS':<30} UPDATED")
    for site in all_sites:
        print(f"{site['label']:<12} {', '.join(site['subnets']):<30} "
              f"{site.get('updated_at') or '-'}")


def site_remove(args):
    try:
        sites.remove_site(args.label)
    except KeyError:
        print(f"Error: Site '{args.label}' not found", file=sys.stderr)
        sys.exit(1)
    print(f"removed site {args.label}")

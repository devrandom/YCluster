"""GPU VM hosting and per-user SSH access management."""

import argparse
from datetime import timedelta

from ..utils import vm_idle
from ..utils import vm_manager as vm


def register_vm_commands(subparsers):
    p = subparsers.add_parser('vm', help='GPU VM hosting (Incus)')
    p.set_defaults(func=lambda args: args.parser.print_help(), parser=p)
    sub = p.add_subparsers(dest='vm_command', help='vm commands')

    lp = sub.add_parser('launch', help='Launch a GPU VM or container')
    lp.add_argument('name')
    lp.add_argument('--owner', required=True,
                    help='Registered user who owns (and can SSH to) the instance')
    lp.add_argument('--gpus', type=int, default=1,
                    help='VM: number of GPUs to pass through (0 = none). '
                         'Container: 0 to detach the shared GPU, anything '
                         '>0 keeps it (single shared GPU per host).')
    lp.add_argument('--cpu', type=int, default=8)
    lp.add_argument('--mem', default='32GiB')
    lp.add_argument('--type', dest='instance_type',
                    choices=['auto', 'vm', 'container'], default='auto',
                    help="Instance type. 'auto' (default) picks per-host: "
                         "vm on VM hosts (NVIDIA passthrough), container on "
                         "container hosts (AMD shared GPU).")
    lp.add_argument('--image', default=None,
                    help='Override the default image for the chosen type.')
    lp.add_argument('--bill', action='store_true',
                    help='Bill this runtime to the owner (CLI operations '
                         'default to non-billable admin/debug time)')
    lp.set_defaults(func=lambda a: vm.vm_launch(
        a.name, a.owner, a.gpus, a.cpu, a.mem, a.image, a.instance_type,
        billable=a.bill))

    ap = sub.add_parser('alter', help='Alter parameters of an existing VM')
    ap.add_argument('name')
    ap.add_argument('--owner', default=None,
                    help='New owner (must have SSH keys registered). '
                         'Re-syncs bastion + injected SSH keys.')
    ap.add_argument('--add-user', action='append', default=None, metavar='USER',
                    help='Grant a registered user SSH access to this VM '
                         '(repeatable; must have keys registered). '
                         'Re-syncs bastion + injected SSH keys.')
    ap.add_argument('--remove-user', action='append', default=None,
                    metavar='USER',
                    help='Revoke a registered user\'s SSH access to this VM '
                         '(repeatable). Re-syncs bastion + injected SSH keys.')
    ap.add_argument('--gpus', type=int, default=None,
                    help='New GPU count. Live-applies for containers '
                         '(profile device add/remove); for VMs, the VM '
                         'must be stopped, then GPUs are detached and the '
                         'new count is attached from the pool. Never '
                         'restarts a running VM.')
    ap.add_argument('--cpu', type=int, default=None,
                    help='New vCPU count (live-applies).')
    ap.add_argument('--mem', default=None,
                    help='New memory limit (e.g. 32GiB; live-applies, '
                         'visible to the guest on next boot).')
    ap.add_argument('--type', dest='instance_type', default=None,
                    choices=['auto', 'vm', 'container'],
                    help="Instance type. Not supported on an existing "
                         "VM (would require destroy + relaunch).")
    ap.add_argument('--image', default=None,
                    help='Override the default image. Not supported on '
                         'an existing VM (would require destroy + relaunch).')
    ap.add_argument('--bill', action='store_true',
                    help='Bill this admin op to the owner (CLI ops '
                         'default to non-billable admin/debug time)')
    ap.add_argument('--bill-default', dest='bill_default',
                    action='store_true', default=None,
                    help='Persistently bill this VM\'s CLI-initiated '
                         'runtimes to the owner (registry-only change)')
    ap.add_argument('--no-bill-default', dest='bill_default',
                    action='store_false',
                    help='Revert this VM to non-billable CLI runtimes')
    ap.set_defaults(func=lambda a: vm.vm_alter(
        a.name, owner=a.owner, gpus=a.gpus, cpu=a.cpu, mem=a.mem,
        image=a.image, instance_type=a.instance_type, billable=a.bill,
        billable_default=a.bill_default,
        add_users=a.add_user, remove_users=a.remove_user))

    lsp = sub.add_parser('list', help='List registered VMs')
    lsp.add_argument('--global', dest='global_', action='store_true',
                     help='List VMs on every host, not just this one')
    lsp.set_defaults(func=lambda a: vm.vm_list(global_=a.global_))

    sp = sub.add_parser('stop', help='Stop a VM')
    sp.add_argument('name')
    sp.add_argument('--bill', action='store_true',
                    help='Mark as billable (owner-requested) rather than admin/debug')
    sp.add_argument('--keep-gpus', dest='keep_gpus', action='store_true',
                    help="Keep the VM's passthrough GPUs attached to the "
                         "stopped instance. Default: detach them back to the "
                         "host pool (like a scheduled stop) so other VMs can "
                         "use them; the next start re-acquires the registered "
                         "count. Use this for a maintenance stop/start cycle "
                         "where no other launch may take the cards.")
    # Historical alias: stop returned GPUs only when asked before the
    # default flipped, so scripts that still pass --release keep working.
    sp.add_argument('--release', dest='keep_gpus', action='store_false',
                    help=argparse.SUPPRESS)
    sp.set_defaults(func=lambda a: vm.vm_stop(
        a.name, billable=True if a.bill else None,
        release=not a.keep_gpus))

    stp = sub.add_parser('start', help='Start a stopped VM')
    stp.add_argument('name')
    stp.add_argument('--gpus', type=int, default=None,
                    help='Number of passthrough GPUs to attach for this '
                         'start (default: the VM\'s registered GPU count; '
                         'capped at that count; 0 runs without GPUs)')
    stp.add_argument('--bill', action='store_true',
                    help='Bill this runtime to the owner (CLI default: non-billable)')
    stp.add_argument('--migrate', action='store_true',
                    help='Migrate the legacy virtiofs share to a block '
                         'image before starting (otherwise migrates never '
                         'run automatically)')
    stp.set_defaults(func=lambda a: vm.vm_start(
        a.name, billable=True if a.bill else None,
        gpus=a.gpus, migrate=a.migrate))

    rsp = sub.add_parser('restart', help='Stop (if running) and start a VM')
    rsp.add_argument('name')
    rsp.add_argument('--bill', action='store_true',
                    help='Bill the continued runtime to the owner')
    rsp.set_defaults(func=lambda a: vm.vm_restart(
        a.name, billable=True if a.bill else None))

    dp = sub.add_parser('destroy', help='Delete a VM and its registration')
    dp.add_argument('name')
    dp.set_defaults(func=lambda a: vm.vm_destroy(a.name))

    rp = sub.add_parser('resize', help="Grow a VM's root disk")
    rp.add_argument('name')
    rp.add_argument('size', help='New disk size, e.g. 160GiB')
    rp.set_defaults(func=lambda a: vm.vm_resize(a.name, a.size))

    rdp = sub.add_parser('resize-data',
                         help="Grow a VM's NAS data image and its ext4 "
                              "filesystem (VM must be stopped)")
    rdp.add_argument('name')
    rdp.add_argument('size', help='New data-disk size, e.g. 200GiB')
    rdp.set_defaults(func=lambda a: vm.vm_resize_data(a.name, a.size))

    gp = sub.add_parser('gpus', help='Show passthrough GPU allocation')
    gp.set_defaults(func=lambda a: vm.vm_gpus())

    rgp = sub.add_parser(
        'release-gpus',
        help="Detach a stopped VM's passthrough GPUs back to the host "
             "pool (the next start re-acquires its registered count)")
    rgp.add_argument('name')
    rgp.set_defaults(func=lambda a: print(
        f"Released {vm.release_gpus(a.name)} GPU(s) from '{a.name}'."))

    pip = sub.add_parser(
        'pin-ips',
        help='Pin a static IP on every existing VM/container (migration '
             'helper; new launches pin automatically).')
    pip.set_defaults(func=lambda a: _print_pins(vm.pin_existing_vms()))

    smp = sub.add_parser(
        'sample', help='Snapshot local incus state to etcd (vm-state-sampler timer)')
    smp.set_defaults(func=lambda a: vm.sample_state())

    slp = sub.add_parser(
        'sync-limits',
        help='Backfill cpu/mem from local incus into VMS_PREFIX '
             '(one-shot; new launches persist them automatically)')
    slp.set_defaults(func=lambda a: vm.vm_sync_limits())

    rcp = sub.add_parser(
        'reconcile', help='Converge local instances to desired power state (vm-reconciler timer)')
    rcp.set_defaults(func=lambda a: vm.reconcile())

    sdp = sub.add_parser(
        'sync-dns',
        help='Reconcile bridge dnsmasq host-records with the pinned '
             'instance IPs (launch/destroy/pin-ips sync automatically; '
             'run this after manual incus changes or to backfill).')
    sdp.set_defaults(func=lambda a: _print_dns_sync(vm.sync_dns_records()))

    idp = sub.add_parser(
        'idle',
        help='Report VMs that have been running without meaningful GPU '
             'activity for a day (vm-idle-alert timer runs --notify)')
    idp.add_argument('--notify', action='store_true',
                     help='Send a Zulip DM to each idle VM\'s owner '
                          '(once per idle episode, re-alerted daily)')
    idp.add_argument('--stream', default=None,
                     help='Zulip stream to post to when the owner has no '
                          'account in the realm')
    idp.add_argument('--hours', type=float, default=24,
                     help='Idle window in hours (default: 24)')
    idp.add_argument('--mute-owner', metavar='EMAIL',
                     help='Stop alerting this owner about any VM, then exit')
    idp.add_argument('--unmute-owner', metavar='EMAIL',
                     help='Resume alerting this owner, then exit')
    idp.set_defaults(func=_vm_idle)

    bp = sub.add_parser('bastion-sync',
                        help='Regenerate the bastion SSH access list from etcd')
    bp.set_defaults(func=lambda a: vm.bastion_sync())

    bwp = sub.add_parser('bastion-watch',
                         help='Long-running: re-sync the bastion on every '
                              'user/VM registry change (systemd service)')
    bwp.set_defaults(func=lambda a: vm.bastion_watch())

    # --- ssh key registry ---
    ssh_p = sub.add_parser('ssh', help='Manage per-user SSH keys for VM access')
    ssh_p.set_defaults(func=lambda a: a.parser.print_help(), parser=ssh_p)
    ssh_sub = ssh_p.add_subparsers(dest='vm_ssh_command')

    sap = ssh_sub.add_parser('add', help="Register a user's SSH public key")
    sap.add_argument('user')
    sap.add_argument('key', nargs='+', help='SSH public key (may be unquoted)')
    sap.set_defaults(func=_ssh_add)

    slp = ssh_sub.add_parser('list', help="List users, or one user's keys")
    slp.add_argument('user', nargs='?')
    slp.set_defaults(func=lambda a: vm.user_list(a.user))

    srp = ssh_sub.add_parser('remove', help="Remove a user's key (substring match)")
    srp.add_argument('user')
    srp.add_argument('key', help='Key text or a unique substring to match')
    srp.set_defaults(func=_ssh_remove)


def _vm_idle(args):
    if args.mute_owner and args.unmute_owner:
        raise SystemExit('use only one of --mute-owner and --unmute-owner')
    if args.mute_owner or args.unmute_owner:
        owner = args.mute_owner or args.unmute_owner
        muted = vm_idle.set_suppressed(owner, bool(args.mute_owner))
        print(('Muted ' if args.mute_owner else 'Unmuted ') + owner)
        print('Muted owners: ' + (', '.join(muted) or '(none)'))
        return
    idle_after = timedelta(hours=args.hours)
    results = vm_idle.report(idle_after=idle_after)
    print(vm_idle.format_report(results))
    if args.notify:
        vm_idle.notify(results, idle_after=idle_after, stream=args.stream)


def _ssh_add(args):
    vm.user_add_key(args.user, ' '.join(args.key))
    vm.vm_sync_keys(args.user)
    vm.bastion_sync()


def _ssh_remove(args):
    vm.user_remove_key(args.user, args.key)
    vm.vm_sync_keys(args.user)
    vm.bastion_sync()


def _print_dns_sync(changed):
    if not changed:
        print("No changes — every bridge's host-records already match "
              "the pins.")
        return
    for bridge, records in sorted(changed.items()):
        print(f"{bridge}: {len(records)} host-record(s)")
        for r in records:
            print(f"  {r}")


def _print_pins(changes):
    if not changes:
        print("No changes — every instance on this host is already pinned "
              "(or only the bastion is present).")
        return
    print(f"Pinned {len(changes)} instance(s):")
    for name, ip, note in changes:
        print(f"  {name:<24} {ip:<16}  ({note})")
    print("\nThe pin takes effect on next DHCP renewal (≈1h) or on the "
          "next instance restart.")
    print("Restart now for immediate effect plus to activate "
          "port_isolation / ipv4_filtering from the updated profile.")

# NAS provisioning

This procedure is for a six-bay Ugreen NAS used as a YCluster NAS node. The
current NAS convention is an NVMe boot disk, rotating-disk ZFS storage, and a
`dev` account at UID/GID 1000 for data ownership.

## Hardware

1. Install one NVMe drive in the Ugreen M.2 slot. This is the boot disk.
2. Install four rotating drives in the drive bays. Leave the remaining bay or
   slot empty unless a later change specifies how it will be used.
3. Connect the first Ethernet port to the cluster LAN.

## OS installation

1. Download the current Ubuntu Server 24.04 LTS live ISO and write it to a USB
   flash drive. Verify the ISO checksum before using it.
2. On Ugreen NASync hardware, enter firmware/BIOS setup first (`Ctrl+F2` during
   power-on) and disable the hardware watchdog: **Advanced → WatchDog
   Settings** → `Watch Dog Control` → `Disabled`, then save and reset. The
   watchdog assumes UGOS is running and forces a reboot after a few minutes
   while you are in BIOS or the Ubuntu installer, so disable it as the first
   action in BIOS and re-enter BIOS after the reset for any other changes.
3. Boot the NAS from the USB drive: press `Ctrl+F12` during power-on for the
   boot menu and select the USB device. Use UEFI boot, not legacy/CSM.
4. Install Ubuntu Server on the NVMe drive only:
   - Select `/dev/nvme0n1`, or the equivalent single NVMe device, as the target.
   - Do not partition or mount the rotating drives during installation.
   - Use the guided LVM layout.
   - Install the SSH server.
5. During install, create the initial user as `dev` and set a one-time
   password. It must be the first real user so it receives UID/GID 1000.
6. After the first reboot, remove the USB drive, boot the NVMe disk, and verify
   the identity and ownership account:

   ```console
   id dev
   ```

   It must report `uid=1000(dev)` and `gid=1000(dev)`. Do not continue if a
   different account owns UID 1000; re-image rather than renumbering accounts.

7. Apply updates.

## Bootstrap

Run the WireGuard client bootstrap with the NAS node type:

```console
curl -fsSL "$ADMIN_API_URL/bootstrap/wg" | sudo bash -s -- --type nas
```

Have the cluster admin approve the WireGuard client.

The bootstrap refuses a vendor image that ships any other UID >= 1000 account
in `sudo` or `lxd` (the steady-state baseline is `root` plus `admin`). The
account that runs the bootstrap through `sudo` — the installer's `dev` user
here — is allowed through and removed from `sudo`/`lxd` once `admin` is set
up, so run the bootstrap as `dev` with `sudo` and do not pre-strip its sudo.

Hostname auto-allocation takes the lowest free number for the node type, so a
name that must stay unused (for example a box already on the LAN that is not a
cluster member) has to be reserved first. Otherwise the new NAS takes that
slot:

```console
ycluster dhcp reserve nas2        # on a core node; the new NAS then gets nas3
```

Reserving is skipped by both the LAN DHCP allocator and the WireGuard register
path. Release it with `ycluster dhcp unreserve <hostname>`.

## Storage pool

The bootstrap does not install ZFS. Install it and create one RAIDZ1 pool
named after the NAS number (`near<N>` for `nas<N>`) across the four rotating
drives:

```console
sudo apt-get install -y zfsutils-linux
sudo zpool create -o ashift=12 -O compression=on near3 raidz1 \
  /dev/disk/by-id/ata-DISK1 /dev/disk/by-id/ata-DISK2 \
  /dev/disk/by-id/ata-DISK3 /dev/disk/by-id/ata-DISK4
```

Use the `/dev/disk/by-id/` paths (not `/dev/sdX`) so the pool does not depend
on probe order. The pool name becomes its mountpoint (`/near3`), and
`ashift=12` matches the drives' 4K physical sectors. `zfsutils-linux` also
installs the monthly scrub cron and `zfs-zed`; the `zfs-pool-exporter` timer
from `app/setup-nas.yml` picks the pool up on its next run.

`app/setup-nas.yml` exports `nas_nfs_export`, whose shared default is
`/near1/vm`. On a NAS whose pool is not `near1`, override it in the private
host_vars (for example `nas_nfs_export: /near3/vm`), then re-run:

```console
./run-playbook.sh app/setup-nas.yml --limit nas3
```

Without the override the export directory is created on the root filesystem
instead of the pool. Whole-pool or additional exports go in
`nas_nfs_exports_extra`.

To export the same subtree to an additional network (for example a site LAN
that reaches the NAS on a non-cluster subnet), override `nas_nfs_exports` in
the private host_vars with the extra network appended to
`vm_data_nfs_export_net`, and add that subnet to
`host_firewall_networks_extra` so the host firewall lets the NFS port in.

`app/mount-nas-share.yml` mounts any `nas_nfs_mounts_extra` entries on the
Linux compute hosts (systemd mount units plus retry timers) and on macOS
hosts (a per-mount launchd retry script). macOS nodes set
`vm_data_nfs: false` in `group_vars/macos.yml` and use `mount_nfs`-compatible
mount options (`vers=4.1`, no `nconnect`/`nocto`, and `resvport` because
macOS defaults to an unprivileged source port that the Linux server's default
`secure` export rejects).


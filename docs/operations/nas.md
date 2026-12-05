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
2. Boot the NAS from the USB drive. On Ugreen NASync hardware, press `Ctrl+F12`
   during power-on for the boot menu and select the USB device; use `Ctrl+F2`
   to enter firmware/BIOS setup. Use UEFI boot, not legacy/CSM.
3. Install Ubuntu Server on the NVMe drive only:
   - Select `/dev/nvme0n1`, or the equivalent single NVMe device, as the target.
   - Do not partition or mount the rotating drives during installation.
   - Use the guided LVM layout.
   - Install the SSH server.
4. During install, create the initial user as `dev` and set a one-time
   password. It must be the first real user so it receives UID/GID 1000.
5. After the first reboot, remove the USB drive, boot the NVMe disk, and verify
   the identity and ownership account:

   ```console
   id dev
   ```

   It must report `uid=1000(dev)` and `gid=1000(dev)`. Do not continue if a
   different account owns UID 1000; re-image rather than renumbering accounts.

6. Apply updates.

## Bootstrap

Run the WireGuard client bootstrap with the NAS node type:

```console
curl -fsSL "$ADMIN_API_URL/bootstrap/wg" | sudo bash -s -- --type nas
```

Have the cluster admin approve the WireGuard client.


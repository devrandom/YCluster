---
name: wan-file-copy
description: Copy large datasets between hosts or NAS exports across sites or WAN links with parallel streams, choosing rclone or parallel rsync and avoiding latency-bound NFS-through-a-VM paths. Use for bulk cross-site transfers.
---

# WAN file copy

Bulk copies over a WAN are usually limited by per-stream latency, not tool
choice or CPU. Pick the data path and concurrency before tuning flags.

## Pick the data path first

- Avoid running the copy from a VM or container whose data disks are NFS
  mounts on both ends when a host can do the work. The extra guest plus
  high-latency NFS reads can be orders of magnitude slower than the link.
- Run from a relay host that has one endpoint on a fast local or LAN path and
  a direct network path to the other. In YCluster this is usually a storage
  node (especially the gateway/WireGuard hub) that can read one NAS export
  over the core LAN and SSH to the other NAS host.
- Before starting, confirm:
  - the relay sees the source locally or over low-latency LAN
    (`ls <source-path>`, `findmnt`);
  - the destination path exists and has space (`ssh` probe, `df -h`);
  - which route the destination uses (`ip route get <dest-ip>`); prefer a
    direct site/WG path over hairpinning through another host;
  - available tools: `command -v rclone rsync`. Do not install a third-party
    binary ad hoc on prod; use the repo's package/provisioning path or fall
    back to rsync.

## Tool choice

### rclone (preferred when installed and POSIX metadata does not matter)

- Supports two remotes in one command (`rclone copy src:/path dst:/path`).
  The data still relays through the host running rclone unless the two
  backends support server-side copy; local and SFTP backends do not.
- Has native parallelism: `--transfers` for files, `--checkers`, and
  `--multi-thread-streams` / `--multi-thread-cutoff` for large files where
  the backend and version support it (recent SFTP supports multi-thread
  uploads; check `rclone version` on the relay).
- It does not preserve hardlinks, and ACL/xattr/sparse fidelity is weaker than
  rsync. Do not choose it when those matter.
- `rclone copy` is additive; `rclone sync` deletes destination extras. Pick
  deliberately, especially for a snapshot copy.

### rsync (installed on cluster hosts; use when POSIX fidelity matters)

- rsync cannot have both source and destination remote (`The source and
  destination cannot both be remote`). Run it on a relay with one side as a
  local path and the other as `host:/path` via SSH.
- Preserve POSIX metadata only when needed: `-aHAXS --numeric-ids` for
  archive, hardlinks, ACLs, xattrs, sparse files, and numeric IDs. Otherwise
  drop `-A/-X/-S` to avoid extra metadata RPCs on high-latency mounts.
- Throughput flags: `--whole-file` (skip delta work; default for local paths),
  no compression (`-z` wastes CPU on already-compressed data and fast links),
  `--numeric-ids`.
- rsync is single-stream. Parallelize by splitting the source tree into
  independent jobs (large files separately, subdirectory groups otherwise)
  and running each in its own rsync/SSH stream under one wrapper. 8–12
  streams is a reasonable starting point for a ~1 GbE path; measure before
  adding more. Splitting can break hardlinks shared across groups.
- Do not add `--delete` to a snapshot copy unless exact mirroring is intended
  and approved; verify the destination before considering it.

## Tuning and measuring

- Measure single-stream throughput first, then the link rate
  (`/proc/net/dev`, `ip -s link`) and CPU. If one stream is far below link
  capacity, add streams rather than tuning that stream.
- For rsync, sum `rchar` from `/proc/<pid>/io` across the rsync PIDs to
  measure aggregate throughput. `--info=progress2` output is mostly carriage
  returns and can buffer or look stale in journald; per-job log files are
  easier to inspect.
- If NFS reads are unavoidable, check the mount's BDI readahead: find the
  mount's device major:minor in `/proc/self/mountinfo`, then read
  `/sys/class/bdi/<maj:min>/read_ahead_kb`. The default is often 128 KiB; on
  a high-RTT link raising it to 4 MiB can give a large single-stream
  improvement. This is runtime-only and per-superblock; revert it after an
  ad-hoc change.
- For many small files, per-file metadata RPCs can dominate; parallelize
  across directories and expect diminishing returns from larger streams.

## Background execution and logging

- Do not leave a long copy attached to an interactive/exec session. On the
  relay run a transient systemd unit:
  `systemd-run --unit=<copy-name> /bin/bash /root/<wrapper>.sh`.
  Transient units die on relay reboot; note that and clean up afterwards.
- Have the wrapper start N jobs, write each job's `--info=progress2 --stats`
  to its own log, append `START`/`DONE rc=...` lines to a status file, wait
  for all jobs, and exit non-zero if any failed.
- Stop jobs with `systemctl stop` (SIGTERM), not SIGKILL, so rsync removes
  its temp files. Check the destination for `.filename.XXXXXX` partials
  before restarting or declaring success.

## Verification and cleanup

- Confirm every job's status is `rc=0`; check final file sizes/mtimes,
  ownership, and sample checksums.
- Verify numeric ownership mapping across NFS/SFTP. NFS all-squash may make
  source files appear as the squashed UID on the relay; rsync with
  `--numeric-ids` preserves the final UID. rclone/SFTP may not preserve
  arbitrary numeric ownership; check the created files.
- Remove one-off wrapper scripts/logs when done, revert any runtime sysfs
  tuning, and confirm no leftover rsync/ssh processes remain.

## Examples

```bash
# rclone: direct two-remote copy (or local NFS source + SFTP destination)
rclone copy --transfers=8 --checkers=16 --multi-thread-streams=4 --progress \
  /mnt/source-export/dataset/ dst-sftp:/export/dataset/

# parallel rsync shape: one job per subtree/group, relay side local, dest over SSH
rsync -aHAXS --numeric-ids --whole-file --info=progress2 --stats \
  -e 'ssh -o BatchMode=yes' /mnt/source-export/dataset/<part> \
  dst-host:/export/dataset/
```

When using the cluster-exec MCP, use the `hostname` argument for the relay and
other single-host probes; nested `ssh` (e.g. `rsync -e 'ssh ...'` to a second
host) and rclone are allowed inside the `run()` command.

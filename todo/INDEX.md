# TODO

One file per issue, grouped by subject matter. Items within each section
are ordered by priority — top is "do this next". Items flagged **[HIGH]**
caused real outages, are cross-cutting and unblock other items, or are
otherwise urgent. Completed or no-longer-relevant items move to
`archive/` and are listed in `DONE.md`.

Categories: [security](#security) ·
[networking](#networking) ·
[lifecycle](#lifecycle) ·
[incus](#incus) ·
[monitoring](#monitoring) ·
[operations](#operations) ·
[architecture](#architecture) ·
[code-quality](#code-quality) ·
[inference](#inference) ·
[authentik](#authentik)

## Security
- **[HIGH]** [etcd RBAC by client cert](security/etcd-rbac-by-cert.md) — one shared `etcd-client` cert today; an Incus-host compromise leaks every secret in etcd. Split identity into `etcd-storage` (all s*) and `etcd-compute` (c*/nv*/nas*), turn on RBAC, consolidate secret prefixes under `/cluster/config/`.
- **[HIGH]** [Kernel CVEs are invisible to osv-feed](security/kernel-cve-tracking.md) — no host kernel is in the tracked package set, so a kernel CVE (e.g. CVE-2026-99288 "NoisyTCP", pre-auth remote panic, no fix shipped yet) yields no finding, metric or alert; track source package `linux` for every running kernel, not just the collector's, and use it to decide when the 98432 stopgap can go.
- **[MEDIUM]** [Undo the nginx2root HTTP/2 workaround once nginx is patched](security/nginx2root-http2-workaround.md) — HTTP/2 is off on every storage vhost (nginx 1.24 has no `http2 on;` directive) and SCTP is blocked on the storage nodes until a patched nginx (1.30.7/1.31.9 or the Ubuntu backport) is installed and restarted; the item carries the rollback steps and acceptance.
- **[MEDIUM]** [Detect kernel panics and make them recoverable](security/kernel-panic-detection.md) — `kernel.panic=0`, no watchdog and an unread pstore on every host, so a panic hangs the node and looks like a power cut; page on panic/oops + pstore, set `kernel.panic=10` on unattended nodes, and alert on newly published high/critical kernel CVEs instead of standing per-CVE state.
- **[MEDIUM]** [Mitigate DoS on the authentik forward-auth / proxysession path](security/authentik-forward-auth-dos-mitigation.md) — every unauthenticated hit writes a `proxysession` row (SELECT+INSERT) with no rate limit at the outpost or the gated `location /` roots; add `limit_req`, stop Blackbox probing gated endpoints, and (longer term) avoid the DB write per unauthenticated hit.
- **[MEDIUM]** [Sudo-user consistency](security/sudo-user-consistency.md) — paired with vendor cleanup; privileged set drifts node-to-node today.
- [Eval: should `dev` be a macOS admin?](security/dev-macos-admin-eval.md) — `setup-macos.yml` gives `dev` the `admin` primary group, unlike Linux where dev is deliberately not a sudoer.
- **[MEDIUM]** [SSH-key rotation](security/ssh-key-rotation.md) — no procedure; full cluster compromise if the Ansible key leaks.
- **[MEDIUM]** [Secrets-rotation](security/secrets-rotation.md) — paired; etcd `master-key` and vault secrets have no rotation flow.
- [Audit-log story](security/audit-log-story.md)
- [Intrusion detection system](security/intrusion-detection.md) — no HIDS/NIDS today; hostile process, file, login or network behaviour only surfaces if a human reads the logs. Cover external attackers and malicious users across host, network and Incus layers: per-host sensors on every node including remote hosts, plus an in-cluster network sensor; no user-IP retention beyond the existing nginx/SSH access-log window; scope packet capture separately for detection vs incident response and route findings through Alertmanager/ntfy.
- [User-data retention lifecycle](security/user-data-retention-lifecycle.md) — user data is spread across Open WebUI, Authentik, ComfyUI, MinerU, Forgejo, the inference gateway, VM disks, caches, logs and backups, each with its own default; inventory the stores, define retention and deletion per data class, make deletion propagate through caches/indexes/backups, and add an audit plus a deletion drill.
- [Real site icons without a third-party favicon service](security/favicon-proxy.md) — the Google favicon URL in citations is replaced by a local letter badge; a first-party, cached favicon fetcher (with an SSRF guard, since the host comes from retrieved pages) would restore the real icons without disclosing what a reader cites.
- [Reconsider become usage](security/become-model-audit.md)
- [core group definition](security/core-group-definition.md)

## Networking
- **[HIGH]** [Switch rathole → frp](networking/switch-rathole-to-frp.md) — rathole upstream dormant + TCP socket leak; real external HTTPS outage.
- **[HIGH]** [WG inbound ingress follows the active leader](networking/wg-inbound-follow-leader.md) — DNAT on a single uplink IP breaks remote access on gateway-VIP failover.
- **[HIGH]** [Per-node uplink failover watchdog](networking/uplink-failover-watchdog.md) — dead uplink behind a live router blackholes egress (rathole breaks too) while the metric-100 DHCP route stays.
- **[MEDIUM]** [ycluster wg delete: peer-only variant](networking/wg-delete-cascade.md) — `wg delete` silently drops live allocations; workaround documented (`wg revoke`) but not enforced.
- [Single source of truth for public vhost configs](networking/single-source-vhosts.md) — per-app vhost templates (rathole `:443`) and the frp aggregator (`127.0.0.2:17443`) drift apart; new vhosts silently 404 on the live public path (comfy).
- [ycluster https set-domain blast-radius checklist](networking/ycluster-https-set-domain-checklist.md)

## Lifecycle
DR, backups, node lifecycle, scaling/capacity.

### Backups & DR
- **[HIGH]** [Ceph off-cluster backup](lifecycle/ceph-off-cluster-backup.md) — paired with DR; docker registry blobs + any hand-placed RBD content has no off-cluster copy.
- [Periodic test-restore job](lifecycle/test-restore-job.md)
- [Backup restore subcommand](lifecycle/backup-restore-subcommand.md)
- [Age private-key custody doc](lifecycle/age-key-custody-doc.md)

### Node lifecycle
- [Replace a dead node runbook](lifecycle/replace-dead-node-runbook.md)
- [Graceful decommission runbook](lifecycle/graceful-decommission-runbook.md)
- [ycluster node add/remove/drain](lifecycle/ycluster-node-add-remove-drain.md)
- [ycluster failover](lifecycle/ycluster-failover.md)

### Scaling & capacity
- [Add-storage-node](lifecycle/add-storage-node.md)
- [Add-compute-node](lifecycle/add-compute-node.md)
- [Ceph capacity-planning](lifecycle/ceph-capacity-planning.md)

## Incus
- **[HIGH]** [Incus VM passthrough `data`: CIFS → NFSv4](incus/vm-data-cifs-to-nfs.md) — CIFS+netfs writeback deadlock wedged a GPU VM's `data` disk (D-state, needs a host reboot). Move the whole `/near1/vm` subtree to a single NFSv4 mount.
- **[HIGH]** [NAS NFS mounts fail at boot and strand VM data](incus/nas-nfs-boot-mount.md) — `bg` turns a transient NAS outage into a failed systemd mount; VM auto-start then fails on missing data images. Add a retry timer, order Incus after the mount, and fix network-online.
- **[HIGH]** [Incus VM `data`: virtiofs → block image on NFS](incus/vm-data-virtiofs-to-block.md) — remove `virtiofsd` from the guest I/O path: attach a raw image from the existing NFSv4 VM-data mount as virtio-blk (`cache=none`), with an automated per-VM migration.
- **[HIGH]** [Incus storage dir→zfs](incus/incus-storage-dir-to-zfs.md) — runaway-guest root-fs fill; caused the nv3 GPU/driver-loss cascade.
- **[HIGH]** [`vm launch` memory preflight](incus/vm-launch-memory-preflight.md) — GPU VMs pin all guest RAM; launching without enough free host memory wedged a GPU host. Fail the launch when `MemAvailable` can't cover the requested RAM.
- [A passthrough GPU can lose its vfio binding](incus/vfio-binding-drift.md) — the split is applied only at boot, so a PCIe re-enumeration drops `driver_override` and the card silently leaves the pool; because `gpu_pool()` is derived from the vfio driver, `vm gpus` and admission under-count instead of flagging it. Give the CLI the declared set and report drift.
- [Build incus VM images once, copy between hosts](incus/incus-vm-images-build-once.md)
- [Dev-cluster system tests — incus DNS](incus/dev-cluster-system-tests-dns.md)
- [Dev cluster: browsable external/TLS path](incus/dev-cluster-browsable-tls.md)
- [VM scheduling iter 3: web-driven creation](incus/vm-scheduling-iter3.md)
- [ycluster vm set-gpus](incus/ycluster-vm-set-gpus.md)

## Monitoring
- **[HIGH]** [Alternative / redundant alert delivery paths](monitoring/alternative-alert-paths.md) — single alert path (ntfy-webhook → ntfy.sh) silently drops node down/recovery when egress is unreachable; add fallback channel + durable queue + delivery-failure alert.
- **[MEDIUM]** [GPU health](monitoring/gpu-health-monitoring.md) — would have caught the nv3 GPU/driver-loss cascade (temperature / ECC / FLR events).
- **[MEDIUM]** [VM guest disk-full](monitoring/vm-disk-full-alerts.md) — same blind spot; root cause of the same nv3 cascade.
- **[MEDIUM]** [Container image scan-drift](monitoring/container-image-scan-drift.md) — snapshot vs running image can diverge (authentik false positives from a drifted snapshot); `PerimeterCVE*` alerts still surface it for now, so medium.
- [Postgres + Qdrant liveness](monitoring/pg-qdrant-liveness.md)
- [Backup freshness metric](monitoring/backup-freshness-metric.md)
- [Clock-skew alert](monitoring/clock-skew-alert.md)
- [Ansible-run-success metric](monitoring/ansible-run-success-metric.md)
- [Follow-on: failed-systemd-units](monitoring/follow-on-failed-systemd-units.md)
- **[HIGH]** [Ship cluster logs off-host](monitoring/log-shipping.md) — the IDS detection record is the only copy of every finding that does not page; ship it (and later journald) to a central store.

## Operations
- **[HIGH]** [Storage-leader election: renew lease during startup](operations/storage-leader-rbd-renewal.md) — startup blocks on `user-rbd` while holding leadership without renewing the 30s etcd lease; a slow RBD acquire produced two simultaneous leaders and teardown churn. Renew concurrently and re-check leadership before `rbd map --exclusive`.
- **[HIGH]** [Storage-leader election: graceful teardown](operations/storage-leader-graceful-teardown.md) — every routine failover today takes the aggressive path; postgres crash-stops on every drain.
- **[HIGH]** [admin-api etcd client failover](operations/admin-api-etcd-failover.md) — cached client pinned to first reachable host; on drain the health surface goes blank with a fresh timestamp, looking like a stuck failover.
- [Clean up searxng-docker stack](operations/searxng-cleanup.md) — stack removed 2026-08-01; remaining sub-items are certbot warts + container-state alerting.
- **[MEDIUM]** [Move storage-node services from docker to podman](operations/move-docker-to-podman.md) — grafana, buildkitd, open-webui, authentik, docker-registry, valkey still on docker; podman is already standard elsewhere.
- [Consolidate redundant etcd reads](operations/consolidate-etcd-reads.md)
- [s4: validate as storage-leader](operations/s4-leader-validation.md)
- [Periodic Docker image pruning](operations/docker-image-pruning.md)
- [install-mineru rebuild detection](operations/install-mineru-rebuild-detection.md)
- [NOTES.md known issues → tickets](operations/notes-known-issues.md)
- [ansible-lint CI](operations/ansible-lint-ci.md)
- [ansible-playbook --check](operations/ansible-playbook-check.md)
- [Pre-commit yaml/jinja lint](operations/pre-commit-yaml-jinja.md)
- [Auto-clean stale DHCP allocations before PDU setup](operations/pdu-dhcp-stale-entry.md)

## Architecture
- **[MEDIUM]** [A1 bootstrap trust model](architecture/a1-bootstrap-trust-model.md) — TOFU on MAC + unsigned `/bootstrap/*`; rogue LAN device can PXE-join as any node type. Document + cheap hardening (MAC-OUI, checksum).
- **[MEDIUM]** [A4 Go proxy etcd-watch restart](architecture/a4-go-proxy-watch-restart.md) — model config silently stops hot-reloading on etcd-watch break; affected every user-facing inference path.
- [A2 API keys plaintext](architecture/a2-api-keys-plaintext.md)
- [A3 RBD setup-time --exclusive](architecture/a3-rbd-exclusive-flag.md)

## Code quality
- **[HIGH]** [cluster-heartbeat error conditions](code-quality/cluster-heartbeat-error-conditions.md) — observed in production: heartbeat logged HEALTHY + Last Ping: Success while underneath Connection refused. Monitoring blind spot that masks outages.
- **[MEDIUM]** [/api/allocate existing flag](code-quality/api-allocate-existing-flag.md) — masked allocation as read during canary testing; fired a false node-down alert.
- [H1 storage-leader delegation](code-quality/h1-storage-leader-delegation.md) — breaks under `--limit`
- [H2 ignore_errors destructive](code-quality/h2-ignore-errors-destructive.md)
- [H3 systemd hardening](code-quality/h3-systemd-hardening.md)
- [H4 docker-registry UID](code-quality/h4-docker-registry-uid.md)
- [dhcp-server restart on package update](code-quality/dhcp-server-restart-on-package-update.md)
- [Go: health + handler hygiene](code-quality/go-health-probe-context.md)
- [Python: reduce health and CLI test over-mocking](code-quality/python-health-test-seams.md) — replace private-state patching and call-order assertions with a shared health probe seam and observable behavior tests.
- [Python: global etcd client cached](code-quality/python-etcd-cached-client.md)
- [ycluster CLI etcd-client.env autoload](code-quality/ycluster-cli-etcd-hosts-autoload.md)
- [/api/allocations + /api/health unauth](code-quality/api-allocations-health-unauth.md)

## Inference
- **[HIGH]** [exo: recover from a Thunderbolt wedge without a human](inference/exo-tb-wedge-recovery.md) — when the TB link wedges there is no RDMA cycle, so `MlxJaccl` placement fails forever; `exo-place.sh` retries every 30 s while the API keeps answering 200 "Command received", so nothing escalates. Add a TB-peer watchdog reboot with cooldown, an instance-appeared check with `MlxRing` fallback, an `exo.log` size guard, and decide whether a model with zero healthy backends pages instead of warns.
- **[MEDIUM]** [GPU PCIe P2P: prefer the 0xSero recipe over IOMMU off](inference/gpu-p2p-iommu.md) — the DS4.1 host is in the public 237→444 tok/s report's "before" state (IOMMU on, no NVreg P2P keys, ReBAR off). Try 0xSero's DS4.1 recipe first; if IOMMU off is required, apply it on the all-passthrough four-GPU host, not the current host. Measure stacking rather than assuming additive gain.
- **[MEDIUM]** [Rootless inference containers need a live user session for podman memory limits](inference/rootless-podman-user-session.md) — GPU backends run rootless podman as `dev`; enforcing their `--memory` cap needs a systemd user session, so root-initiated or boot-time starts fail with a cgroupfs `permission denied` and a host OOM can SIGKILL the session leaving the container a zombie. Enable lingering and add a boot-time start path.
- [OWUI: validate tool-call arguments at ingest, not on replay](inference/owui-validate-tool-calls-at-ingest.md) — a malformed tool call from SGLang's `glm47` parser got persisted into chat history; every subsequent request 400s on replayed history and the chat is permanently stuck. Fix: validate/sanitize `function.arguments` when the assistant response arrives, before persisting.
- [GLM-5.3-Flash: evaluate higher concurrency](inference/glm53-higher-concurrency.md) — `max-running-requests 8` is clamped to the `cuda-graph-max-bs-decode 8` ceiling (decode past it falls back to eager, ~4× slower); aggregate tok/s plateaus at ~550. To go faster, raise both knobs together and requalify.
- [DS4 infernal: watch for DCP support, then TP2+DCP2 vs TP4](inference/ds4-infernal-dcp.md) — II launcher gates `DCP_SIZE=1` for DS4 DSpark and has no PP axis, leaving TP4 as the only 4-GPU 256K shape; re-test TP2+DCP2 once a build lifts the gate.
- [vllm-mlx on m1 ops gaps](inference/vllm-mlx-ops.md)
- [Upstream exo prompt-logging fix](inference/upstream-exo-prompt-logging.md)
- [GPU-VM DKMS → Canonical-signed modules](inference/gpu-dkms-canonical.md)
- [MiniMax-M3 max-num-seqs knob](inference/m3-max-num-seqs.md)
- [CDI spec regeneration on GPU host](inference/cdi-spec-regen.md) — stale `/etc/cdi/nvidia.yaml` after driver upgrade or vfio→nvidia rebind; podman CDI fails on ghost devices. Wire into `gpu-passthrough-bind.sh.j2`.

## Authentik
- [Open WebUI sits entirely behind the edge outpost — carve out its pre-auth paths](authentik/open-webui-edge-pre-auth-paths.md) — all of `chat.<domain>` is edge-gated via auth_request, so OWUI's own OIDC/static/metadata/health pre-auth surface bounces through authentik (daily logouts + intermittent 500s); pre-auth `/oauth/*`+static/metadata/health exemption applied in the cluster; remaining follow-up is the edge-gate `access_token_validity` daily kick.
- [OWUI OIDC: issue refresh tokens so Open WebUI stops dropping its session daily](authentik/owui-oidc-refresh-token.md) — `provider-owui` (1-day access token, no `offline_access` granted) meant OWUI couldn't refresh and deleted its OAuth session daily; `offline_access` scope mapping + `refresh_token_validity: days=30` added and applied in the cluster. Does not fix the separate edge-gate daily kick.
- [Split passwords frontend from general](authentik/split-passwords-frontend.md)
- [Drop bcrypt hasher](authentik/drop-bcrypt-hasher.md)

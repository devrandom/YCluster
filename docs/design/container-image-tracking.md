# Container Image CVE Tracking

## Why

The perimeter update plan (`docs/design/perimeter-software-tracking.md`)
splits the externally reachable surface into apt/source packages (already
covered by `osv-feed`, see `docs/design/osv-feed.md`) and the **public app
container images** that sit on the P0-U pre-auth / P0-A authenticated
boundary. Those images are the remaining uncovered slice of "track CVEs
for all perimeter software": a CVE in the base Ubuntu packages, the Python
(uv/pip) dependencies, or the Node frontend of an image translates into a
vulnerability on the public login/pre-auth path, but no current mechanism
observes it.

## Status

- **P1 (osv-feed capability) — done in repo.** The `container` category and
  `match --container-dir` manifest matcher landed in `osv-feed/` with
  server-free tests (manifest fixture → expected findings, per-image
  first-seen, prometheus `image` label); a bare `match` run plus
  `--container-dir` covers host + container CVEs in one collector pass.
- **P2 (deploy wiring) — deployed.** `install-osv-feed.yml`
  mirrors `PyPI` and `Alpine` alongside Ubuntu/Debian/Go, publishes their
  cursors, adds
  `[tracking.container]` to the collector config, points the collector at
  `OSV_FEED_CONTAINER_DIR` (under the shared NFS snapshot), and syncs
  `config/ansible/monitoring/container-manifests/*.manifest` into that shared dir. The pending-CVE
  alerts (`PerimeterCVE*LongPending`) join on `image` so container images
  stay distinct perimeter surfaces. Manifest sync and collector runs are
  verified on the collector node.
- **P2/P3 (manifests, open-webui/zulip/authentik) — done + verified.**
  Lockfile-backed manifests use the stdlib-only
  `osv-feed/osv_feed/manifestgen.py` with a runtime `--uv-select` filter
  (`all`/`base`/`<group>`); open-webui is generated from the built image's
  actual `pip list` because its Dockerfile installs `requirements.txt`.
  Vendored manifests:
  - `config/ansible/monitoring/container-manifests/open-webui.manifest` — **318** PyPI packages from
    the built open-webui v0.12.3 / `91ea4e34` image (`pip list`; certifi/pillow/Brotli/PyArrow are direct pins).
  - `config/ansible/monitoring/container-manifests/zulip.manifest` — **201** PyPI packages from zulip
    12.7 / `9f841c64` with `--uv-select prod` (mirrors upstream
    `create-production-venv`, which runs `uv sync --only-group=prod`).
  - `config/ansible/monitoring/container-manifests/authentik.manifest` — **172** PyPI packages from
    authentik 2026.11.0 / `0973e7e14c` with `--uv-select base` (web frontend is
    baked at build).
  All three re-matched end-to-end against a real PyPI mirror with no dev
  tooling present (see per-image results below).
- **Forgejo manifest — done + deployed.** `forgejo.manifest` tracks the
  patched in-cluster image's Alpine 3.24 apk packages and linked Go modules.
  It is generated with
  `manifestgen forgejo --apk-installed <installed> --apk-release v3.24
  --go-buildinfo <buildinfo>`; apk specs use the installed DB's `o:`
  source-package origin (`brotli-libs` → `brotli`, `libexpat` → `expat`), not
  the binary `P:` name. `app/build-forgejo.yml` upgrades the upstream image's
  `libexpat 2.9.0-r0` to `2.10.0-r0` and OpenSSH `10.3_p1-r1` to `10.3_p1-r2`
  (ALPINE-CVE-2026-123158); curl, brotli-libs, and zlib arrive already fixed
  from the upstream base, and the manifest is generated from that runtime
  image. apk specs carry the release
  (`Alpine:v3.24:...`), so OSV's
  per-release entries do not leak historical-branch findings into the current
  image.
- **Vikunja manifest — generated, not yet deployed.** `vikunja.manifest`
  tracks the official 2.7.1 distroless image's Go module buildinfo (159
  specs, no apk layer). It is generated with
  `manifestgen vikunja --go-buildinfo <buildinfo>` from
  `/app/vikunja/vikunja`; `app/install-vikunja.yml` pins the amd64 digest
  `sha256:3a848c83404d…` and caches it under
  `registry.xc:5000/vikunja:2.7.1-3a848c83404d`. Re-match after first deploy.
- **P3 (authentik digest pin) — done + deployed.** `app/install-authentik.yml`
  pins the amd64 server image by digest
  (`ghcr.io/goauthentik/server@sha256:8c0a4d24…`, var `authentik_image`), cached
  under a digest-suffixed registry tag
  (`registry.xc:5000/authentik:2026.11.0-<digest>`);
  `files/authentik-compose.yaml` lets `AUTHENTIK_IMAGE` override the whole
  reference (falls back to `:tag`), and `authentik-manager` writes it to the
  compose env like the tag.
- **P4 — partially open.** `PerimeterImageOutdated` (running-ref ≠ pinned-digest
  drift needs a collector-fed expected-digest metric) remains; the runbook entry
  has landed (see the CVE/container section of `docs/operations/packages.md`),
  pending only the post-deploy close-out of the "containers" bullet in
  `todo/security/cve-tracking.md`.


## Current image inventory (ground truth)

| Image | Registry ref today | Source pin | Tier | Runs on |
|---|---|---|---|---|
| authentik server+worker | `registry.xc:5000/authentik:2026.11.0-8c0a4d243e1e` | `ghcr.io/goauthentik/server@sha256:8c0a4d24…` (var `authentik_image`) + `authentik_version: "2026.11.0"` in `app/install-authentik.yml` | P0-A (IdP + authenticated web) | storage nodes |
| open-webui | `registry.xc:5000/open-webui-with-plugins:latest` | upstream v0.12.3 `91ea4e34…` + mobile-upload/pillow/certifi/Brotli/PyArrow patches and plugins SHA `746f4b2f…` in `app/build-open-webui.yml` | P0-U (login/static/pre-auth) | storage leader |
| zulip | `registry.xc:5000/zulip:12.7-0` | docker-zulip `5b15a963…` + zulip src `9f841c64…` in `app/build-zulip.yml` | P0-U (login/registration/pre-auth) | storage leader |
| forgejo | `registry.xc:5000/forgejo:17.0.1-fcd19ff4ebc8-expat2.10.0-openssh10.3_p1-r2` | upstream `codeberg.org/forgejo/forgejo@sha256:fcd19ff4…` (17.0.1) + libexpat/OpenSSH security bumps in `app/build-forgejo.yml` | P0-U (pre-auth git/API) | storage leader |
| vikunja | `registry.xc:5000/vikunja:2.7.1-3a848c83404d` (repo-landed, not deployed) | upstream `docker.io/vikunja/vikunja@sha256:3a848c83404d…` (2.7.1) in `app/install-vikunja.yml` | P0-U (pre-auth login/API) | storage leader |

open-webui and zulip are built in-cluster from pinned source
(`build-*.yml`, no prebuilt images); authentik was previously an upstream
image pulled by mutable tag (`:2026.2.4`) and is now digest-pinned via
`authentik_image` in the service unit (repo-landed, not yet deployed).
Vikunja is an upstream distroless image pinned by amd64 manifest digest and
copied into `registry.xc`; it has no in-cluster build step.

## Per-image CVE findings (real PyPI mirror, current manifests)

Re-matched from the vendored `config/ansible/monitoring/container-manifests/`
against a populated PyPI
mirror. These are the pending findings that feed the `PerimeterCVE*LongPending`
SLA once deployed; regenerate manifests and re-run after any image bump.

| Image | findings | critical | high | no_fix_yet | affected packages |
|---|---|---|---|---|---|
| open-webui | 82 | 9 | 73 | 11 | accelerate, aiohttp, black, chromadb, cryptography, datasets, filelock, fsspec, mcp, pip, pyarrow, pyjwt, pypdf, sentence-transformers, transformers, unstructured |
| zulip | 58 | 4 | 54 | 0 | anyio, cryptography, django, msgpack, pyasn1, pyjwt, pymongo, social-auth-core, soupsieve, sqlparse, tornado, urllib3 |
| authentik | 10 | 0 | 10 | 0 | aiohttp, djangorestframework, urllib3 |
| forgejo | 0 | 0 | 0 | 0 | none |

Vikunja is not in this re-match yet: its 159-spec Go manifest is generated
but has not been run against the populated mirror. Run the collector after
the first deploy and record the result here.

Counts include acknowledged findings. The `critical` column is every critical
finding, not only the unacked ones; all currently open criticals are
acknowledged, so `PerimeterCVECriticalLongPending` stays clear. The ack matcher
also resolves a finding's `aliases`, so a GHSA ack covers the same advisory when
the PyPI feed reports it as a `PYSEC-…` ID (the earlier PYSEC/GHSA duplicates
were the source of the transient critical alert).

open-webui's pending surface is now mostly pypdf/pyjwt/cryptography highs plus
the `no_fix_yet` chromadb/accelerate findings. Forgejo 17.0.0 has no findings in
the patched runtime image; the manifest's apk specs use source-package origins
(`o:`) and carry the release (`Alpine:v3.24`), so OSV's per-release entries are
filtered to the branch the image actually runs instead of matching historical
branches.


## Vulnerability surface per image

An image's CVE surface is the union of things OSV indexes:

- the base OS layer (Ubuntu/Debian `apt` packages — open-webui `USE_SLIM`
  builds and the docker-zulip image do `apt` work during build),
- Python dependencies (uv/pip + transitive pins): open-webui backend,
  zulip Django server, authentik (Python),
- the Node/webpack frontend (open-webui Svelte; zulip serves a baked
  bundle),
- any Go component (e.g. export/import workers) — `Go` ecosystem.

All of these map to OSV ecosystems (`Ubuntu`/`Debian`, `PyPI`, `npm`,
`Go`) that the local `osv-feed` mirror already, or can cheaply, index.

## Constraints

- **No prebuilt third-party binaries.** Do not `get_url` a scanner binary.
  Tooling must be built from pinned source (`go install` at a pinned SHA)
  or be stdlib-only and live inside `osv-feed/`.
- **Leak-free.** Image manifests and digests are internal cluster state;
  keep them on the collector node or its shared NFS snapshot, never uploaded.
- **Reuse the existing model.** Findings should flow through the SAME
  pipeline as apt/source packages: local mirror → `match` →
  `osv_feed_cve_info` (`category="container"`) → `first_seen.json` →
  `PerimeterCVE*LongPending`, so SLA, ack, and routing all work unchanged.

## Recommended approach (osv-feed-native)

Rather than pulling an external image scanner, extend osv-feed to match an
**explicit `ecosystem:name=version` manifest per image** against the local
mirror — the same `name=version` spec form already used for the self-built
`frp` pin. This keeps the whole path inside the existing, tested facility
and avoids the "what was scanned vs what runs" drift that a separate
scanner introduces.

1. **Emit a manifest at build/publish time.** For source-built images
   (open-webui, zulip) generate from the pinned tree's lockfiles/manifests
   at the pinned SHA (`uv.lock` / `requirements.txt` / `package-lock.json`
   / `package.json`, base-image `apt` list), so the manifest is exact for
   the SHA we built. For authentik, generate by resolving its published
   image (layers/base + `python -m pip list` dump) at the pinned tag.
   Store as `container/<image>-<digest>.manifest` next to the OSV snapshot
   in the shared NFS snapshot directory.
2. **Mirror the ecosystems the images need** on top of the existing
   Ubuntu/Debian/Go mirror: `PyPI` (~32 MB) for the Python runtime surface
   of every image here. The web frontends are baked into static assets and
   `node_modules` is never shipped in the runtime image, so `npm` is
   intentionally out of scope for open-webui/zulip (vendoring it would be
   build-time noise); add it back only if a future image runs Node at
   runtime.
3. **Match as a `[tracking.container]` category.** osv-feed gains a
   container match mode that reads each `container/*.manifest` and matches
   every `ecosystem:name=version` line against the local records, emitting
   `osv_feed_cve_info{category="container", image="…", …}`.
4. **Digest-pin what runs.** Record the image digest (and, for authentik,
   move `:2026.2.4` to a `@sha256:…` pin) at deploy so the scanned manifest
   corresponds to the running image. Add `PerimeterImageOutdated` for
   running-ref ≠ pinned-digest drift.
5. **Alerts reuse the existing rows.** The `[tracking.container]` findings
   ride the same `PerimeterCVE*LongPending` first-seen SLA; add a
   `PerimeterCVEHighContainerLongPending` only if container findings need a
   distinct routing window.
6. **Ack per surface, not per CVE.** osv-feed acks accept a `--surface`
   (a container name, or a non-container install such as `local-ai-proxy`)
   so a shared CVE can be acknowledged on one image after a per-image review
   without suppressing it on the others. An empty `--surface` remains the
   legacy wildcard. This replaces the "container ack silences every image"
   behavior and is what makes a per-image perimeter-CVE review actionable
   without cross-cutting suppression (`docs/operations/packages.md`).

## Phased rollout

- **P1 (osv-feed capability):** add `PyPI` to the mirror/cursor set and a
  `container` category + manifest matcher in `osv-feed/` with server-free
  tests (manifest fixture → expected findings). No prod change. **Done.**
- **P2 (manifests at build):** generate `container/*.manifest` from the
  pinned trees via `osv-feed/osv_feed/manifestgen.py` with `--uv-select`
  runtime filtering, vendored at `config/ansible/monitoring/container-manifests/` (open-webui `base`,
  zulip `prod`, authentik `base`) and synced to the shared snapshot
  container directory by `install-osv-feed.yml`. **Done in repo**
  (regenerate and re-sync after
  each image/`uv.lock` bump).
- **P3 (authentik):** digest-pin `ghcr.io/goauthentik/server`
  (`authentik_image` var + compose override + manager). **Done in repo.**
- **P4 (alert + runbook):** `PerimeterImageOutdated`, and close-out of the
  "containers" bullet in `todo/security/cve-tracking.md`. The runbook entry has
  landed (`docs/operations/packages.md`); `PerimeterImageOutdated` and the
  post-deploy close-out remain. The core pending-CVE alerts already cover
  containers (image-aware join added).

## Open decisions (need owner input)

- Whether to add `PerimeterImageOutdated` (needs a collector-fed
  expected-digest metric reflecting the running ref vs. the pinned manifest
  digest).
- Whether the base OS `apt` surface inside each image should be tracked
  separately (mirrored `Ubuntu` specs for the base image) in addition to
  the PyPI runtime surface.
- Whether container findings need a distinct routing window
  (`PerimeterCVEHighContainerLongPending`) or can keep riding the shared
  `perimeter_cve` route.


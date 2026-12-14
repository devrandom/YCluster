# Third-party egress audit — authentik and Open WebUI

Scope: outbound traffic these two services make on their own, i.e. anything a
user would not expect from "sign in" and "chat". Method: read the pinned
upstream sources at the versions this repo shipped when the audit ran
(authentik `2026.8.5`, Open WebUI `v0.12.3` + our build patches); the file and
line references below are tied to those versions, so re-read them when a
pinned image moves. Then confirm the active paths on the running deployment
with read-only checks (container sockets, the settings rows, the
avatar/branding rows, cache directories). Per-instance findings — which
switches are on, which endpoints are configured — are in the private repo
(`docs/security/2026-12-02-third-party-egress-live.md`); this file is the
repeatable catalog and the switch list.

## Baseline: nothing filters egress

There is no per-service egress policy today. Host `ufw` is `deny (incoming),
allow (outgoing)`, containers get no proxy and reach the internet directly via
NAT, and neither compose file sets `offline`-style variables. So every call
below succeeds unless a switch disables it. Kinds of traffic considered expected
and not catalogued further: Postgres on the host, `inference.xc`, the OIDC
issuer, `registry.xc`, and image pulls.

## authentik (`2026.8.5`, digest-pinned)

| # | Destination | What leaves | Trigger | Switch |
|---|---|---|---|---|
| A1 | `https://goauthentik.io/api/event` (POST) | Pseudonymous install ID: `sha512(install_id)` first 16 hex chars as `User-Agent`, plus full version, deployment flavour (`compose`) and a pageview payload | Every `authentik-server` start (`lifecycle/gunicorn.conf.py`, module level, runs before migrations; 5 s timeout) | `AUTHENTIK_DISABLE_STARTUP_ANALYTICS=true` |
| A2 | `https://version.goauthentik.io/version.json` (GET) | Nothing but the request itself (IP, User-Agent) | Hourly scheduled task (`authentik/admin/tasks.py`, crontab `<fqdn_rand> * * * *`); result cached 8 h; raises an `update_available` event when upstream is newer | `AUTHENTIK_DISABLE_UPDATE_CHECK=true` |
| A3 | `https://www.gravatar.com/avatar/<sha256(email)>` (HEAD from the server, then GET from the browser) | SHA-256 of every displayed user's email; the server HEADs it (cache 8 h per host+hash) and hands the URL to the browser | Rendering any user avatar, because the tenant `avatars` field defaults to `gravatar,initials` | set tenant `avatars` to `initials` (branding blueprint or admin UI) |

Both A1 and A2 are on by default (upstream `authentik/lib/default.yml`:144-145)
and this deployment does not override them. A1 is the one to care about: it is a
deliberate phone-home with a stable per-install identifier, sent before the
first request is served, so a blackholed `goauthentik.io` also adds up to 5 s to
every server start (relevant during leader failover).

### Present but inactive

- **Error reporting**: Sentry SDK ships with an upstream DSN, but
  `error_reporting.enabled` is `false` by default (upstream
  `authentik/lib/default.yml`:96-101, `authentik/root/settings.py`:502).
  Enabling it would export tracebacks off site; if it is ever turned on, set a
  local DSN or leave it off.
- **GeoIP is local, not remote**: `geoip2`/`maxminddb` read
  `/geoip/GeoLite2-{City,ASN}.mmdb`, which the upstream image downloads at
  **build** time and bakes in (MaxMind buy-in lives in the image build, not at
  runtime). No runtime MaxMind lookup service, no per-login geo API call.
- **Notification webhooks, HIBP password policy, SMS/captcha stages, OAuth
  source token endpoints, SAML/OIDC back-channel logout, remote blueprint
  (OCI) sources, enterprise licence check**: all outbound calls in the source,
  all dormant until an admin configures the feature.
- **WebAuthn MDS** (`mds3.fidoalliance.org`) is fetched only by the manual
  `ak update_webauthn_mds` command in upstream CI, not by a scheduled task.
- **Frontend**: assets are bundled; the only external URLs are click-throughs
  (docs, integrations catalogue, agent installers). The Plex source helper
  (`plex.tv`) only runs for a configured Plex source.

## Open WebUI (`v0.12.3` + YCluster patches)

| # | Destination | What leaves | Trigger | Switch |
|---|---|---|---|---|
| W1 | `https://api.github.com/repos/open-webui/open-webui/releases/latest` | Nothing but the request (1 s timeout, no server-side cache) | `GET /api/version/updates`, which every UI caller gates on `WEBUI_BUILD_CHANNEL === 'main'` **and** `ENABLE_VERSION_UPDATE_CHECK`. Upstream release builds ship channel `main`, so an admin page load hits GitHub; our image is built without `--build-arg BUILD_CHANNEL`, so the channel is `unknown` and the call does not fire today. Any authenticated user can still hit the endpoint directly | `ENABLE_VERSION_UPDATE_CHECK=false` (or `OFFLINE_MODE=true`) |
| W2 | `huggingface.co` (and the Hub's CDN/Xet hosts) | Model repo id + revision check (and a download when the local copy is missing); no chat content | Startup revalidates the embedding model against the Hub (`get_ef` in the app lifespan, `local_files_only=False`) and again whenever the RAG settings are saved (`RAG_EMBEDDING_MODEL_AUTO_UPDATE` defaults to true). Note the image bakes the weights under `/app/backend/data`, which the compose data-volume mount shadows, so the runtime copy really is fetched from the Hub | `OFFLINE_MODE=true` (forces `HF_HUB_OFFLINE=1`) or `RAG_EMBEDDING_MODEL_AUTO_UPDATE=false`, plus a pre-seeded cache outside the shadowed path |
| W3 | `openaipublic.blob.core.windows.net` | Nothing but the request; downloads the BPE file for the configured tokeniser encoding | First use of a tokeniser encoding that is not already cached (RAG chunking, token counting) | pre-seed `TIKTOKEN_CACHE_DIR`; tiktoken has no offline flag |
| W4 | `www.google.com/s2/favicons?sz=32&domain=<host>` | The domains of every citation / web-search result, plus the **user's** IP (browser-side) | Rendering citations or web-search results | no server switch; needs a frontend patch to a local icon or a first-party favicon proxy |
| W5 | `kagi.com/api/v0/search` | The generated search query text | Web search is enabled and the model calls the search tool | `web.search.enable=false` |
| W6 | any **enabled** provider base URL (`/models` + completions), image generation, TTS | Prompts, attached text, generated-image prompts | A cloud OpenAI-compatible connection enabled in settings, or a cloud image/TTS engine selected (disabled connections are skipped) | admin settings only; nothing in the repo pins these. Note upstream's default `OPENAI_API_BASE_URLS` is `https://api.openai.com/v1` (`backend/open_webui/config.py`:336), and the DB copy wins over any env seeding after first boot |
| W7 | `api.openwebui.com` / `openwebui.com` | Whole prompt or chat body | A user clicks "Share to community" (`ENABLE_COMMUNITY_SHARING`, default **true**) | `ENABLE_COMMUNITY_SHARING=false` |
| W8 | `www.gravatar.com` | SHA-256 of the user's email | User clicks "use Gravatar" in Account settings only (`UserProfileImage.svelte` → `/api/utils/gravatar`) | user choice; no auto-loading |

### Present but inactive or client-only

- **Pyodide code interpreter** loads from the app's own `/pyodide/` mount inside
  a `sandbox="allow-scripts"` iframe; extra packages installed with
  `micropip.install()` are fetched **by the user's browser** from PyPI/CDN, not
  by the server.
- **Google Drive picker** (`www.googleapis.com`) only exists if the admin
  enables it; it runs in the browser.
- **Tools/functions installed from a URL or PyPI** are admin actions and can
  make arbitrary egress; the stock install has none.
- **`CUSTOM_NAME` legacy branding lookup** hits `api.openwebui.com` at import
  time, only when that env var is set (it is not).

## Findings, highest value first

1. **authentik phones home with a stable install hash on every start** (A1).
   Default-on, silent, and in the startup path. Disable it: we already track
   upstream releases through the pinned digest and the OSV feed, so A2 buys
   little beyond a UI banner.
2. **The IdP leaks email hashes to Gravatar by default** (A3). The server-side
   HEAD makes it a server egress, not just a browser one, and the default is
   not what a self-hosted IdP implies. Fix by setting the tenant's `avatars` to
   `initials` in the branding blueprint so it survives rebuilds.
3. **Open WebUI sends every cited domain to Google** (W4). Citations render a
   Google favicon URL, so Google learns which third-party sites a conversation
   references, from the user's address.
4. **Open WebUI revalidates against HuggingFace at every start** (W2) and
   pulls tokeniser files from Azure blob storage on first chunking (W3). No
   content leaves, but a chat instance that only talks to a local gateway still
   makes third-party requests, and a blackholed Hub delays chat startup. The
   "baked model" the Dockerfile prepares does not help as shipped: it sits under
   the same directory the data volume mounts over. Getting offline behaviour
   means pre-seeding the volume (or moving `SENTENCE_TRANSFORMERS_HOME` out of
   it) and turning auto-update off.
5. **Community sharing is on by default** (W7) and any cloud provider
   connection or cloud image/TTS engine configured in settings (W6) sends
   prompt content off site. These are admin-UI settings, not repo state, so
   they need a periodic review rather than a code change.
6. **No egress allowlist exists at all**, so every one of the above succeeds
   and nothing would notice a new one after an upgrade. An upgrade that adds a
   call ships silently.

## Verification recipes

```bash
# what a container is actually talking to right now (read-only)
pid=$(docker inspect -f '{{.State.Pid}}' open-webui)
nsenter -t "$pid" -n ss -tnp

# authentik: did the update check run? (events are local evidence)
psql -d authentik -Atc \
  "select action, created from authentik_events_event where action='update_available' order by created desc limit 5"

# authentik: current avatar mode for the tenant
psql -d authentik -Atc "select name, avatars from authentik_tenants_tenant"
```

Re-run the source greps after an upgrade before trusting this table:

```bash
rg -n 'goauthentik\.io/api/event|version\.goauthentik\.io' lifecycle authentik
rg -n 'api\.github\.com/repos/open-webui|huggingface|openaipublic' backend
```

## Status in this repo

- **A1/A2 (authentik phone-home, version poll)** — disabled in
  `config/ansible/app/files/authentik-compose.yaml`
  (`AUTHENTIK_DISABLE_STARTUP_ANALYTICS`, `AUTHENTIK_DISABLE_UPDATE_CHECK`).
  The "new version available" banner is gone; the pinned digest and the OSV
  feed stay the upgrade signal.
- **A3 (Gravatar)** — `authentik-manager` sets the tenant `avatars` to
  `initials` on every start. The field is not exposed on the tenants API
  (only `tenant_uuid`/`schema_name`/`name`/`ready`), and the tenant model is
  excluded from blueprints, so the ORM is the only reproducible place for it.
- **W2/W3 (Hub revalidation, tokeniser fetch)** — the image build moves the
  baked embedding/whisper/tiktoken caches to `/opt/openwebui-cache`, outside
  the path the data volume mounts over, and the compose file points
  `HF_HOME`, `SENTENCE_TRANSFORMERS_HOME`, `TIKTOKEN_CACHE_DIR` and
  `WHISPER_MODEL_DIR` there with `RAG_EMBEDDING_MODEL_AUTO_UPDATE=False` and
  `HF_HUB_OFFLINE=1`.
- **W4 (Google favicons)** — citations and search results render a local
  letter badge (`SourceBadge.svelte`, shipped as a build patch). No
  third-party request, so there is nothing to cache.
- **Still open** — W7 (community sharing is on by default), W6 (whatever cloud
  providers an admin enables in settings), the egress-policy design (still the
  only item that would catch a new call after an upgrade), and real site icons:
  [`todo/security/favicon-proxy.md`](../../todo/security/favicon-proxy.md) covers
  a first-party cached fetcher to replace the letter badge.

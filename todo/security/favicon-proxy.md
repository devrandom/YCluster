# Serve real site icons without a third-party favicon service

Open WebUI rendered every citation and web-search result with
`https://www.google.com/s2/favicons?sz=32&domain=<host>`, which handed Google
the domains a conversation touched plus the reader's IP. That URL is gone: the
frontend now ships a local letter badge
(`app/files/open-webui-source-badge.patch`, applied by
`app/build-open-webui.yml`), so no third-party request is made — but the
site's real icon is lost too.

## Goal

Keep real icons with no third-party request, from a small first-party
service behind the chat vhost:

- `GET /favicon/<host>` on the chat vhost → service → fetch
  `https://<host>/favicon.ico`, falling back to the `<link rel="icon">` in the
  page when the root path 404s.
- Serve the client from our own host only, so the domains a reader sees are
  not disclosed to anyone else.
- Cache per host on disk with a TTL (30 days is plenty; icons seldom change),
  plus a short negative cache for 404s. A page with N citations then costs N
  fetches per TTL, not N per render.

## Security requirements

The upstream host comes from retrieved pages and model output, so the fetcher
is an SSRF surface. `proxy_pass` in nginx is not enough:

- Resolve the name, then reject loopback, private, link-local, CGNAT, ULA and
  cloud-metadata addresses; re-validate after every redirect and cap the
  redirect chain.
- `http`/`https` only, scheme default ports only, response capped (e.g.
  64 KiB) with a short connect/read timeout.
- Return only `image/*` with a fixed content type; never reflect upstream
  headers back to the browser.
- Bound the cache by entry count and bytes — the endpoint is effectively
  unauthenticated, so a hostile page could otherwise fill the disk.

## Wiring

- Service: same shape as `local-ai-proxy` (self-built source pin, install
  playbook, systemd unit on the storage leader) plus an nginx route.
- Frontend: extend `SourceBadge.svelte` (from the badge patch) to try the
  first-party icon and fall back to the letter on error.
- Keep a switch so a deployment without the service keeps the badge.

## Acceptance

- A chat page with citations produces zero third-party requests (browser
  devtools, plus `nsenter -t <pid> -n ss -tnp` on the server).
- Rejected upstreams: `127.0.0.1`, `169.254.169.254`, a private range, a
  public name resolving to a private address, and a redirect to a private
  address.
- Cache size, hit rate and fetch errors are exported on `/metrics`.

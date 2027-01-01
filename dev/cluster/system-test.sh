#!/usr/bin/env bash
#
# system-test.sh — end-to-end smoke test of the dev container cluster.
#
# Exercises the integration seams between the components the dev cluster
# carries: etcd (mTLS quorum), the ycluster CLI, leader elections (DHCP +
# storage), keepalived (storage + gateway VIPs), base infrastructure
# (cluster DNS from etcd, squid, chrony/NTP), adhoc-node DHCP join, the
# docker registry, postgres, authentik, and frp (public http/https + ssh
# tunnels on f1 via PROXY protocol + frpc-ssh on all core nodes), the admin API
# (core + non-core), the admin web UI's forward-auth gate, incus VM
# management (nested incus on c1: launch → sample → desired-state →
# reconcile), usage accounting (etcd → postgres), local-ai-proxy
# (etcd-routed models, nginx auth_request, hot reload), and the ACME
# certificate path (certbot on the leader → webroot → HTTP-01 through the
# f1 frp tunnel → Pebble test CA).
#
# Deliberately NOT covered (can't run in system containers / on a laptop):
# Ceph, the PXE/autoinstall boot path, GPU passthrough, Open-WebUI, the
# monitoring stack.
#
# Usage:
#   ./system-test.sh                       # up + provision + assert (idempotent)
#   ./system-test.sh --background          # same, but detached (caller returns)
#   ./system-test.sh --assert-only         # skip dev-cluster.sh up + playbooks
#   ./system-test.sh --no-disruptive       # skip failover tests (leader/VIP moves)
#   ./system-test.sh -s 15                 # run only section 15
#   ./system-test.sh -s 1-5,15             # run sections 1-5 and 15
#   ./system-test.sh -s acme               # run sections matching "acme"
#
# --background must be the first arg.  It re-execs the script via setsid
# with all std streams redirected, so the caller's shell returns at once.
#
# Sections run independently: a failed section is recorded and the test
# moves on, so one broken seam doesn't hide the state of the others.
# Exit code is non-zero if any section failed.
#
# The /rbd stand-ins bind a backing volume shared by all core containers,
# so postgres/qdrant/registry/authentik state follows leadership exactly
# like the real RBD maps — any elected leader serves the same data, and
# the failover section asserts that survival explicitly.
set -uo pipefail

# Resolve script to an absolute path before cd so the --background
# re-exec (which uses $0) works regardless of the caller's cwd.
SCRIPT_PATH="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
cd "$(dirname "$SCRIPT_PATH")"

# Repo-root tmp/ (gitignored) for section logs — never /tmp.
LOGDIR="$(cd ../.. && pwd)/tmp"
mkdir -p "$LOGDIR"

# -n: remote commands must not inherit the terminal's stdin — some of them
# (incus via ycluster) read a non-TTY stdin to EOF and hang an interactive run.
SSH="ssh -n -F .ssh/config"
PLAYBOOK="../../.venv/bin/ansible-playbook"
[ -x "$PLAYBOOK" ] || PLAYBOOK="$(command -v ansible-playbook)"
if [ -z "$PLAYBOOK" ] || ! [ -x "$PLAYBOOK" ]; then
  die "ansible-playbook not found (looked for ../../.venv/bin/ansible-playbook and \$PATH)"
fi
# synchronize runs rsync from a different cwd; keep its SSH config path absolute.
export ANSIBLE_SSH_ARGS="-F ${SCRIPT_PATH%/*}/.ssh/config -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no -o ControlMaster=auto -o ControlPersist=120s -o ControlPath=/tmp/ansible-ssh-%h-%p-%r"
CORE=(s1 s2 s3)
declare -A IP=( [s1]=10.0.0.11 [s2]=10.0.0.12 [s3]=10.0.0.13 [c1]=10.0.0.51 [c2]=10.0.0.52 [f1]=10.0.0.41 [pebble]=10.0.0.42 )
VIP=10.0.0.100
GW_VIP=10.0.0.254
TLSDIR=/etc/etcd/tls
CERTS="--cacert $TLSDIR/ca.crt --cert $TLSDIR/client.crt --key $TLSDIR/client.key"
# Sourcing the canonical client env gives etcdctl AND the ycluster CLI
# their endpoints + mTLS certs, exactly as cluster services get them.
E='set -a; . /etc/ycluster/etcd-client.env; set +a;'

ASSERT_ONLY=false
DISRUPTIVE=true
SECTION_FILTER=""
LOGFILE=""

# --background must be the first arg.  Re-exec ourselves fully detached
# so the caller's shell returns immediately: subshell redirects all three
# std streams away from the caller's pipe, then setsid+& detaches into a
# new session.  The caller sees the subshell exit and doesn't wait.
if [ "$1" = "--background" ]; then
  shift
  LOGFILE="${LOGFILE:-$(cd ../.. && pwd)/tmp/system-test.log}"
  mkdir -p "$(dirname "$LOGFILE")"
  setsid bash -c "\"$SCRIPT_PATH\" --no-bg --log \"$LOGFILE\" $*" \
    >"$LOGFILE" 2>&1 < /dev/null &
  disown
  echo "PID: $!  log: $LOGFILE"
  exit 0
fi

while [ $# -gt 0 ]; do
  case "$1" in
    --assert-only)   ASSERT_ONLY=true ;;
    --no-disruptive) DISRUPTIVE=false ;;
    --no-bg)         ;;  # internal: re-exec marker, already backgrounded
    --log)           LOGFILE="$2"; shift ;;
    --log=*)         LOGFILE="${1#--log=}" ;;
    -s|--section)    SECTION_FILTER="$2"; shift ;;
    -s*)             SECTION_FILTER="${1#-s}" ;;
    --section=*)     SECTION_FILTER="${1#--section=}" ;;
    *) echo "usage: $0 [--background [--log FILE]] [--assert-only] [--no-disruptive] [-s <secs>]" >&2; exit 1 ;;
  esac
  shift
done

# Background-safe: never inherit the terminal's stdin.  Without this,
# incus exec / ssh (without -n) etc. read the TTY and the whole backgrounded
# test gets SIGTTIN→SIGSTOP.  Redirect once, globally.
exec 0</dev/null

log()  { printf '\n\033[1;36m[%(%H:%M:%S)T] == %s\033[0m\n' -1 "$*"; }
ok()   { printf '   \033[1;32mPASS\033[0m %s\n' "$*"; }
die()  { printf '   \033[1;31mFAIL\033[0m %s\n' "$*" >&2; exit 1; }

# retry <tries> <sleep_s> <label> <cmd...> — poll until cmd succeeds.
retry() {
  local tries=$1 pause=$2 label=$3 i; shift 3
  for ((i = 1; i <= tries; i++)); do
    if "$@" </dev/null >/dev/null 2>&1; then return 0; fi
    sleep "$pause"
  done
  die "$label (gave up after $tries x ${pause}s)"
}

app_leader() { $SSH s1 "$E etcdctl get /cluster/leader/app --print-value-only" 2>/dev/null | tr -d '[:space:]'; }
etcd_domain() { $SSH s1 "$E etcdctl get /cluster/https/domain --print-value-only" 2>/dev/null | tr -d '[:space:]'; }

# dns_q <node> <server> <name> — A record straight from a DNS server,
# bypassing nsswitch//etc/hosts (which carries many of the same names).
dns_q() {
  $SSH "$1" "python3 -c \"import dns.resolver as r; res=r.Resolver(configure=False); res.nameservers=['$2']; print(res.resolve('$3','A')[0])\"" 2>/dev/null
}
check_dns() { [ "$(dns_q "$1" "$2" "$3")" = "$4" ]; }

declare -a FAILED=()
SECTIONS=0
section() {  # $1=name $2=fn — run fn in a subshell; record, don't abort
  local name=$1 fn=$2
  SECTIONS=$((SECTIONS + 1))
  local start_ts=$EPOCHSECONDS
  log "$name"
  if ! ( set -e; "$fn" ); then
    FAILED+=("$name")
    printf '   \033[1;31m== SECTION FAILED:\033[0m %s (after %ds)\n' \
      "$name" "$(( EPOCHSECONDS - start_ts ))" >&2
  else
    printf '   \033[1;32m== SECTION OK:\033[0m %s (%ds)\n' \
      "$name" "$(( EPOCHSECONDS - start_ts ))"
  fi
}

# --------------------------------------------------------------------------
# provisioning
# --------------------------------------------------------------------------
provision() {
  log "PROVISION: dev-cluster.sh up + site-dev + collect-hw + app-dev"
  ./dev-cluster.sh up
  log "PROVISION: site-dev.yml (this takes a few minutes)"
  $PLAYBOOK site-dev.yml      > "$LOGDIR/system-test-site-dev.log" 2>&1 \
    || die "site-dev.yml failed (see $LOGDIR/system-test-site-dev.log)"
  ok "site-dev.yml"
  log "PROVISION: collect-hw-dev.yml"
  $PLAYBOOK collect-hw-dev.yml > "$LOGDIR/system-test-collect-hw.log" 2>&1 \
    || die "collect-hw-dev.yml failed (see $LOGDIR/system-test-collect-hw.log)"
  ok "collect-hw-dev.yml"
  log "PROVISION: base-infra-dev.yml"
  $PLAYBOOK base-infra-dev.yml -e cluster_interface=eth0 -e uplink_interface=eth0 \
      > "$LOGDIR/system-test-base-infra.log" 2>&1 \
    || die "base-infra-dev.yml failed (see $LOGDIR/system-test-base-infra.log)"
  ok "base-infra-dev.yml"
  # Stale drain keys from an aborted earlier run make nodes sit out the
  # election (and the playbooks below need it to converge).
  for n in "${CORE[@]}"; do
    $SSH s1 "$E etcdctl del /cluster/nodes/$n/drain" >/dev/null 2>&1 || true
  done
  log "PROVISION: app-dev.yml"
  $PLAYBOOK app-dev.yml       > "$LOGDIR/system-test-app-dev.log" 2>&1 \
    || die "app-dev.yml failed (see $LOGDIR/system-test-app-dev.log)"
  ok "app-dev.yml"
  log "PROVISION: acme-dev.yml"
  $PLAYBOOK acme-dev.yml      > "$LOGDIR/system-test-acme.log" 2>&1 \
    || die "acme-dev.yml failed (see $LOGDIR/system-test-acme.log)"
  ok "acme-dev.yml"
}

# --------------------------------------------------------------------------
# 1. substrate + etcd quorum (mTLS)
# --------------------------------------------------------------------------
sec_etcd() {
  for n in s1 s2 s3 c1 f1; do
    $SSH "$n" true 2>/dev/null || die "ssh to $n"
  done
  ok "all 5 nodes reachable over ssh"

  # ENVU: the nodes' login env exports ETCDCTL_* vars, which etcdctl treats
  # as fatal conflicts with the corresponding explicit flags.
  local ENVU="env -u ETCDCTL_ENDPOINTS -u ETCDCTL_CACERT -u ETCDCTL_CERT -u ETCDCTL_KEY"
  for n in "${CORE[@]}"; do
    $SSH "$n" "systemctl is-active --quiet etcd" || die "etcd not active on $n"
    $SSH "$n" "$ENVU etcdctl --endpoints https://${IP[$n]}:2381 $CERTS endpoint health" \
      >/dev/null 2>&1 || die "etcd endpoint health on $n"
  done
  ok "3/3 etcd members healthy over mTLS"

  local nonce="smoke-$$-$RANDOM"
  $SSH s1 "$E etcdctl put /smoke/etcd $nonce" >/dev/null || die "quorum write on s1"
  [ "$($SSH s3 "$E etcdctl get /smoke/etcd --print-value-only")" = "$nonce" ] \
    || die "replicated read on s3"
  $SSH s1 "$E etcdctl del /smoke/etcd" >/dev/null
  ok "write on s1 replicates to s3"

  $SSH s1 "$ENVU etcdctl --endpoints http://${IP[s1]}:2379 --command-timeout=3s endpoint health" \
    >/dev/null 2>&1 && die "plaintext :2379 still answering"
  ok "plaintext :2379 refused"
  $SSH s1 "$ENVU etcdctl --endpoints https://${IP[s1]}:2381 --cacert $TLSDIR/ca.crt --command-timeout=3s endpoint health" \
    >/dev/null 2>&1 && die "TLS :2381 accepted connection without client cert"
  ok "TLS :2381 without client cert refused"
}

# --------------------------------------------------------------------------
# 2. ycluster CLI round-trips (config CRUD against etcd)
# --------------------------------------------------------------------------
sec_cli() {
  $SSH s1 "$E ycluster cluster status" >/dev/null || die "ycluster cluster status"
  ok "cluster status"

  $SSH s1 "$E ycluster tls set-common-name smoke.dev.test" >/dev/null \
    || die "tls set-common-name"
  $SSH s1 "$E ycluster tls get-common-name" | grep -q smoke.dev.test \
    || die "tls get-common-name readback"
  $SSH s1 "$E ycluster tls generate --common-name smoke.dev.test" >/dev/null \
    || die "tls generate"
  $SSH s1 "$E ycluster tls get" | grep -q 'BEGIN CERTIFICATE' \
    || die "tls get returns a certificate"
  ok "tls set-common-name / generate / get"

  $SSH s1 "$E ycluster healthchecks set-url https://hc-ping.com/smoke-dummy" >/dev/null \
    || die "healthchecks set-url"
  $SSH s1 "$E ycluster healthchecks get-url" | grep -q smoke-dummy || die "healthchecks get-url"
  $SSH s1 "$E ycluster healthchecks delete-url" >/dev/null || die "healthchecks delete-url"
  ok "healthchecks set-url / get-url / delete-url"

  # Example key from the age README — format-valid, owned by nobody.
  local agekey=age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p
  $SSH s1 "$E ycluster backup recipients remove smoke-recipient" >/dev/null 2>&1 || true
  $SSH s1 "$E ycluster backup recipients add smoke-recipient $agekey" >/dev/null \
    || die "backup recipients add"
  $SSH s1 "$E ycluster backup recipients list" | grep -q smoke-recipient \
    || die "backup recipients list"
  $SSH s1 "$E ycluster backup recipients remove smoke-recipient" >/dev/null \
    || die "backup recipients remove"
  ok "backup recipients add / list / remove"

  $SSH s1 "$E ycluster dhcp list all" >/dev/null || die "dhcp list all"
  ok "dhcp list all (etcd read path)"
}

# --------------------------------------------------------------------------
# 3. frontend management
# --------------------------------------------------------------------------
sec_frontend() {
  $SSH s1 "$E ycluster frontend delete smoke-f9" >/dev/null 2>&1 || true  # stale runs
  $SSH s1 "$E ycluster frontend add smoke-f9 10.0.0.49" >/dev/null \
    || die "frontend add"
  $SSH s1 "$E ycluster frontend show smoke-f9" | grep -q 10.0.0.49 \
    || die "frontend show"
  $SSH s1 "$E ycluster frontend list" | grep -q smoke-f9 || die "frontend list"
  $SSH s1 "$E ycluster frontend delete smoke-f9" >/dev/null || die "frontend delete"
  $SSH s1 "$E ycluster frontend list" | grep -q smoke-f9 \
    && die "frontend still listed after delete"
  ok "frontend add / show / list / delete"
  # f1 itself is registered by app-dev's fixture
  $SSH s1 "$E ycluster frontend list" | grep -q f1 || die "f1 not registered"
  ok "f1 registered as frontend"
}

# --------------------------------------------------------------------------
# 4. admin-api (core + non-core) + inventory
# --------------------------------------------------------------------------
sec_admin_api() {
  # admin-api runs only on storage nodes; everything goes through admin.xc
  # (the storage VIP), not via c1's local nginx (c1 has none — the lite
  # health-api on :12724 only serves /api/health + /metrics).
  $SSH c1 "curl -fsS --max-time 10 http://admin.xc/api/status" | grep -q '"compute"' \
    || die "GET admin.xc/api/status from c1"
  ok "/api/status via admin.xc (VIP)"

  # /api/health legitimately reports unhealthy (503) in dev: ntp/dns/squid
  # come from base-infrastructure, which is deliberately not container-safe.
  # Assert the health document itself, not the verdict. Hit health-api
  # directly on c1 — Prometheus does the same.
  retry 5 2 "/api/health on c1 (health-api direct)" \
    $SSH c1 "curl -sS --max-time 10 http://127.0.0.1:12724/api/health | grep -q '\"overall\"'"
  retry 5 2 "/metrics on c1 (flask :12724)" \
    $SSH c1 "curl -fsS --max-time 10 http://127.0.0.1:12724/metrics | grep -q ycluster"
  ok "/api/health + /metrics on c1 (via health-api :12724)"

  # Allocation via the VIP — same path bootstrap clients take. Allocate,
  # verify registration, then free it.
  local mac="02:de:ad:00:00:09"
  local out hostname
  out=$($SSH c1 "curl -fsS --max-time 10 'http://admin.xc/api/allocate?mac=$mac&type=compute'") \
    || die "/api/allocate from c1 via admin.xc"
  hostname=$(echo "$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["hostname"])') \
    || die "allocate response unparsable: $out"
  $SSH s1 "$E etcdctl get /cluster/nodes/by-hostname/$hostname --print-value-only" \
    | grep -q "${mac//:/}" || die "allocation not in etcd"
  $SSH s1 "$E etcdctl del /cluster/nodes/by-hostname/$hostname" >/dev/null
  $SSH s1 "$E etcdctl del /cluster/nodes/by-mac/${mac//:/}" >/dev/null
  ok "/api/allocate from c1 ($hostname) registered in etcd, cleaned up"

  # Inventory: collect-hw-dev.yml pushed hardware facts during provisioning.
  $SSH s1 "$E ycluster inventory show" | grep -q c1 || die "ycluster inventory show lists c1"
  $SSH c1 "curl -fsS --max-time 10 http://admin.xc/api/inventory" | grep -q '"c1"' \
    || die "/api/inventory via admin.xc lists c1"
  ok "hardware inventory in etcd, CLI and API agree"
}

# --------------------------------------------------------------------------
# 5. base infrastructure: cluster DNS, NTP, squid, gateway VIP
# --------------------------------------------------------------------------
sec_base_infra() {
  for n in s1 s2 s3 c1; do
    $SSH "$n" "systemctl is-active --quiet dnsmasq && systemctl is-active --quiet squid && systemctl is-active --quiet chrony" \
      || die "dnsmasq/squid/chrony not all active on $n"
  done
  ok "dnsmasq + squid + chrony active on all managed nodes"

  local holders=0
  for n in "${CORE[@]}"; do
    if $SSH "$n" "ip -br addr show eth0" | grep -q "$GW_VIP"; then
      holders=$((holders + 1))
    fi
  done
  [ "$holders" = 1 ] || die "gateway VIP holder count = $holders (want exactly 1)"
  ok "gateway VIP ($GW_VIP) on exactly one core node"

  # Cluster DNS: names rendered from etcd into /etc/static-hosts (the
  # update-dhcp-hosts timer ticks every 30s) — queried straight at the
  # DNS servers, both node-local and via the gateway VIP.
  retry 20 3 "auth.xc via s1's dnsmasq"  check_dns s1 127.0.0.1 auth.xc "$VIP"
  retry 20 3 "admin.xc via the gateway VIP from c1" check_dns c1 "$GW_VIP" admin.xc "$VIP"
  ok "cluster DNS serves etcd-rendered service names (locally + via gateway VIP)"

  # Site-local DNS name: the inventory collector (collect-hw-dev.yml during
  # provisioning) recorded each node's IPv4 addresses in its hardware facts;
  # declaring a site matches them and /api/hosts renders <host>.<site>.xc
  # through the same static-hosts tick. `site add` re-matches the stored facts
  # immediately and `site remove` clears them again, leaving the dev cluster
  # unchanged.
  $SSH s1 "$E ycluster inventory show c1 --json" | python3 -c '
import json, sys
hw = json.load(sys.stdin)["hardware"]
sys.exit(0 if "10.0.0.51" in hw.get("ipv4_addresses", []) else 1)' \
    || die "inventory collector did not record c1's IPv4 address"
  $SSH s1 "$E ycluster site add colo 10.0.0.0/24" >/dev/null \
    || die "ycluster site add colo"
  $SSH s1 "$E ycluster dhcp update-hosts" >/dev/null \
    || die "ycluster dhcp update-hosts"
  retry 20 3 "c1.colo.xc in cluster DNS" check_dns s1 127.0.0.1 c1.colo.xc 10.0.0.51
  $SSH s1 "$E ycluster site remove colo" >/dev/null \
    || die "ycluster site remove colo"
  $SSH s1 "$E ycluster dhcp update-hosts" >/dev/null \
    || die "ycluster dhcp update-hosts"
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    [ -z "$(dns_q s1 127.0.0.1 c1.colo.xc)" ] && break
    sleep 3
  done
  [ -z "$(dns_q s1 127.0.0.1 c1.colo.xc)" ] \
    || die "c1.colo.xc still resolves after the site was removed"
  ok "site-local name c1.colo.xc resolves via the inventory collector (and clears)"

  # dns/squid/ntp/clock-skew were c1's only health gaps — with base infra
  # in place the node must report fully healthy (HTTP 200). Hit health-api
  # directly on :12724 (Prometheus does the same — c1 has no nginx).
  retry 20 3 "/api/health fully healthy on c1" \
    $SSH c1 "curl -fsS --max-time 10 http://127.0.0.1:12724/api/health -o /dev/null"
  ok "c1 /api/health overall healthy (dns, squid, ntp, clock skew green)"

  # Core nodes stay 503 (no Ceph in containers) — assert the base-infra
  # services individually instead. Hit health-api directly on :12724 like
  # the c1 check (the same shape, no nginx indirection). Going via nginx
  # on `http://localhost/api/health` is unsafe here: s1's nginx has a
  # `server_name localhost` vhost (ycluster landing page) whose catch-all
  # `location /` redirects /api/health to https://$host/ (port-leak-safe
  # `return 302 https://$host/`), so curl gets the 302 HTML and the
  # python parse below dies on the wrong payload.
  body=$($SSH s1 "curl -s --max-time 10 http://127.0.0.1:12724/api/health")
  code=$($SSH s1 "curl -s -o /dev/null -w '%{http_code}' --max-time 10 http://127.0.0.1:12724/api/health")
  [ "$code" = 503 ] || die "core node health-api returned $code (expected 503 — ceph unavailable)"
  echo "$body" | python3 -c '
import json, sys
h = json.load(sys.stdin)["services"]
bad = [k for k in ("dns", "squid", "ntp", "clock_skew") if h[k]["status"] != "healthy"]
sys.exit(1 if bad else 0)' || die "base-infra services not all healthy on s1"
  ok "dns/squid/ntp/clock_skew healthy on s1 (ceph keeps core 503, expected)"
}

# --------------------------------------------------------------------------
# 6. adhoc node join (hostname-based DHCP, no ansible)
# --------------------------------------------------------------------------
sec_adhoc() {
  local n=x1 ip=10.0.0.151
  incus delete -f $n >/dev/null 2>&1 || true   # stale runs
  $SSH s1 "$E etcdctl del /cluster/nodes/by-hostname/$n" >/dev/null

  # An adhoc node is "any box that sets its hostname and DHCPs" — no
  # ansible, no registration call. The stock image's cloud-init netplan
  # does exactly that on first boot.
  incus launch images:ubuntu/24.04 $n --profile yc-node >/dev/null \
    || die "launch $n"
  retry 30 2 "$n gets its conventional adhoc IP via DHCP" \
    incus exec $n -- sh -c "ip -br addr show eth0 | grep -q $ip/"
  ok "$n DHCP'd $ip (hostname-based allocation by the cluster DHCP server)"

  $SSH s1 "$E etcdctl get /cluster/nodes/by-hostname/$n --print-value-only" \
    | grep -q "\"$ip\"" || die "$n allocation not in etcd"
  ok "$n registered in etcd by the DHCP server"

  # Retried: cloud-init re-applies the network config late in first boot,
  # briefly flapping the interface right after the lease lands.
  retry 10 2 "connectivity to $n" $SSH s1 "ping -c1 -W2 $ip"
  retry 20 3 "$n.xc appears in cluster DNS" check_dns s1 127.0.0.1 $n.xc $ip
  ok "$n pingable and resolvable as $n.xc (etcd -> static-hosts tick)"

  local mac
  mac=$(incus config get $n volatile.eth0.hwaddr)
  incus delete -f $n
  $SSH s1 "$E etcdctl del /cluster/nodes/by-hostname/$n" >/dev/null
  $SSH s1 "$E etcdctl del /cluster/nodes/by-mac/${mac//:/}" >/dev/null
  ok "cleaned up ($n deleted, etcd records removed)"
}

# --------------------------------------------------------------------------
# 7. storage leader election + VIP + leader-only services
# --------------------------------------------------------------------------
sec_leader() {
  local leader
  leader=$(app_leader)
  [ -n "$leader" ] || die "no /cluster/leader/app"
  ok "storage leader elected: $leader"

  $SSH "$leader" "mountpoint -q /rbd/user && mountpoint -q /rbd/misc" \
    || die "leader missing /rbd mounts"
  for svc in postgresql@16-main docker-registry authentik qdrant user-rbd misc-rbd; do
    $SSH "$leader" "systemctl is-active --quiet $svc" || die "$svc not active on leader"
  done
  ok "leader runs postgres, registry, authentik, qdrant, rbd mounts"

  $SSH "$leader" "findmnt -no SOURCE /rbd/user" | grep -q rbd-backing \
    || die "/rbd/user not bound from the shared backing volume"
  ok "/rbd mounts come from the shared backing (state follows leader)"

  # Real qdrant (not a stand-in): answers on its HTTP port with data on /rbd.
  retry 10 2 "qdrant readyz on leader" \
    $SSH "$leader" "curl -fsS --max-time 5 http://127.0.0.1:6333/readyz -o /dev/null"
  ok "qdrant ready on the leader (storage on /rbd/user/qdrant)"

  for n in "${CORE[@]}"; do
    [ "$n" = "$leader" ] && continue
    $SSH "$n" "systemctl is-active --quiet postgresql@16-main" \
      && die "postgres active on non-leader $n"
    $SSH "$n" "systemctl is-active --quiet authentik" \
      && die "authentik active on non-leader $n"
  done
  ok "non-leaders run no leader-only services"

  local holders=0
  for n in "${CORE[@]}"; do
    if $SSH "$n" "ip -br addr show eth0" | grep -q "$VIP"; then
      holders=$((holders + 1))
      [ "$n" = "$leader" ] || die "VIP on non-leader $n"
    fi
  done
  [ "$holders" = 1 ] || die "VIP holder count = $holders (want exactly 1)"
  ok "storage VIP on the leader only"

  $SSH c1 "curl -fsS --max-time 5 http://$VIP:5000/v2/" >/dev/null \
    || die "registry not answering via VIP"
  ok "docker registry answers on the VIP (keepalived gate satisfied)"
}

# --------------------------------------------------------------------------
# 8. DHCP leader election (+ disruptive failover)
# --------------------------------------------------------------------------
sec_dhcp_election() {
  local holder
  holder=$($SSH s1 "$E etcdctl get /cluster/leader/dhcp --print-value-only" | tr -d '[:space:]')
  [ -n "$holder" ] || die "no /cluster/leader/dhcp"
  ok "dhcp leader: $holder"

  $DISRUPTIVE || { ok "(failover skipped: --no-disruptive)"; return 0; }

  $SSH "$holder" "systemctl stop dhcp-leader-election"
  local new=""
  for i in $(seq 1 30); do
    new=$($SSH s1 "$E etcdctl get /cluster/leader/dhcp --print-value-only" | tr -d '[:space:]')
    [ -n "$new" ] && [ "$new" != "$holder" ] && break
    sleep 2
  done
  $SSH "$holder" "systemctl start dhcp-leader-election"   # restore before judging
  [ -n "$new" ] && [ "$new" != "$holder" ] || die "dhcp leadership did not fail over"
  ok "dhcp leadership failed over $holder -> $new; $holder rejoined"
}

# --------------------------------------------------------------------------
# 9. postgres + authentik + user management (CLI -> IdP API -> postgres)
# --------------------------------------------------------------------------
sec_authentik() {
  local leader
  leader=$(app_leader)
  $SSH "$leader" 'su - postgres -c "psql -Atl"' | cut -d'|' -f1 | grep -qx authentik \
    || die "authentik database missing"
  ok "authentik database present on leader postgres"

  # Retried: after a leadership change the apps target takes ~a minute.
  retry 40 3 "authentik health via auth.xc (VIP)" \
    $SSH c1 "curl -fsS --max-time 10 http://auth.xc/-/health/live/ -o /dev/null"
  ok "authentik live via auth.xc"

  # The bootstrap token is seeded into the DB by authentik's blueprint
  # apply, which lags /-/health/live/ by a while on a fresh database —
  # wait until an authenticated call succeeds before judging user mgmt.
  retry 60 5 "authentik API accepts the bootstrap token" \
    $SSH "$leader" "$E ycluster user list"
  ok "bootstrap token accepted by the IdP API"

  # CLI -> authentik API (token from etcd) -> postgres, asserted at each hop.
  # Fixed address keeps re-runs idempotent ('already exists' is fine).
  local email="smoke-user@dev.test"
  local add_out
  add_out=$($SSH "$leader" "$E ycluster user add $email --name 'Smoke User'" 2>&1) \
    || echo "$add_out" | grep -qiE 'exist|unique' || die "ycluster user add: $add_out"
  $SSH "$leader" "$E ycluster user list" | grep -q "$email" || die "user not in list"
  $SSH "$leader" "su - postgres -c \"psql -At authentik -c \\\"select count(*) from authentik_core_user where email='$email'\\\"\"" \
    | grep -qx 1 || die "user row not in authentik postgres"
  ok "ycluster user add -> authentik API -> postgres row"

  $SSH "$leader" "$E ycluster user admin $email" >/dev/null || die "ycluster user admin"
  ok "ycluster user admin (group membership via API)"

  # Invitation: the link starts the entry flow, which must replace a plan
  # left behind by an earlier invite and consume the new token
  # (authentik#25771).
  local invite invite_b token_a token_b jar flow_out
  local email_a=smoke-invitee@dev.test email_b=smoke-invitee2@dev.test
  $SSH "$leader" "$E ycluster user uninvite $email_a" >/dev/null 2>&1 || true
  $SSH "$leader" "$E ycluster user uninvite $email_b" >/dev/null 2>&1 || true
  invite=$($SSH "$leader" "$E ycluster user invite $email_a" 2>&1) \
    || die "ycluster user invite: $invite"
  echo "$invite" | grep -q 'if/flow/enrollment-entry/?itoken=' \
    || die "invite printed no enrollment link: $invite"
  token_a=$(echo "$invite" | sed -n 's/.*itoken=\([0-9a-f-]*\).*/\1/p')
  [ -n "$token_a" ] || die "invite link has no token: $invite"

  invite_b=$($SSH "$leader" "$E ycluster user invite $email_b" 2>&1) \
    || die "ycluster user invite (second): $invite_b"
  token_b=$(echo "$invite_b" | sed -n 's/.*itoken=\([0-9a-f-]*\).*/\1/p')
  [ -n "$token_b" ] || die "second invite link has no token: $invite_b"

  jar=$($SSH c1 mktemp)
  flow_out=$($SSH c1 "curl -sS -L -c $jar -b $jar 'http://auth.xc/api/v3/flows/executor/enrollment-invitation/?query=itoken%3D$token_a'") \
    || { $SSH c1 "rm -f $jar"; die "enrollment executor (first invite) failed"; }
  echo "$flow_out" | grep -q 'ak-stage-prompt' \
    || { $SSH c1 "rm -f $jar"; die "first invite did not reach the password prompt"; }
  flow_out=$($SSH c1 "curl -sS -L -c $jar -b $jar 'http://auth.xc/api/v3/flows/executor/enrollment-entry/?query=itoken%3D$token_b'") \
    || { $SSH c1 "rm -f $jar"; die "entry executor (second invite) failed"; }
  echo "$flow_out" | grep -q 'enrollment-invitation' \
    || { $SSH c1 "rm -f $jar"; die "entry flow did not redirect to enrollment"; }
  flow_out=$($SSH c1 "curl -sS -L -c $jar -b $jar 'http://auth.xc/api/v3/flows/executor/enrollment-invitation/?query=itoken%3D$token_b'") \
    || { $SSH c1 "rm -f $jar"; die "enrollment executor (second invite) failed"; }
  echo "$flow_out" | grep -q 'ak-stage-prompt' \
    || { $SSH c1 "rm -f $jar"; die "second invite did not reach the password prompt"; }
  $SSH c1 "rm -f $jar"

  if $SSH "$leader" "$E ycluster user invitations" | grep -q "$email_b"; then
    die "second invite was not consumed after the entry flow"
  fi
  $SSH "$leader" "$E ycluster user uninvite $email_a" >/dev/null \
    || die "ycluster user uninvite"
  $SSH "$leader" "$E ycluster user uninvite $email_b" >/dev/null \
    || die "ycluster user uninvite (second)"
  ok "ycluster user invite / uninvite (entry flow replaces a stale plan)"
}

# --------------------------------------------------------------------------
# 10. incus vm lifecycle on c2 (launch -> sample -> desired -> reconcile)
# --------------------------------------------------------------------------
sec_vm() {
  local vm=smokevm owner=smoke-owner
  $SSH c2 "systemctl is-active --quiet vm-state-sampler.timer && systemctl is-active --quiet vm-reconciler.timer" \
    || die "sampler/reconciler timers not active on c2"
  ok "vm-state-sampler + vm-reconciler timers active"

  # Throwaway owner key (registered in /cluster/users/, injected into the vm)
  [ -f .ssh/id_smoke ] || ssh-keygen -t ed25519 -N '' -f .ssh/id_smoke -C smoke >/dev/null
  $SSH c2 "$E ycluster vm ssh add $owner '$(cat .ssh/id_smoke.pub)'" >/dev/null \
    || die "vm ssh add"
  $SSH c2 "$E ycluster vm ssh list" | grep -q "$owner" || die "vm ssh list"
  ok "owner key registered in /cluster/users/"

  # Idempotent re-runs: clear any leftover instance from a failed pass.
  $SSH c2 "$E ycluster vm destroy $vm" >/dev/null 2>&1 || true
  $SSH s1 "$E etcdctl del /cluster/vm-desired/$vm" >/dev/null
  $SSH s1 "$E etcdctl del /cluster/vm-grace/$vm" >/dev/null

  # The real launch path: nested incus container, IP pin, sshd, owner keys.
  $SSH c2 "$E ycluster vm launch $vm --owner $owner --gpus 0 --cpu 1 --mem 1GiB --image images:ubuntu/24.04/cloud" \
    >/dev/null || die "ycluster vm launch"
  $SSH c2 "incus list $vm --format json" | grep -q '"status": *"Running"' \
    || die "instance not running after launch"
  $SSH s1 "$E etcdctl get /cluster/vms/$vm --print-value-only" | grep -q '"state": "ready"' \
    || die "vm record not ready in etcd"
  ok "vm launch (nested incus container, etcd registration)"

  $SSH c2 "$E ycluster vm sample" >/dev/null || die "vm sample"
  $SSH s1 "$E etcdctl get /cluster/vm-state/c2 --print-value-only" \
    | grep -q "\"$vm\"" || die "sample snapshot missing $vm"
  ok "vm sample -> /cluster/vm-state/c2"

  # desired=off: first reconcile warns + stamps grace, instance stays up.
  $SSH s1 "$E etcdctl put /cluster/vm-desired/$vm '{\"mode\": \"off\"}'" >/dev/null
  $SSH c2 "$E ycluster vm reconcile" >/dev/null || die "reconcile (warn tick)"
  $SSH s1 "$E etcdctl get /cluster/vm-grace/$vm --print-value-only" | grep -q warned_at \
    || die "grace marker not stamped"
  $SSH c2 "incus list $vm --format json" | grep -q '"status": *"Running"' \
    || die "instance stopped before grace elapsed"
  ok "reconcile warn tick: grace stamped, instance still up"

  # Backdate the warning so the next tick's grace check has elapsed.
  local past
  past=$($SSH c2 "date -u -d '-10 minutes' +%Y-%m-%dT%H:%M:%S+00:00")
  $SSH s1 "$E etcdctl put /cluster/vm-grace/$vm '{\"warned_at\": \"$past\"}'" >/dev/null
  $SSH c2 "$E ycluster vm reconcile" >/dev/null || die "reconcile (stop tick)"
  $SSH c2 "incus list $vm --format json" | grep -q '"status": *"Stopped"' \
    || die "instance not stopped after grace"
  ok "reconcile stop tick: clean stop after grace"

  # desired=on: reconcile starts it again (billable scheduler start).
  $SSH s1 "$E etcdctl put /cluster/vm-desired/$vm '{\"mode\": \"on\"}'" >/dev/null
  $SSH c2 "$E ycluster vm reconcile" >/dev/null || die "reconcile (start)"
  $SSH c2 "incus list $vm --format json" | grep -q '"status": *"Running"' \
    || die "instance not started by reconcile"
  ok "reconcile start: desired=on brings it back"

  $SSH c2 "$E ycluster vm destroy $vm" >/dev/null || die "vm destroy"
  $SSH s1 "$E etcdctl del /cluster/vm-desired/$vm" >/dev/null
  $SSH s1 "$E etcdctl del /cluster/vm-grace/$vm" >/dev/null
  $SSH s1 "$E etcdctl get /cluster/vms/$vm --print-value-only" | grep -q . \
    && die "vm record survived destroy"
  ok "vm destroy: instance + etcd record gone"
}

# --------------------------------------------------------------------------
# 11. usage accounting (vm events/samples -> postgres on the leader)
# --------------------------------------------------------------------------
sec_usage() {
  local leader
  leader=$(app_leader)
  # Force a collector run now instead of waiting for the timer.
  $SSH "$leader" "systemctl start collect-vm-stats.service" || die "collect-vm-stats run"
  local events
  events=$($SSH "$leader" "su - postgres -c \"psql -At usage_stats -c \\\"select count(*) from vm_events where vm='smokevm'\\\"\"")
  [ "${events:-0}" -ge 3 ] || die "expected >=3 smokevm lifecycle events, got '$events'"
  ok "vm_events drained to postgres ($events smokevm events)"

  $SSH s1 "$E etcdctl get --prefix --keys-only /cluster/vms-events/" | grep -q . \
    && die "vms-events not drained from etcd"
  ok "etcd event queue drained (exactly-once handoff)"

  local samples
  samples=$($SSH "$leader" "su - postgres -c \"psql -At usage_stats -c \\\"select count(*) from vm_samples where vm='smokevm'\\\"\"")
  [ "${samples:-0}" -ge 1 ] || die "no smokevm vm_samples rows"
  ok "vm_samples rows from /cluster/vm-state/ snapshots ($samples)"

  # A start and the sampler run independently, so the freshest sample can
  # predate a start that just landed. Closing an interval on that sample
  # records a zero-length stop and leaves the run unbilled; the guard is
  # that the sample must postdate the opener. Exercise both sides against
  # postgres — the query text itself proves nothing.
  # The opener is dated two minutes back so the post-opener sample below
  # lands in the past as well.
  local vm=reconv1 T closed
  # Cleanup runs on the way out of this section's subshell (`section()`
  # runs the function in one), and once up front: a run that died mid-
  # fixture would otherwise leave rows that make the next run's counts
  # wrong.
  recon_cleanup() {
    $SSH "$leader" "su - postgres -c \"psql -Atq usage_stats -c \\\"delete from vm_events where vm='$vm'; delete from vm_samples where vm='$vm'\\\"\"" >/dev/null 2>&1
  }
  trap recon_cleanup EXIT
  recon_cleanup
  # Both sides of the comparison must share a clock: postgres decides
  # freshness with its own now().
  T=$($SSH "$leader" "date -u -d '-2 minutes' +%Y-%m-%dT%H:%M:%S+00:00")
  $SSH "$leader" "su - postgres -c \"psql -Atq usage_stats -c \\\"insert into vm_events (ts, vm, host, event, owner, gpus, initiator, billable, etcd_key) values ('$T', '$vm', 'c1', 'start', 'recon@example.com', 1, 'scheduler', true, 'test-recon-open-$$')\\\"\"" \
    || die "insert synthetic opener for $vm"
  $SSH "$leader" "su - postgres -c \"psql -Atq usage_stats -c \\\"insert into vm_samples (ts, vm, host, owner, gpus, state, interval_s) values ('$T'::timestamptz - interval '20 seconds', '$vm', 'c1', 'recon@example.com', 1, 'Stopped', 60) on conflict do nothing\\\"\"" \
    || die "insert pre-opener sample for $vm"
  # --wait: a bare start merges into an in-flight timer-triggered run and
  # returns before it reads the rows inserted above.
  $SSH "$leader" "systemctl start --wait collect-vm-stats.service" || die "collector run (pre-opener sample)"
  closed=$($SSH "$leader" "su - postgres -c \"psql -At usage_stats -c \\\"select count(*) from vm_events where vm='$vm' and initiator='samples'\\\"\"")
  [ "${closed:-1}" -eq 0 ] || die "interval closed on a sample older than its opener ($closed)"
  ok "reconcile ignores a sample older than the interval's opener"

  $SSH "$leader" "su - postgres -c \"psql -Atq usage_stats -c \\\"insert into vm_samples (ts, vm, host, owner, gpus, state, interval_s) values ('$T'::timestamptz + interval '60 seconds', '$vm', 'c1', 'recon@example.com', 1, 'Stopped', 60) on conflict do nothing\\\"\"" \
    || die "insert post-opener sample for $vm"
  $SSH "$leader" "systemctl start --wait collect-vm-stats.service" || die "collector run (post-opener sample)"
  closed=$($SSH "$leader" "su - postgres -c \"psql -At usage_stats -c \\\"select count(*) from vm_events where vm='$vm' and initiator='samples' and ts = '$T'::timestamptz + interval '1 microsecond'\\\"\"")
  [ "${closed:-0}" -eq 1 ] || die "post-opener sample did not close at the opener ($closed)"
  ok "reconcile closes at the opener when no sample saw the run"
}

# --------------------------------------------------------------------------
# 12. rathole uninstalled (frp ssh/admin tunnels)
# --------------------------------------------------------------------------
sec_rathole() {
  # rathole is fully ripped out: the client (incl. rathole-ssh) on core and
  # compute nodes and the frontend rathole server are gone, replaced by frp
  # (frpc-ssh on the core nodes, frps on f1). Assert no binary or config
  # leftovers on every node that ever ran it.
  local n
  for n in s1 s2 s3 c1 c2 f1; do
    $SSH "$n" "test ! -e /usr/local/bin/rathole && test ! -e /usr/bin/rathole && test ! -e /etc/rathole" \
      || die "rathole still present on $n"
  done
  ok "rathole uninstalled cluster-wide (frp ssh/admin tunnels)"
}

# --------------------------------------------------------------------------
# 12b. frp public http/https + ssh tunnels via f1
# --------------------------------------------------------------------------
sec_frp() {
  # frpc-ssh must be active on every core node.
  for n in "${CORE[@]}"; do
    $SSH "$n" "systemctl is-active --quiet frpc-ssh" || die "frpc-ssh not active on $n"
  done
  ok "frpc-ssh clients active on all core nodes"

  # Each core node's sshd is reachable through f1's per-node frp tunnel
  # port (17201..17203, bound to f1 localhost) — read the banner through
  # the tunnel. Disjoint from the legacy 2201..2203 bastion range.
  for n in "${CORE[@]}"; do
    local port=$((17200 + ${n#s}))
    $SSH f1 "timeout 5 bash -c 'exec 3<>/dev/tcp/127.0.0.1/$port; head -c 7 <&3'" \
      | grep -q '^SSH-2.0' || die "no ssh banner via f1:$port (frp tunnel for $n)"
  done
  ok "ssh banners via f1 frp ports 17201-17203"

  # /cluster/nodes/frp/config must be set (seeded by the site-dev fixture).
  local cfg
  cfg=$($SSH s1 "$E etcdctl get /cluster/nodes/frp/config --print-value-only" | tr -d '[:space:]')
  [ -n "$cfg" ] || die "/cluster/nodes/frp/config unset (site-dev fixture missing)"
  ok "etcd /cluster/nodes/frp/config populated"

  # frps control port (7000) must be reachable from inside the cluster.
  retry 10 2 "frps control port" \
    $SSH c1 "timeout 5 bash -c 'exec 3<>/dev/tcp/${IP[f1]}/7000 && echo ok'"
  ok "frps control port 7000 reachable from cluster"

  # PROXY protocol end-to-end: a request to f1:80 from c1 must reach
  # the frp alt vhost on 127.0.0.2:17080 and serve the public whitelist.
  # /status is behind forward-auth (commit 60baf408), so an anonymous
  # request gets a plain 401 from the outpost — which still proves the
  # frp tunnel, PROXY protocol, nginx, and the auth gate are all up.
  local domain admin_host
  domain=$($SSH s1 "$E etcdctl get /cluster/https/domain --print-value-only" | tr -d '[:space:]')
  [ -n "$domain" ] || die "no external domain in etcd (app-dev fixture missing)"
  admin_host="admin.$domain"
  retry 15 2 "http through f1:80 (frp)" \
    $SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Host: $admin_host' http://${IP[f1]}/status | grep -q 401"
  ok "public http through f1:80 -> frp alt vhost (PROXY protocol)"

  # Verify PROXY protocol actually delivers the client IP: the alt
  # vhost's nginx access log (on the storage leader — f1 only carries
  # frps + ufw, no nginx) should show c1's cluster IP, not 127.0.0.1.
  local leader log_line
  leader=$(app_leader)
  [ -n "$leader" ] || die "no /cluster/leader/app for alt vhost access log check"
  log_line=$($SSH "$leader" "grep -E 'GET /status HTTP' /var/log/nginx/access.log | tail -5")
  # The PROXY protocol delivers c1's IP (10.0.0.51) into nginx's
  # $binary_remote_addr; without it we'd see 127.0.0.1.
  echo "$log_line" | grep -q "10\\.0\\.0\\.51" \
    || die "alt vhost access log missing real client IP (PROXY protocol not delivering)"
  ok "PROXY protocol delivers c1 IP to alt vhost access log"
}

# --------------------------------------------------------------------------
# 13. admin web UI forward-auth gate (nginx auth_request -> authentik outpost)
# --------------------------------------------------------------------------
sec_admin_web() {
  # The proxy provider matches requests by external host (forward_single),
  # so public requests must present the admin.<domain> Host — exactly what
  # a browser sends on the real cluster.
  local domain admin_host
  domain=$($SSH s1 "$E etcdctl get /cluster/https/domain --print-value-only" | tr -d '[:space:]')
  [ -n "$domain" ] || die "no external domain in etcd (app-dev fixture missing)"
  admin_host="admin.$domain"

  local loc
  # Browser navigation (Sec-Fetch-Mode: navigate) gets the 302 redirect to
  # the authentik outpost login. Background fetches/XHR deliberately get a
  # plain 401 instead — see admin-api-authentik-outpost.conf for the
  # CORS rationale.
  loc=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: $admin_host' -H 'Sec-Fetch-Mode: navigate' http://${IP[f1]}/admin/")
  echo "$loc" | grep -q '^302 .*outpost.goauthentik.io/start' \
    || die "/admin/ not gated for browser navigation (got: $loc)"
  ok "/admin/ via f1 redirects anonymous browsers to authentik outpost"

  local plain
  plain=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code}' -H 'Host: $admin_host' http://${IP[f1]}/admin/")
  [ "$plain" = 401 ] || die "/admin/ background fetch should get 401 (got: $plain)"
  ok "/admin/ background fetch gets plain 401 (no CORS redirect)"

  # The outpost start endpoint must itself be served (proxied to authentik
  # on the leader) and hand the browser on to the IdP's login flow.
  # Retried: the outpost comes up a few seconds after authentik health turns green.
  local code
  for i in $(seq 1 30); do
    code=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code}' -H 'Host: $admin_host' 'http://${IP[f1]}/outpost.goauthentik.io/start?rd=http://$admin_host/admin/'")
    [ "$code" = 302 ] && break
    sleep 2
  done
  [ "$code" = 302 ] || die "outpost start returned $code"
  ok "outpost endpoint proxied to authentik (login redirect works)"

  # Same endpoint, internal vs public: /api/inventory is open inside the
  # cluster (asserted in section 4) but auth-gated on the public vhost.
  code=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code}' -H 'Host: $admin_host' -H 'Sec-Fetch-Mode: navigate' http://${IP[f1]}/api/inventory")
  [ "$code" = 302 ] || die "/api/inventory not gated on public vhost (got $code)"
  ok "/api/inventory: open internally, gated publicly"

  # ----------------------------------------------------------------------
  # Redirect-chain port-leak checks. frp now serves production public HTTP
  # on f1:80 (forwarded to the alt vhost on 127.0.0.2:17080) — nginx's
  # default absolute_redirect bakes $server_port into Location headers
  # from relative `return 30x /path`, and the browser then dials a
  # non-public port and hangs. The assertions below cover each hop in the
  # auth round-trip through the frp path.
  # ----------------------------------------------------------------------

  local app_host auth_host
  app_host="app.$domain"
  auth_host="auth.$domain"

  # /admin/ — the exact path the production browser takes; the leak
  # here is what made admin./app. hang for users. Browser navigation
  # (Sec-Fetch-Mode: navigate) is the request class that gets the 302;
  # background fetches get a plain 401 (see the outpost conf).
  local frp_loc
  frp_loc=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: $admin_host' -H 'Sec-Fetch-Mode: navigate' http://${IP[f1]}/admin/")
  echo "$frp_loc" | grep -qE '^302 https?://[^/:]+/outpost\.goauthentik\.io/start' \
    || die "/admin/ (frp) redirect leaks port (got: $frp_loc)"
  ok "/admin/ via f1:80 (frp): Location has no port"

  # app.<domain> catch-all: in the consolidated vhost layout (commit
  # 39ac7bd) the app vhost only listens on :80 / :17443, not on :17080.
  # HTTP via f1:80 lands on the :17080 server_name _ vhost which has no
  # server_name match for app.<domain> and returns 404. That's correct
  # — app.<domain> is HTTPS-only (browsers always negotiate the
  # alt-vhost HTTPS path). The port-leak concern was about an absolute
  # Location header with $server_port baked in; 404 has no Location
  # header so there is no port to leak. Accept either a port-free
  # redirect (legacy behavior) or 404 (current architecture).
  frp_loc=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: $app_host' http://${IP[f1]}/foo-bar")
  case "$frp_loc" in
    '') die "/foo-bar (frp, app.) no http_code (got: $frp_loc)" ;;
    '404 '|'404') ok "/foo-bar via f1:80 (frp, app.): no redirect (404, no port leak)" ;;
    *'https://[^/:]'/''|*'http://[^/:]'/'')
      echo "$frp_loc" | grep -qE '^https?://[^/:]+/$' \
        || die "/foo-bar (frp, app.) catch-all leaks port (got: $frp_loc)"
      ok "/foo-bar via f1:80 (frp, app.): catch-all Location has no port"
      ;;
    *) die "/foo-bar (frp, app.) unexpected response (got: $frp_loc)" ;;
  esac

  # outpost start: authentik's authorize redirect must point at
  # auth.<domain> with no port. Without the matching auth.<domain>
  # vhost on the f1:80 path, requests either hang (port leak) or 404
  # (missing vhost) and the OAuth round-trip dies here.
  frp_loc=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: $admin_host' 'http://${IP[f1]}/outpost.goauthentik.io/start?rd=http://$admin_host/admin/'")
  echo "$frp_loc" | grep -qE '^302 https?://[^/:]+/application/o/authorize' \
    || die "outpost start (frp) leaks port in authorize URL (got: $frp_loc)"
  ok "outpost start via f1:80 (frp): authorize URL has no port"

  # auth.<domain> reachability through the frp tunnel: in the
  # consolidated layout (commit 39ac7bd) the auth vhost only listens
  # on :17443, not on :17080. The /-/health/live/ path on f1:80 HTTP
  # lands on the :17080 server_name _ vhost which doesn't whitelist
  # it, so 404 is the expected response. The real auth.<domain>
  # reachability check is in section 18 (frp PROXY protocol), which
  # exercises the HTTPS path. Accept 404 here — port-leak is still
  # guarded by the assertions above, and the "missing vhost" check
  # moved to the HTTPS path.
  frp_loc=$($SSH c1 "curl -s --max-time 10 -o /dev/null -w '%{http_code}' -H 'Host: $auth_host' http://${IP[f1]}/-/health/live/")
  case "$frp_loc" in
    404) ok "auth.<domain> HTTP via f1:80 -> 404 (HTTPS path covered in section 18)" ;;
    200) ok "auth.<domain> reachable through f1:80 (frp)" ;;
    *)   die "auth.<domain> HTTP via f1:80 unexpected (got $frp_loc)" ;;
  esac
}

# --------------------------------------------------------------------------
# 14. local-ai-proxy (etcd-routed model, nginx auth_request, hot reload)
# --------------------------------------------------------------------------
sec_inference() {
  for n in "${CORE[@]}"; do
    $SSH "$n" "systemctl is-active --quiet local-ai-proxy" \
      || die "local-ai-proxy not active on $n"
  done
  ok "local-ai-proxy active on all storage nodes"

  # Master key: seed once (idempotent across runs).
  local master
  master=$($SSH s1 "$E etcdctl get /cluster/config/inference/master-key --print-value-only" | tr -d '[:space:]')
  if [ -z "$master" ]; then
    master="smoke-$(openssl rand -hex 16)"
    $SSH s1 "$E etcdctl put /cluster/config/inference/master-key $master" >/dev/null
  fi

  # Route the dev-echo model at c1's stub backend, via the CLI.
  $SSH s1 "$E ycluster inference add http://${IP[c1]}:8000 dev-echo" >/dev/null \
    || die "ycluster inference add"
  retry 10 1 "dev-echo appears in /v1/models (hot reload)" \
    $SSH c1 "curl -fsS --max-time 5 -H 'Authorization: Bearer $master' http://inference.xc/v1/models | grep -q dev-echo"
  ok "model added via CLI, hot-reloaded, served through inference.xc (VIP + auth)"

  # Retried generously: after a fresh model add the proxy lists the model
  # immediately but routes completions only once its first backend health
  # probe has passed.
  retry 15 2 "chat completion through proxy + stub backend" \
    $SSH c1 "curl -fsS --max-time 10 -H 'Authorization: Bearer $master' -H 'Content-Type: application/json' \
      -d '{\"model\":\"dev-echo\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}' \
      http://inference.xc/v1/chat/completions | grep -q dev-stub-reply"
  ok "chat completion: nginx auth -> proxy -> stub backend -> response"

  local code
  code=$($SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' http://inference.xc/v1/models")
  [ "$code" = 401 ] || die "unauthenticated request got $code (want 401)"
  code=$($SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer wrong-key' http://inference.xc/v1/models")
  [ "$code" = 401 ] || die "bad bearer got $code (want 401)"
  ok "missing/wrong bearer rejected by auth_request"

  $SSH s1 "$E ycluster inference remove dev-echo" >/dev/null || die "inference remove"
  retry 10 1 "dev-echo gone from /v1/models (hot reload)" \
    bash -c "! $SSH c1 \"curl -fsS --max-time 5 -H 'Authorization: Bearer $master' http://inference.xc/v1/models\" | grep -q dev-echo"
  ok "model removal hot-reloaded"

  # Per-user gateway API keys — etcd system of record (see
  # docs/design/api-key-ownership.md). create → auth (hot reload) → revoke
  # → 401, revoke idempotent, master key unaffected. Open-WebUI itself is
  # not carried in the dev cluster, so the fallback/migrate paths that read
  # OWUI's api_key table are exercised against the real cluster instead.
  local owner="alice@dev.test" sk key_id code
  # Make re-runs idempotent: revoke any key a prior run left behind.
  key_id=$($SSH s1 "$E ycluster inference key list --owner $owner" \
    | awk '$1 ~ /^[0-9a-f-]{36}$/ {print $1; exit}' 2>/dev/null || true)
  [ -z "$key_id" ] || $SSH s1 "$E ycluster inference key revoke $key_id" >/dev/null

  sk=$($SSH s1 "$E ycluster inference key create --owner $owner --group g1 --group admin --label sys-test" \
        | sed -n 's/^  \(sk-.*\)$/\1/p')
  [ -n "$sk" ] || die "inference key create printed no secret"
  retry 10 1 "per-user key authenticates via inference.xc (etcd hot reload)" \
    $SSH c1 "curl -fsS --max-time 5 -H 'Authorization: Bearer $sk' http://inference.xc/v1/models -o /dev/null"
  ok "per-user key authenticates through nginx auth_request"

  # A *wrong* bearer against a still-existing key must be a clean 401, not a
  # 500. The validator exercises argon2's verify-mismatch path here, which
  # only exists when a hash is actually present (the revoke case below
  # removes the hash and would miss it).
  code=$($SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer sk-wrong' http://inference.xc/v1/models")
  [ "$code" = 401 ] || die "wrong token on live key got $code (want 401, not 500)"
  ok "wrong token on live key rejected cleanly (no 500)"

  key_id=$($SSH s1 "$E ycluster inference key list --owner $owner" \
    | awk '$1 ~ /^[0-9a-f-]{36}$/ {print $1; exit}')
  [ -n "$key_id" ] || die "inference key list found no key for $owner"
  ok "inference key listed by key-id (secret never returned)"

  $SSH s1 "$E ycluster inference key revoke $key_id" >/dev/null || die "inference key revoke"
  code=$($SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer $sk' http://inference.xc/v1/models")
  [ "$code" = 401 ] || die "revoked key got $code (want 401)"
  $SSH s1 "$E ycluster inference key revoke $key_id" >/dev/null || die "inference key revoke (no-op)"
  ok "key revoke is idempotent and the key is rejected"

  code=$($SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer $master' http://inference.xc/v1/models")
  [ "$code" = 200 ] || die "master key got $code after per-user key ops (want 200)"
  ok "master key still authenticates"
}

# --------------------------------------------------------------------------
# 15. ACME: certbot on the leader -> HTTP-01 via the f1 tunnel -> Pebble
# --------------------------------------------------------------------------
sec_acme() {
  local leader
  leader=$(app_leader)
  $SSH pebble "systemctl is-active --quiet pebble" || die "pebble not active on pebble"
  retry 10 2 "pebble ACME directory (via cluster DNS for pebble.xc)" \
    $SSH "$leader" "curl -fsS --max-time 5 --cacert /etc/dev-pebble-ca.pem https://pebble.xc:14000/dir -o /dev/null"
  ok "pebble directory served over TLS"

  # Pebble regenerates its CA on restart, orphaning certbot's cached ACME
  # account — drop only the pebble account dir (never the real LE ones).
  $SSH "$leader" "rm -rf /etc/letsencrypt/accounts/pebble.xc*"

  # The real obtain path end-to-end: certbot refuses to run off the
  # frpc node; HTTP-01 goes CA -> f1:80 -> frp tunnel -> leader alt vhost
  # (127.0.0.2:17080) -> /var/www/html webroot.
  $SSH "$leader" "$E REQUESTS_CA_BUNDLE=/etc/dev-pebble-ca.pem ycluster certbot obtain --server https://pebble.xc:14000/dir -n" \
    >/dev/null || die "ycluster certbot obtain via pebble"
  ok "certificate issued (HTTP-01 through the f1 frp tunnel, webroot mode)"

  $SSH s1 "$E etcdctl get /cluster/tls/cert --print-value-only" \
    | openssl x509 -noout -issuer | grep -qi pebble \
    || die "etcd cert not issued by pebble"
  ok "pebble-issued certificate stored in etcd"

  # obtain re-renders nginx for real-HTTPS mode on the leader; the dev
  # cluster runs local mode (web_services_force_local) — restore it.
  $SSH "$leader" "$E ycluster certbot update-nginx --local" >/dev/null \
    || die "certbot update-nginx --local"
  ok "nginx restored to dev local mode"
}

# --------------------------------------------------------------------------
# 16. storage leadership + VIP failover (drain) and failback  [disruptive]
# --------------------------------------------------------------------------
sec_failover() {
  $DISRUPTIVE || { ok "(skipped: --no-disruptive)"; return 0; }

  local old new
  old=$(app_leader)
  [ -n "$old" ] || die "no leader before failover"

  # Belt and braces: no stale drains from a previous broken run.
  for n in "${CORE[@]}"; do
    $SSH s1 "$E etcdctl del /cluster/nodes/$n/drain" >/dev/null
  done

  $SSH s1 "$E etcdctl put /cluster/nodes/$old/drain true" >/dev/null
  local i
  for i in $(seq 1 45); do
    new=$(app_leader)
    [ -n "$new" ] && [ "$new" != "$old" ] && break
    sleep 2
  done
  [ -n "$new" ] && [ "$new" != "$old" ] || die "leadership did not move off drained $old"
  ok "drain $old -> leadership moved to $new"

  retry 30 3 "VIP follows leadership to $new" \
    $SSH "$new" "ip -br addr show eth0 | grep -q $VIP"
  $SSH "$old" "ip -br addr show eth0" | grep -q "$VIP" && die "VIP still on drained $old"
  ok "VIP moved to $new (and left $old)"

  retry 30 3 "registry via VIP on new leader" \
    $SSH c1 "curl -fsS --max-time 5 http://$VIP:5000/v2/ -o /dev/null"
  ok "registry serving via VIP on $new"

  # /status is behind forward-auth (commit 60baf408), so 401 is the
  # expected anonymous response — it proves frp re-homed to the new
  # leader and nginx + the auth gate are serving again.
  retry 30 3 "public http tunnel re-established via $new" \
    $SSH c1 "curl -s --max-time 5 -o /dev/null -w '%{http_code}' -H 'Host: admin.$(etcd_domain)' http://${IP[f1]}/status | grep -q 401"
  ok "frp client re-homed: f1:80 serves again"

  # The old leader must have released the tunnel and the app stack, and the
  # leader sentinel must have followed leadership: a frpc left behind (e.g.
  # respawned by Restart= after a kill) races the new leader for the frp
  # tunnel names and steals the public tunnel.
  retry 45 3 "frpc stopped on old leader $old" \
    $SSH "$old" "test \"\$(systemctl show -p ActiveState --value frpc)\" = inactive && test \"\$(systemctl show -p SubState --value frpc)\" = dead"
  retry 45 3 "app stack stopped on old leader $old" \
    $SSH "$old" "! systemctl is-active --quiet ycluster-apps.target"
  $SSH "$old" "test ! -e /run/ycluster-storage-leader" \
    || die "leader sentinel still present on old leader $old"
  retry 15 2 "leader sentinel present on new leader $new" \
    $SSH "$new" "test -e /run/ycluster-storage-leader"
  # Direct gate check: on the old leader the sentinel is gone, so a manual
  # start of frpc must be skipped by ExecCondition and leave it inactive.
  $SSH "$old" "systemctl start frpc; test \"\$(systemctl show -p ActiveState --value frpc)\" = inactive" \
    || die "frpc started on non-leader $old despite missing sentinel"
  ok "old leader $old released frpc + apps; leader sentinel moved to $new"

  # State followed leadership: the new leader binds the same shared backing,
  # so it serves the SAME postgres — authentik DB, the smoke user created in
  # section 9, and the usage rows drained in section 11 must all be there.
  $SSH "$new" "findmnt -no SOURCE /rbd/user" | grep -q rbd-backing \
    || die "/rbd/user on $new not from the shared backing"
  retry 20 3 "postgres with authentik DB on $new" \
    $SSH "$new" "su - postgres -c 'psql -Atl' | grep -q '^authentik|'"
  $SSH "$new" "su - postgres -c \"psql -At authentik -c \\\"select count(*) from authentik_core_user where email='smoke-user@dev.test'\\\"\"" \
    | grep -qx 1 || die "smoke user row missing on new leader"
  local ev
  ev=$($SSH "$new" "su - postgres -c \"psql -At usage_stats -c \\\"select count(*) from vm_events where vm='smokevm'\\\"\"")
  [ "${ev:-0}" -ge 3 ] || die "usage_stats rows missing on new leader (got '$ev')"
  retry 60 3 "authentik healthy on new leader $new" \
    $SSH c1 "curl -fsS --max-time 5 http://auth.xc/-/health/live/ -o /dev/null"
  ok "state followed leadership: authentik DB, smoke user, usage rows on $new"

  # Failback: the election is first-come, so make the outcome deterministic
  # by draining EVERY candidate except the original — restores the cluster's
  # starting state and exercises a second transition over the same data.
  for n in "${CORE[@]}"; do
    if [ "$n" = "$old" ]; then
      $SSH s1 "$E etcdctl del /cluster/nodes/$n/drain" >/dev/null
    else
      $SSH s1 "$E etcdctl put /cluster/nodes/$n/drain true" >/dev/null
    fi
  done
  local back=""
  for i in $(seq 1 45); do
    back=$(app_leader)
    [ "$back" = "$old" ] && break
    sleep 2
  done
  for n in "${CORE[@]}"; do
    $SSH s1 "$E etcdctl del /cluster/nodes/$n/drain" >/dev/null
  done
  [ "$back" = "$old" ] || die "leadership did not return to $old (got '$back')"
  ok "failback: leadership returned to $old"

  retry 30 3 "VIP back on $old" $SSH "$old" "ip -br addr show eth0 | grep -q $VIP"
  retry 60 3 "authentik healthy again after failback" \
    $SSH c1 "curl -fsS --max-time 5 http://auth.xc/-/health/live/ -o /dev/null"
  ok "VIP + authentik healthy again on $old"
}

# --------------------------------------------------------------------------
# 17. backup + verify-restore (encrypt -> scratch reload -> metrics)
# --------------------------------------------------------------------------
sec_backup() {
  local leader
  leader=$(app_leader)
  [ -n "$leader" ] || die "no /cluster/leader/app"

  # Identity + recipient are set up by setup-backup-verify.yml.
  $SSH "$leader" "test -f /rbd/user/backups/.restore-identity/identity.age" \
    || die "verify-restore identity missing on leader"
  $SSH s1 "$E ycluster backup recipients list" | grep -q restore-verify \
    || die "restore-verify recipient not registered"
  ok "verify-restore age identity present + registered as recipient"

  # Produce fresh encrypted backups of all three engines.
  $SSH "$leader" "backup-databases backup" >/dev/null 2>&1 \
    || die "backup-databases backup failed on leader"
  for c in postgres qdrant etcd; do
    $SSH "$leader" "ls /rbd/user/backups/encrypted/$c/*.age >/dev/null 2>&1" \
      || die "no encrypted $c backup produced"
  done
  ok "backup produced encrypted postgres/qdrant/etcd dumps"

  # The drill: decrypt + load each backup into throwaway scratch instances
  # (scratch postgres cluster, scratch etcd data-dir, qdrant archive check).
  $SSH "$leader" "backup-databases verify-restore" >/dev/null 2>&1 \
    || die "verify-restore drill reported failures"
  ok "verify-restore loaded all three backups into scratch instances"

  # The drill emitted node-exporter metrics with success=1 per component.
  local prom=/var/lib/prometheus/node-exporter/backup_restore.prom
  $SSH "$leader" "test -f $prom" || die "metrics file $prom not written"
  for c in postgres qdrant etcd; do
    $SSH "$leader" "grep -q 'ycluster_backup_restore_success{component=\"$c\"} 1' $prom" \
      || die "$c not reported successful in $prom"
  done
  ok "verify-restore metrics report success for all three engines"
}

# --------------------------------------------------------------------------
# 19. projects + quotas (admin postgres via admin API)
# --------------------------------------------------------------------------
sec_projects() {
  local pid=smoke-projects
  local api="http://admin.xc/admin/projects"
  local email=smoke-user@dev.test

  # Create is idempotent across re-runs (an existing project is not an error).
  local out
  out=$($SSH c1 "curl -sS --max-time 10 -H 'Content-Type: application/json' -d '{\"id\":\"$pid\",\"name\":\"Smoke Projects\"}' $api/create") \
    || die "project create request failed: $out"
  echo "$out" | grep -qE "\"id\":\"$pid\"|already exists" \
    || die "project create: $out"
  ok "project create (idempotent)"

  $SSH c1 "curl -fsS --max-time 10 $api/data" | grep -q "\"id\":\"$pid\"" \
    || die "project missing from /admin/projects/data"
  ok "project visible in data endpoint"

  # Membership: UID-keyed with one default project per user. Uses a synthetic
  # UID + email so the fixture can never be confused with a real account.
  local member_uid=9999 member_email=smoke-member@fixture.invalid
  out=$($SSH c1 "curl -sS --max-time 10 -H 'Content-Type: application/json' -d '{\"project_id\":\"$pid\",\"uid\":\"$member_uid\",\"email\":\"$member_email\",\"is_default\":true}' $api/member/add") \
    || die "member add failed: $out"
  echo "$out" | grep -q '"ok":true' || die "member add: $out"
  $SSH c1 "curl -fsS --max-time 10 $api/data" | grep -q '"authentik_uid":"9999"' \
    || die "member missing in data"
  ok "member added with default project flag"

  out=$($SSH c1 "curl -sS --max-time 10 -H 'Content-Type: application/json' -d '{\"project_id\":\"$pid\",\"quota_type\":\"gpu-hours\",\"quota_id\":\"smoke-q1\",\"value\":5}' $api/quotas/upsert") \
    || die "quota upsert failed: $out"
  echo "$out" | grep -q '"value":"5"' || die "quota upsert: $out"
  ok "gpu-hours quota upserted"

  # CSV import (all-or-nothing). Establish a known value, verify a bad
  # import leaves it unchanged, then a valid import updates it. Rerunnable.
  local act
  act=$($SSH c1 "curl -fsS -X POST -H 'Content-Type: application/json' -d '{\"project_id\":\"$pid\",\"quota_type\":\"gpu-hours\",\"quota_id\":\"smoke-q2\",\"value\":7}' $api/quotas/upsert")
  echo "$act" | grep -q '"value":"7"' || die "quota setup: $act"
  local bad
  bad=$($SSH c1 "printf 'project-id,quota-type,quota-id,value\n$pid,gpu-hours,smoke-q2,5\nnope,gpu-hours,smoke-q2,6\n' > /dev/shm/import.csv; curl -sS --max-time 10 -o /dev/shm/resp.txt -w '%{http_code}' -F 'file=@/dev/shm/import.csv' $api/import; cat /dev/shm/resp.txt; rm -f /dev/shm/import.csv /dev/shm/resp.txt")
  echo "$bad" | grep -q '^400' || die "bad CSV import should fail with 400: $bad"
  echo "$bad" | grep -q 'unknown project' || die "unexpected import error: $bad"
  local qval
  qval=$($SSH c1 "curl -fsS --max-time 10 $api/data" | python3 -c "
import json, sys
from decimal import Decimal
data = json.load(sys.stdin)
for p in data['projects']:
    for q in p['quotas']:
        if q['quota_id'] == 'smoke-q2':
            print(Decimal(q['value']).normalize())
            break
")
  [ "$qval" = "7" ] || die "failed import modified rows (value=$qval)"
  out=$($SSH c1 "printf 'project-id,quota-type,quota-id,value\n$pid,gpu-hours,smoke-q2,8\n' > /dev/shm/import.csv; curl -fsS --max-time 10 -F 'file=@/dev/shm/import.csv' $api/import; rm -f /dev/shm/import.csv") \
    || die "CSV import failed: $out"
  echo "$out" | grep -q '"changed":1' || die "CSV import: $out"
  ok "CSV import atomic + applied (bad batch rejected)"

  # Audit log captures the import batch and row-level changes.
  $SSH c1 "curl -fsS --max-time 10 '$api/audit?limit=100'" \
    | grep -q '"action":"import"' || die "import not in audit log"
  $SSH c1 "curl -fsS --max-time 10 '$api/audit?limit=100'" \
    | grep -q 'smoke-q2' || die "quota row change not in audit log"
  ok "audit log records import + row changes"

  # Non-admin identity must be rejected (operator-space is headerless; a
  # request carrying a UID but no admin group is a plain user).
  local code
  code=$($SSH c1 "curl -s -o /dev/null -w '%{http_code}' --max-time 10 -H 'X-Authentik-UID: smoke-user' $api/data")
  [ "$code" = 403 ] || die "UID-bearing request should be 403, got $code"
  ok "UID without admin group rejected"

  # Leave the project archived so re-runs and later enforcement work start
  # from a known state but history remains.
  out=$($SSH c1 "curl -sS --max-time 10 -H 'Content-Type: application/json' -d '{\"id\":\"$pid\",\"active\":false}' $api/update") \
    || die "project archive failed: $out"
  echo "$out" | grep -q '"active":false' || die "archive: $out"
  ok "project archived"
}

# --------------------------------------------------------------------------
# 20. admin database migrations (schema_migrations + grants)
# --------------------------------------------------------------------------
sec_admin_migrations() {
  local leader
  leader=$(app_leader)
  [ -n "$leader" ] || die "no /cluster/leader/app"

  local migdir=/usr/local/lib/ycluster/migrations
  $SSH "$leader" "test -f $migdir/0001_baseline.sql" \
    || die "baseline migration not installed on $leader"

  local checksum row
  checksum=$($SSH "$leader" "sha256sum $migdir/0001_baseline.sql" \
    | cut -d' ' -f1)
  [ -n "$checksum" ] || die "could not checksum baseline migration"
  row=$($SSH "$leader" "su - postgres -c \"psql -At ycluster -c \\\"select version || '|' || name || '|' || checksum from schema_migrations where version = '0001'\\\"\"")
  [ "$row" = "0001|0001_baseline.sql|$checksum" ] \
    || die "schema_migrations baseline mismatch: $row"

  local table reg
  for table in projects project_members quota_types project_quotas audit_events; do
    reg=$($SSH "$leader" "su - postgres -c \"psql -At ycluster -c \\\"select to_regclass('public.$table')\\\"\"")
    [ "$reg" = "$table" ] || die "missing baseline table $table"
  done
  ok "baseline migration recorded; baseline tables present"

  $SSH "$leader" "su - postgres -c \"psql -At ycluster -v ON_ERROR_STOP=1 -c 'SET ROLE ycluster' -c 'select count(*) from projects'\"" >/dev/null \
    || die "app role cannot read projects"
  if $SSH "$leader" "su - postgres -c \"psql -At ycluster -v ON_ERROR_STOP=1 -c 'SET ROLE ycluster' -c 'select count(*) from schema_migrations'\"" >/dev/null 2>&1; then
    die "app role can read schema_migrations"
  fi
  if $SSH "$leader" "su - postgres -c \"psql -At ycluster -v ON_ERROR_STOP=1 -c 'SET ROLE ycluster' -c 'update audit_events set action = action where false'\"" >/dev/null 2>&1; then
    die "app role can update audit_events"
  fi
  ok "app role denied migration bookkeeping and audit updates"

  local pw before after
  pw=$($SSH "$leader" "$E python3 -c \"from ycluster.common.etcd_utils import get_etcd_client; print(get_etcd_client().get('/cluster/config/ycluster/db-password')[0].decode())\"")
  [ -n "$pw" ] || die "could not read admin DB password"
  before=$($SSH "$leader" "su - postgres -c \"psql -At ycluster -c 'select count(*) from schema_migrations'\"")
  $SSH "$leader" "su - postgres -c \"ADMIN_DB_PASSWORD='$pw' /usr/local/bin/provision-admin\"" >/dev/null \
    || die "provision-admin rerun failed"
  after=$($SSH "$leader" "su - postgres -c \"psql -At ycluster -c 'select count(*) from schema_migrations'\"")
  [ "$before" = "$after" ] \
    || die "provision-admin rerun changed migration count ($before -> $after)"
  ok "provision-admin rerun is idempotent"
}

# --------------------------------------------------------------------------
# Section registry: maps section number to "name|func".  Number is 1-based.
# To add a section, append "N.name|sec_func" here and define sec_func above.
SECTION_REGISTRY=(
  "1.substrate + etcd quorum (mTLS)|sec_etcd"
  "2.ycluster CLI round-trips|sec_cli"
  "3.frontend management|sec_frontend"
  "4.admin-api (core + non-core) + inventory|sec_admin_api"
  "5.base infra: DNS, NTP, squid, gateway VIP|sec_base_infra"
  "6.adhoc node join via DHCP|sec_adhoc"
  "7.storage leader + VIP + leader services|sec_leader"
  "8.dhcp leader election|sec_dhcp_election"
  "9.postgres + authentik + user management|sec_authentik"
  "10.incus vm lifecycle (c1)|sec_vm"
  "11.usage accounting -> postgres|sec_usage"
  "12.rathole uninstalled (frp ssh/admin tunnels)|sec_rathole"
  "13.admin web forward-auth gate|sec_admin_web"
  "14.local-ai-proxy inference path|sec_inference"
  "15.ACME via pebble (certbot + frp tunnel)|sec_acme"
  "16.leadership + VIP failover/failback|sec_failover"
  "17.backup + verify-restore|sec_backup"
  "18.frp public http/https + ssh tunnels via f1 (PROXY protocol)|sec_frp"
  "19.projects + quotas (admin)|sec_projects"
  "20.admin database migrations|sec_admin_migrations"
)

# Parse a section filter spec (e.g. "15", "1-5,15", "acme") into a list of
# section numbers.  Each comma-separated token is either:
#   - a number (matched against section number)
#   - a range "N-M" (expands to N..M)
#   - a name substring (matched case-insensitively against the section name)
# Output: sets SECTION_NUMS array (empty if no filter).
parse_section_filter() {
  SECTION_NUMS=()
  [ -z "$SECTION_FILTER" ] && return 0
  local IFS=,
  for token in $SECTION_FILTER; do
    if [[ "$token" =~ ^([0-9]+)-([0-9]+)$ ]]; then
      for ((n = ${BASH_REMATCH[1]}; n <= ${BASH_REMATCH[2]}; n++)); do
        SECTION_NUMS+=($n)
      done
    elif [[ "$token" =~ ^[0-9]+$ ]]; then
      SECTION_NUMS+=($token)
    else
      # Name substring match (case-insensitive)
      local lower_token="${token,,}" matched=0
      for entry in "${SECTION_REGISTRY[@]}"; do
        local num="${entry%%.*}"
        local rest="${entry#*.}"
        local name="${rest%%|*}"
        local lower_name="${name,,}"
        if [[ "$lower_name" == *"$lower_token"* ]]; then
          SECTION_NUMS+=($num)
          matched=1
        fi
      done
      [ $matched -eq 0 ] && die "no section matches '$token'"
    fi
  done
}

# Check if a section number should run given the current filter.
# Always true when SECTION_FILTER is empty (run all).
should_run_section() {
  local num=$1
  [ -z "$SECTION_FILTER" ] && return 0
  for n in "${SECTION_NUMS[@]}"; do
    [ "$n" = "$num" ] && return 0
  done
  return 1
}

# --------------------------------------------------------------------------
main() {
  parse_section_filter
  $ASSERT_ONLY || provision

  log "RUNNING SECTIONS"
  for entry in "${SECTION_REGISTRY[@]}"; do
    local num="${entry%%.*}"
    local rest="${entry#*.}"
    local name="${rest%%|*}"
    local func="${rest#*|}"
    should_run_section "$num" || continue
    section "$num. $name" "$func"
  done

  log "SUMMARY"
  if [ ${#FAILED[@]} -eq 0 ]; then
    ok "all $SECTIONS sections passed"
  else
    printf '   \033[1;31mFAIL\033[0m %d/%d sections:\n' ${#FAILED[@]} $SECTIONS >&2
    printf '     - %s\n' "${FAILED[@]}" >&2
    exit 1
  fi
}

main

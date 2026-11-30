# Cryptography inventory and lattice-break posture

## Status

**Accepted.** This doc records the cluster's cryptographic dependencies and the
standing decision that a break of the lattice hardness assumptions (ML-KEM,
ML-DSA, Falcon, NTRU/NTRU Prime, and the LWE/SVP family generally) requires
**no operational change**. Nothing in the trust path is lattice-only; the only
lattice primitive in active use is OpenSSH's hybrid key exchange, which stays
secure on its classical X25519 half.

It also sets the guardrail that keeps future algorithm changes hybrid rather
than lattice-only, and lists the triggers that would reopen the decision.

Scope: cluster access, control plane, data in transit, disk/volume encryption,
and service auth. Out of scope: TLS/SSH inside user VMs, application-level
encryption in user workloads, and the security of the external ACME/IdP
providers we consume.

## Assumption

"Lattice is broken" here means the hardness assumptions behind lattice-based
schemes no longer hold, while the classical assumptions — RSA, (EC)DLP,
X25519/Curve25519, Ed25519, AES, ChaCha20 — are intact. The question is then
narrow: does anything in the cluster depend on lattice hardness for
confidentiality, integrity, or authentication?

This is deliberately **not** the cryptographically-relevant-quantum-computer
case. A CRQC breaks the classical primitives too; that scenario is different
and is handled under "Triggers" below.

## Inventory

| Surface | Crypto in use | Defined by | Lattice? |
|---|---|---|---|
| SSH (operator, Ansible, node bootstrap) | Ed25519 user keys; distro-default host keys; KEX leads with `sntrup761x25519-sha512@openssh.com` (NTRU Prime + X25519 hybrid) | distro OpenSSH defaults; no SSH `KexAlgorithms`/`Ciphers` pin in the playbooks or bootstraps | Hybrid only |
| etcd mTLS (control plane) | RSA-4096 cluster CA (10y); RSA-2048 `etcd-core`/`etcd-client` leaves (1y); TLS 1.2+ with X25519/P-256 ECDHE; auth by client-cert possession | `config/ansible/setup-etcd-tls.yml`, `docs/operations/etcd.md` | No |
| Admin API and public web | TLS 1.2/1.3 on nginx, ECDHE (X25519/P-256), classical X.509 from the ACME CA | vhost templates under `config/ansible/admin` and `config/ansible/app`, `certbot-manager` | No |
| WireGuard overlay (`wg0`) | Curve25519, ChaCha20-Poly1305, BLAKE2s | `ycluster wg`, `docs/operations/wireguard.md` | No |
| Tang/Clevis NBDE and LUKS2 | Curve25519 ECDH for Tang pins; LUKS2 AES-XTS + Argon2id | `setup-secrets-volume.yml`, `user-rbd-manager.j2`, `docs/operations/disaster-recovery.md` | No |
| Ceph | CephX symmetric ticket auth | MicroCeph / distro defaults | No |
| Identity and package trust | Authentik OIDC/SAML signatures (RSA/ECDSA); apt Release signatures (RSA/Ed25519); source builds pinned by SHA-256 | app playbooks, `docs/operations/packages.md` | No |
| Ansible Vault | AES-256-CTR + HMAC-SHA256, passphrase-derived key | `config/ansible/ansible.cfg`, `docs/operations/ansible.md` | No |
| Go services (`local-ai-proxy`, `ids-forwarder`) | Go 1.24+ TLS clients offer `X25519MLKEM768` by default; where it is negotiated it is a hybrid group | service `go.mod`, `local-ai-proxy/etcdclient.go` | Hybrid only, never lattice-only |

Notes on the two entries that are not obviously classical:

- **SSH.** OpenSSH has listed `sntrup761x25519-sha512@openssh.com` first in its
  default KEX list since 9.0. It is a hybrid: the session key is derived from
  both the NTRU Prime and X25519 secrets, and the server is authenticated by an
  Ed25519/RSA host-key signature over the transcript. Breaking the lattice half
  alone reveals no session key; the X25519 half remains independently
  sufficient.
- **Go TLS.** Go 1.24 added `X25519MLKEM768` to the *client* defaults. Ubuntu
  24.04's packaged etcd build predates that support, so the etcd path negotiates
  X25519; a newer HTTPS peer could select the hybrid group. Either way the group
  is hybrid, not lattice-only.

There is no ML-KEM, ML-DSA, Falcon, or NTRU key anywhere in the PKI, no SSH CA,
and no lattice-based key or signature in the package, code, firmware, or
configuration trust paths.

## Decision

Under the assumption above the cluster needs **no key rotation, no certificate
reissue, no algorithm change, and no outage**. Specifically:

1. **Do not rotate keys or certificates.** A lattice break gives no advantage
   against RSA/ECDSA/Ed25519/X25519 material. Rotating the etcd CA, SSH host
   keys, WireGuard keys, or Tang keys would be churn with no security benefit.
2. **Do not disable the hybrids.** `sntrup761x25519` and `X25519MLKEM768` are
   defense-in-depth: each layer is independently sufficient. Removing one
   lowers the work factor for a later attack.
3. **Do not migrate trust anchors to ML-KEM or ML-DSA.** If a post-quantum
   migration was planned, it is on hold under this assumption. See "If PQ
   resistance is needed again".
4. **Treat implementation bugs as ordinary CVEs.** If "broken" means a flaw in
   a shipped implementation rather than the hardness assumption, that is a
   normal patch-and-hold path for the affected package, not a cluster re-key.

## Guardrail: hybrids only, never lattice-only

Under this assumption, a future lattice-only dependency is the only way the
conclusion changes. Keep these rules:

- Any SSH `KexAlgorithms` list that includes a PQ group must also include a
  classical exchange (`curve25519-sha256` or `ecdh-sha2-nistp*`). A
  classical-only list is acceptable, but loses the hedge.
- Any TLS group/curve list that includes a PQ group must also include X25519 or
  P-256. Never set `ssl_conf_command Groups` (nginx/OpenSSL) or Go
  `CurvePreferences` to a PQ-only value.
- Do not add ML-DSA/Falcon/ML-KEM keys as SSH CAs, X.509 issuers, firmware
  signers, or Git signing keys without a new review under this doc.
- Re-check defaults when the platform moves to newer releases. OpenSSH 10.x
  defaults to the hybrid `mlkem768x25519-sha256`; OpenSSL 3.5+ adds
  `X25519MLKEM768` to the default TLS groups; Go 1.24+ clients offer it. All
  of those are hybrid and acceptable. A "PQ-only" or "post-quantum FIPS"
  profile is not.

Read-only checks:

```bash
# Repo pins: every hit must keep a classical option alongside any PQ group
rg -n 'KexAlgorithms|Ciphers|ssl_ciphers|CurvePreferences|ssl_conf_command|ssl_ecdh_curve' \
  config dev

# Defaults/negotiation on a core node (sshd -T needs root)
sshd -T | grep -Ei '^(kexalgorithms|ciphers|hostkeyalgorithms|macs)'
openssl version
etcd --version | sed -n '1,4p'
nginx -v

# Go service TLS stack
go version -m /usr/local/bin/local-ai-proxy | sed -n '1,5p'
```

Per-host package versions are fleet state and belong in `ycluster-private`,
not here; this doc states platform baselines only.

## Triggers that reopen the decision

- **Implementation vulnerability in a hybrid/PQ code path** (OpenSSH sntrup,
  Go `crypto/tls`, OpenSSL, aws-lc-rs/rustls). Patch through the normal package
  path. If the hybrid path itself is the problem, disable it rather than the
  classical one: `KexAlgorithms -sntrup761x25519-sha512@openssh.com` and Go
  `CurvePreferences: {tls.X25519, tls.CurveP256}`. Record the change in
  `NOTES.md`/the private repo and remove it once patched.
- **A distro, FIPS, or compliance profile forces PQ-only.** That is the first
  genuine lattice-only dependency; do not adopt it. Keep the classical
  fallback or defer the upgrade.
- **CRQC becomes credible.** This doc's "classical intact" premise is gone.
  The SSH hybrid is then the only PQ hedge in the stack, and no lattice
  replacement remains. The levers are exposure and retention: shorten the
  lifetime of credentials and recorded traffic, keep secrets out of long-lived
  stores, segment, and plan non-lattice PQ for the surfaces that need
  long-term integrity or confidentiality.
- **A new PQC scheme is adopted** (in TLS, SSH, or a signing chain). It must be
  hybrid with a classical primitive, and reviewed here first.

## If PQ resistance is needed again

Under a broken-lattice assumption the surviving public-key families are:

- **Signatures:** SLH-DSA (FIPS 205, hash-based). Large signatures, fine for
  firmware, code, CA, and long-lived documents; poor fit for high-volume TLS.
- **KEM:** code-based schemes (Classic McEliece, HQC). Large public keys, poor
  fit for TLS; usable for long-lived key transport.
- **Symmetric:** AES-256 and ChaCha20 keep their margin (Grover only halves
  it); no change needed.

Lattice schemes are out by assumption; SIKE is separately broken, and isogeny
signatures are immature. None of this is deployed today, and adopting any of it
is a design change, not a package upgrade.

## References

- `docs/operations/etcd.md` — mTLS layout, phases, cert rotation.
- `docs/operations/wireguard.md` — Curve25519 peer keys and overlay.
- `docs/operations/disaster-recovery.md` — Tang/Clevis/LUKS unlock chain.
- `docs/design/etcd-access-hardening.md` — why cert possession, not source IP.
- `docs/operations/packages.md` — apt/source-build trust path.

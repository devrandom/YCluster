#!/usr/bin/env python3
"""Provision usage_stats database, user, and table on the PostgreSQL leader."""
import subprocess
import sys

from ycluster.common.etcd_utils import get_etcd_client


def get_password():
    client = get_etcd_client()
    result = client.get('/cluster/config/usage_stats/db-password')
    if result[0] is None:
        raise Exception('Password not found in etcd at /cluster/config/usage_stats/db-password')
    return result[0].decode()


def psql(cmd, db=None, check=False):
    # SQL arrives via stdin so it never touches a shell command line (no
    # quoting surface, not visible in ps). ON_ERROR_STOP keeps the return
    # code meaningful: without it psql exits 0 even when a statement fails.
    db_args = ['-d', db] if db else []
    result = subprocess.run(
        ['su', '-', 'postgres', '-c',
         'psql -v ON_ERROR_STOP=1 ' + ' '.join(db_args)],
        input=cmd, capture_output=True, text=True
    )
    if result.returncode != 0:
        ignored = any(e in result.stderr for e in ('already exists', 'already has', 'does not exist'))
        if not ignored:
            print(f"psql failed: {result.stderr}", file=sys.stderr)
            if check:
                sys.exit(1)
    return result


def main():
    password = get_password()

    # SQL-literal escape: a quote in the password must not break (or
    # truncate) the statement.
    pw_literal = password.replace("'", "''")
    psql(f"CREATE USER usage_stats WITH PASSWORD '{pw_literal}';")
    # CREATE USER fails if the user exists (from a previous leader).  Always
    # ALTER to sync the password with etcd — the user is shared via RBD, so
    # a stale password on a new leader breaks collect-vm-stats auth.
    psql(f"ALTER USER usage_stats WITH PASSWORD '{pw_literal}';")
    psql("CREATE DATABASE usage_stats OWNER usage_stats;")

    psql("""CREATE TABLE IF NOT EXISTS model_usage (
        id BIGSERIAL PRIMARY KEY,
        period_start TIMESTAMPTZ NOT NULL,
        period_end TIMESTAMPTZ NOT NULL,
        user_id TEXT NOT NULL,
        model TEXT NOT NULL,
        request_count BIGINT NOT NULL DEFAULT 0,
        total_duration_ms BIGINT NOT NULL DEFAULT 0,
        total_bytes_out BIGINT NOT NULL DEFAULT 0,
        UNIQUE(period_start, period_end, user_id, model)
    );""", db='usage_stats', check=True)

    # Token accounting columns (see docs/design/inference-token-accounting.md).
    # Kept additive so existing rows remain valid with zero coverage.
    psql("""ALTER TABLE model_usage
        ADD COLUMN IF NOT EXISTS accounting_requests BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS usage_reported_requests BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS usage_missing_requests BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS input_tokens BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS cached_input_tokens BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS cached_input_reported_requests BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS output_tokens BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS reasoning_output_tokens BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS reasoning_reported_requests BIGINT NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS retry_attempts BIGINT NOT NULL DEFAULT 0;""",
         db='usage_stats', check=True)

    psql("""CREATE TABLE IF NOT EXISTS inference_usage_events (
        request_id TEXT PRIMARY KEY,
        ts TIMESTAMPTZ NOT NULL,
        user_id TEXT NOT NULL,
        model TEXT NOT NULL,
        backend TEXT,
        backend_kind TEXT,
        endpoint TEXT,
        stream BOOLEAN NOT NULL DEFAULT FALSE,
        status INT,
        outcome TEXT,
        eligible BOOLEAN NOT NULL DEFAULT FALSE,
        attempts INT NOT NULL DEFAULT 1,
        duration_ms BIGINT NOT NULL DEFAULT 0,
        bytes_out BIGINT NOT NULL DEFAULT 0,
        usage_source TEXT NOT NULL,
        missing_reason TEXT,
        input_tokens BIGINT,
        cached_input_tokens BIGINT,
        output_tokens BIGINT,
        reasoning_output_tokens BIGINT,
        total_tokens BIGINT,
        recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    );""", db='usage_stats', check=True)
    psql("""CREATE INDEX IF NOT EXISTS inference_usage_events_ts_idx
            ON inference_usage_events (ts);""", db='usage_stats', check=True)
    psql("""CREATE INDEX IF NOT EXISTS inference_usage_events_user_ts_idx
            ON inference_usage_events (user_id, ts);""", db='usage_stats', check=True)

    # VM usage accounting (see docs/design/vm-usage-scheduling-accounts.md):
    # vm_events is the billing-authoritative lifecycle log (drained from the
    # etcd queue; etcd_key UNIQUE makes the drain exactly-once); vm_samples
    # is the periodic observation of actual incus state (cross-check).
    psql("""CREATE TABLE IF NOT EXISTS vm_events (
        id BIGSERIAL PRIMARY KEY,
        ts TIMESTAMPTZ NOT NULL,
        vm TEXT NOT NULL,
        host TEXT,
        event TEXT NOT NULL,
        owner TEXT,
        gpus INT,
        initiator TEXT,
        billable BOOLEAN NOT NULL DEFAULT FALSE,
        etcd_key TEXT UNIQUE
    );""", db='usage_stats', check=True)
    psql("CREATE INDEX IF NOT EXISTS vm_events_ts_idx ON vm_events (ts);",
         db='usage_stats', check=True)

    psql("""CREATE TABLE IF NOT EXISTS vm_samples (
        id BIGSERIAL PRIMARY KEY,
        ts TIMESTAMPTZ NOT NULL,
        vm TEXT NOT NULL,
        host TEXT,
        owner TEXT,
        gpus INT,
        state TEXT,
        interval_s INT NOT NULL
    );""", db='usage_stats', check=True)
    psql("CREATE INDEX IF NOT EXISTS vm_samples_ts_idx ON vm_samples (ts);",
         db='usage_stats', check=True)
    # Snapshot ingestion re-reads the same per-host snapshot until the next
    # sampler tick overwrites it — the unique key makes that idempotent.
    psql("""CREATE UNIQUE INDEX IF NOT EXISTS vm_samples_vm_host_ts_idx
            ON vm_samples (vm, host, ts);""", db='usage_stats', check=True)

    psql("GRANT ALL PRIVILEGES ON DATABASE usage_stats TO usage_stats;", check=True)
    psql("GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO usage_stats;", db='usage_stats', check=True)
    psql("GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO usage_stats;", db='usage_stats', check=True)

    hba_path = '/etc/postgresql/16/main/pg_hba.conf'
    with open(hba_path) as f:
        content = f.read()
    for entry in (
        'host    usage_stats    usage_stats    10.0.0.0/24    scram-sha-256',
        'host    usage_stats    usage_stats    127.0.0.1/32    scram-sha-256',
    ):
        if entry not in content:
            with open(hba_path, 'a') as f:
                f.write('\n' + entry + '\n')
    if 'host    usage_stats' in content:
        subprocess.run(['systemctl', 'reload', 'postgresql@16-main'], capture_output=True)

    print('usage_stats provisioning complete')


if __name__ == '__main__':
    main()

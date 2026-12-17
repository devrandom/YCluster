#!/usr/bin/env python3
"""
Collect local-ai-proxy request logs and aggregate into usage_stats.

Runs every 30 seconds via systemd timer on each storage host. On each run:
1. Reads this host's cursor from etcd (falling back to the legacy global
   cursor once during rollout, else the last 5 minutes)
2. Fetches this host's journald request logs since that timestamp
3. Persists new-format records idempotently in usage_stats.inference_usage_events
4. Adds only newly inserted events into five-minute usage_stats.model_usage buckets
5. Keeps the legacy additive path for old log lines without request_id
6. Writes the latest log timestamp back to this host's cursor
"""

import datetime
import json
import os
import socket
import subprocess
import time

import psycopg2
from ycluster.common.etcd_utils import get_etcd_client


ETCD_KEY = "/cluster/stats/model_usage/last_processed_log_time"
ETCD_CREDS_KEY = "/cluster/config/usage_stats/db-password"
JOURNAL_SINCE_DELTA = datetime.timedelta(minutes=5)
BUCKET_MINUTES = 5
DB_HOST_ENV = "USAGE_STATS_DB_HOST"

TOKEN_FIELDS = (
    "input_tokens",
    "cached_input_tokens",
    "output_tokens",
    "reasoning_output_tokens",
    "total_tokens",
)


def host_cursor_key(host=None):
    host = host or socket.gethostname()
    return f"{ETCD_KEY}/{host}"


def get_last_log_time(client, key=ETCD_KEY):
    try:
        result = client.get(key)
        if result and result[0] is not None:
            return float(result[0])
    except Exception:
        pass
    return None


def set_last_log_time(client, ts, key=ETCD_KEY):
    client.put(key, str(ts))


def floor_bucket(ts: float) -> float:
    dt = datetime.datetime.fromtimestamp(ts, tz=datetime.timezone.utc)
    floored = dt.replace(
        minute=(dt.minute // BUCKET_MINUTES) * BUCKET_MINUTES,
        second=0,
        microsecond=0,
    )
    return floored.timestamp()


def fetch_journal_logs(since_ts: float):
    since_dt = datetime.datetime.fromtimestamp(since_ts, tz=datetime.timezone.utc).strftime("%Y-%m-%d %H:%M:%S")
    cmd = [
        "journalctl",
        "-u", "local-ai-proxy",
        "-S", since_dt,
        "--output=json",
        "--no-pager",
    ]
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    assert proc.stdout is not None
    entries = []
    for line in proc.stdout:
        log = _request_log_from_json(line)
        if log:
            entries.append(log)
    proc.wait()
    return entries


def _request_log_from_json(raw_line):
    """Decode one journal line and return request logs, or None."""
    line = raw_line.decode("utf-8", errors="replace").strip()
    if not line:
        return None
    try:
        entry = json.loads(line)
    except json.JSONDecodeError:
        return None
    try:
        log = json.loads(entry.get("MESSAGE", ""))
    except json.JSONDecodeError:
        return None
    return log if log.get("msg") == "request" else None


def _parse_entry_timestamp(entry):
    """Return the entry timestamp as a float, or None when missing/invalid."""
    ts_str = entry.get("time", "")
    if not ts_str:
        return None
    try:
        dt = datetime.datetime.fromisoformat(ts_str.replace("Z", "+00:00"))
        return dt.timestamp()
    except Exception:
        return None


def _bucket_entry(buckets, entry, ts):
    """Accumulate one legacy log entry into its time/user/model bucket."""
    user = entry.get("user", "") or ""
    model = entry.get("model", "") or ""
    duration_ms = entry.get("duration_ms", 0) or 0
    bytes_out = entry.get("bytes_out", 0) or 0

    period_start = floor_bucket(ts)
    period_end = period_start + BUCKET_MINUTES * 60

    key = (period_start, period_end, user, model)
    if key not in buckets:
        buckets[key] = {"request_count": 0, "total_duration_ms": 0, "total_bytes_out": 0}
    buckets[key]["request_count"] += 1
    buckets[key]["total_duration_ms"] += duration_ms
    buckets[key]["total_bytes_out"] += bytes_out


def aggregate_logs(entries):
    """Group legacy log entries into time/user/model buckets for the usage DB."""
    buckets = {}
    for entry in entries:
        model = entry.get("model", "") or ""
        if not model:
            continue
        ts = _parse_entry_timestamp(entry)
        if ts is None:
            continue
        _bucket_entry(buckets, entry, ts)
    return list(buckets.items())


def _nonneg_int(value):
    if isinstance(value, bool) or not isinstance(value, int) or value < 0:
        return None
    return value


def _optional_str(value):
    return value if isinstance(value, str) and value else None


def _empty_accounting():
    return {
        "eligible": False,
        "usage_source": "not_applicable",
        "missing_reason": None,
        **{field: None for field in TOKEN_FIELDS},
    }


def _parse_token_accounting(entry):
    """Normalize the proxy's token_accounting block with explicit unknowns."""
    block = entry.get("token_accounting")
    if not isinstance(block, dict):
        return _empty_accounting()
    source = block.get("source") if isinstance(block.get("source"), str) else ""
    eligible = block.get("eligible") is True or (
        block.get("eligible") is None and source in ("backend", "missing")
    )
    if not eligible:
        return _empty_accounting()
    if source not in ("backend", "missing"):
        source = "missing"
    tokens = {field: _nonneg_int(block.get(field)) for field in TOKEN_FIELDS}
    if source == "backend" and (
            tokens["input_tokens"] is None or tokens["output_tokens"] is None):
        source = "missing"
    if source != "backend":
        tokens = {field: None for field in TOKEN_FIELDS}
    return {
        "eligible": True,
        "usage_source": source,
        "missing_reason": _optional_str(block.get("missing_reason")) if source == "missing" else None,
        **tokens,
    }


def build_event(entry):
    """Build a raw inference_usage_events row dict from one request log line."""
    request_id = entry.get("request_id")
    model = entry.get("model")
    if not isinstance(request_id, str) or not request_id:
        return None
    if not isinstance(model, str) or not model:
        return None
    ts = _parse_entry_timestamp(entry)
    if ts is None:
        return None
    accounting = _parse_token_accounting(entry)
    return {
        "request_id": request_id,
        "ts": ts,
        "user_id": entry.get("user", "") or "",
        "model": model,
        "backend": _optional_str(entry.get("backend")),
        "backend_kind": _optional_str(entry.get("backend_kind")),
        "endpoint": _optional_str(entry.get("endpoint")),
        "stream": entry.get("stream") is True,
        "status": _nonneg_int(entry.get("status")),
        "outcome": _optional_str(entry.get("outcome")),
        "eligible": accounting["eligible"],
        "attempts": _nonneg_int(entry.get("attempts")) or 0,
        "duration_ms": _nonneg_int(entry.get("duration_ms")) or 0,
        "bytes_out": _nonneg_int(entry.get("bytes_out")) or 0,
        "usage_source": accounting["usage_source"],
        "missing_reason": accounting["missing_reason"],
        **{field: accounting[field] for field in TOKEN_FIELDS},
    }


def _empty_event_bucket():
    return {
        "request_count": 0,
        "total_duration_ms": 0,
        "total_bytes_out": 0,
        "accounting_requests": 0,
        "usage_reported_requests": 0,
        "usage_missing_requests": 0,
        "input_tokens": 0,
        "cached_input_tokens": 0,
        "cached_input_reported_requests": 0,
        "output_tokens": 0,
        "reasoning_output_tokens": 0,
        "reasoning_reported_requests": 0,
        "retry_attempts": 0,
    }


def bucket_events(events):
    """Aggregate new-format raw events into five-minute usage buckets."""
    buckets = {}
    for event in events:
        period_start = floor_bucket(event["ts"])
        period_end = period_start + BUCKET_MINUTES * 60
        key = (period_start, period_end, event["user_id"], event["model"])
        stats = buckets.setdefault(key, _empty_event_bucket())

        stats["request_count"] += 1
        stats["total_duration_ms"] += event["duration_ms"]
        stats["total_bytes_out"] += event["bytes_out"]
        stats["retry_attempts"] += max(event["attempts"] - 1, 0)
        if not event["eligible"]:
            continue

        stats["accounting_requests"] += 1
        if event["usage_source"] == "backend":
            stats["usage_reported_requests"] += 1
            stats["input_tokens"] += event["input_tokens"] or 0
            stats["output_tokens"] += event["output_tokens"] or 0
            if event["cached_input_tokens"] is not None:
                stats["cached_input_tokens"] += event["cached_input_tokens"]
                stats["cached_input_reported_requests"] += 1
            if event["reasoning_output_tokens"] is not None:
                stats["reasoning_output_tokens"] += event["reasoning_output_tokens"]
                stats["reasoning_reported_requests"] += 1
        else:
            stats["usage_missing_requests"] += 1
    return list(buckets.items())


INSERT_EVENT_SQL = """
    INSERT INTO inference_usage_events (
        request_id, ts, user_id, model, backend, backend_kind, endpoint,
        stream, status, outcome, eligible, attempts, duration_ms, bytes_out,
        usage_source, missing_reason, input_tokens, cached_input_tokens,
        output_tokens, reasoning_output_tokens, total_tokens
    ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)
    ON CONFLICT (request_id) DO NOTHING
    RETURNING request_id
"""


def insert_events(cur, events):
    """Insert raw events, returning only rows that were actually inserted."""
    inserted = []
    for event in events:
        cur.execute(INSERT_EVENT_SQL, (
            event["request_id"],
            datetime.datetime.fromtimestamp(event["ts"], tz=datetime.timezone.utc),
            event["user_id"],
            event["model"],
            event["backend"],
            event["backend_kind"],
            event["endpoint"],
            event["stream"],
            event["status"],
            event["outcome"],
            event["eligible"],
            event["attempts"],
            event["duration_ms"],
            event["bytes_out"],
            event["usage_source"],
            event["missing_reason"],
            event["input_tokens"],
            event["cached_input_tokens"],
            event["output_tokens"],
            event["reasoning_output_tokens"],
            event["total_tokens"],
        ))
        if cur.fetchone() is not None:
            inserted.append(event)
    return inserted


UPSERT_EVENT_BUCKETS_SQL = """
    INSERT INTO model_usage (
        period_start, period_end, user_id, model,
        request_count, total_duration_ms, total_bytes_out,
        accounting_requests, usage_reported_requests, usage_missing_requests,
        input_tokens, cached_input_tokens, cached_input_reported_requests,
        output_tokens, reasoning_output_tokens, reasoning_reported_requests,
        retry_attempts
    ) VALUES (
        %s, %s, %s, %s,
        %s, %s, %s,
        %s, %s, %s,
        %s, %s, %s,
        %s, %s, %s,
        %s
    )
    ON CONFLICT (period_start, period_end, user_id, model)
    DO UPDATE SET
        request_count = model_usage.request_count + EXCLUDED.request_count,
        total_duration_ms = model_usage.total_duration_ms + EXCLUDED.total_duration_ms,
        total_bytes_out = model_usage.total_bytes_out + EXCLUDED.total_bytes_out,
        accounting_requests = model_usage.accounting_requests + EXCLUDED.accounting_requests,
        usage_reported_requests = model_usage.usage_reported_requests + EXCLUDED.usage_reported_requests,
        usage_missing_requests = model_usage.usage_missing_requests + EXCLUDED.usage_missing_requests,
        input_tokens = model_usage.input_tokens + EXCLUDED.input_tokens,
        cached_input_tokens = model_usage.cached_input_tokens + EXCLUDED.cached_input_tokens,
        cached_input_reported_requests = model_usage.cached_input_reported_requests + EXCLUDED.cached_input_reported_requests,
        output_tokens = model_usage.output_tokens + EXCLUDED.output_tokens,
        reasoning_output_tokens = model_usage.reasoning_output_tokens + EXCLUDED.reasoning_output_tokens,
        reasoning_reported_requests = model_usage.reasoning_reported_requests + EXCLUDED.reasoning_reported_requests,
        retry_attempts = model_usage.retry_attempts + EXCLUDED.retry_attempts
"""


def upsert_event_buckets(cur, buckets):
    for (period_start, period_end, user, model), stats in buckets:
        cur.execute(UPSERT_EVENT_BUCKETS_SQL, (
            datetime.datetime.fromtimestamp(period_start, tz=datetime.timezone.utc),
            datetime.datetime.fromtimestamp(period_end, tz=datetime.timezone.utc),
            user, model,
            stats["request_count"], stats["total_duration_ms"], stats["total_bytes_out"],
            stats["accounting_requests"], stats["usage_reported_requests"], stats["usage_missing_requests"],
            stats["input_tokens"], stats["cached_input_tokens"], stats["cached_input_reported_requests"],
            stats["output_tokens"], stats["reasoning_output_tokens"], stats["reasoning_reported_requests"],
            stats["retry_attempts"],
        ))


UPSERT_LEGACY_BUCKETS_SQL = """
    INSERT INTO model_usage (period_start, period_end, user_id, model, request_count, total_duration_ms, total_bytes_out)
    VALUES (%s, %s, %s, %s, %s, %s, %s)
    ON CONFLICT (period_start, period_end, user_id, model)
    DO UPDATE SET
        request_count = model_usage.request_count + EXCLUDED.request_count,
        total_duration_ms = model_usage.total_duration_ms + EXCLUDED.total_duration_ms,
        total_bytes_out = model_usage.total_bytes_out + EXCLUDED.total_bytes_out
"""


def upsert_legacy_buckets(cur, buckets):
    for (period_start, period_end, user, model), stats in buckets:
        cur.execute(UPSERT_LEGACY_BUCKETS_SQL, (
            datetime.datetime.fromtimestamp(period_start, tz=datetime.timezone.utc),
            datetime.datetime.fromtimestamp(period_end, tz=datetime.timezone.utc),
            user, model,
            stats["request_count"], stats["total_duration_ms"], stats["total_bytes_out"],
        ))


def connect_db(password):
    return psycopg2.connect(
        host=os.environ.get(DB_HOST_ENV, "localhost"),
        database="usage_stats",
        user="usage_stats",
        password=password,
    )


def upsert_to_db(buckets, password):
    """Compatibility wrapper for the legacy aggregate-only path."""
    conn = connect_db(password)
    with conn:
        with conn.cursor() as cur:
            upsert_legacy_buckets(cur, buckets)
    conn.close()


def main():
    client = get_etcd_client()
    cursor_key = host_cursor_key()
    last_log_time = get_last_log_time(client, cursor_key)
    if last_log_time is None:
        # One-time upgrade path: the old global cursor was owned by the leader.
        last_log_time = get_last_log_time(client, ETCD_KEY)
    if last_log_time is None:
        last_log_time = time.time() - JOURNAL_SINCE_DELTA.total_seconds()

    entries = fetch_journal_logs(last_log_time)
    if not entries:
        return

    new_events = []
    legacy_entries = []
    for entry in entries:
        if entry.get("request_id"):
            event = build_event(entry)
            if event is not None:
                new_events.append(event)
        else:
            legacy_entries.append(entry)

    if new_events or legacy_entries:
        password_value = client.get(ETCD_CREDS_KEY)[0]
        if password_value is None:
            return
        conn = connect_db(password_value.decode())
        with conn:
            with conn.cursor() as cur:
                inserted = insert_events(cur, new_events)
                if inserted:
                    upsert_event_buckets(cur, bucket_events(inserted))
                legacy_buckets = aggregate_logs(legacy_entries)
                if legacy_buckets:
                    upsert_legacy_buckets(cur, legacy_buckets)
        conn.close()

    timestamps = [_parse_entry_timestamp(e) for e in entries]
    timestamps = [ts for ts in timestamps if ts is not None]
    if timestamps:
        set_last_log_time(client, max(timestamps), cursor_key)


if __name__ == "__main__":
    main()

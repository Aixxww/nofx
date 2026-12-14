#!/usr/bin/env python3
"""
scripts/verdict_1216_audit.py — Read-Only Offline 12-16 Virgin-Window Verdict Re-Grader
& Window/Coverage/Statistical Audit Harness (Phase 0 Task P0-T2).

Remediates offline verdict biases without touching live runtime containers or mutating
any SQLite database page:
  1. Strict Read-Only DB Access:
     - Opens backup SQLite file via `sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)`
       and asserts `PRAGMA query_only = ON;`.
     - Refuses to open live `/app/data/data.db` or `.../data/data.db` paths by default
       (`MaxOpenConns(1)` lock safety).
     - Verifies DB file mtime, byte size, and SHA-256 are bit-identical before and after execution.
  2. Causal Feature Replay & Live Shadow Reconciliation (MF-05):
     - Replays `[2026-12-10 06:00:00 UTC, 2026-12-16 06:00:00 UTC)` with strict causal
       closed-bucket cutoff `ts + 300 <= eval_hour_unix` (eliminating the `ts == eval_hour_unix`
       `[HH:00, HH:05)` 5m lookahead in `p47_screen.py` / `h1_shadow.py`) across exact 48-bucket
       `[eval_hour_unix - 14400, eval_hour_unix)` windows.
     - Emits side-by-side tables for:
         (a) Full `12-10 06:00 -> 12-16 06:00` causal 48-bucket replay;
         (b) `pre-12-11` (`pool` Top-50) vs `post-12-11` (`shadow`/`decoupled` `$10M+`) sub-windows;
         (c) Live `bucket_shadow_signals` (`12-12 07:45 UTC+`, `45-47` buckets), listing every
             discrepancy row and its exact boundary cause.
  3. Corrected 1m Path, Friction & Funding Re-Grader (MF-02):
     - Requires signal maturity `now_unix >= eval_hour_unix + 12*3600 + 12*60` (`t0 + 12h12m`)
       and filters 1m klines strictly to closed bars (`open_time_ms + 60_000 <= max_closed_ms`).
     - Enforces `>= 648 / 720` (`90%`) 1m bar completeness on both Taker `[t0, t0+12h)` and
       filled Maker `[t_fill, t_fill+12h)` tracks (unless SL already triggered prior to a later gap;
       flags `< 648` non-SL bars as `incomplete_bars` separately).
     - Anchors primary Taker entry and Maker `-5022` `wouldCross` to `Open(HH:00:00)` (plus
       `Open(HH:01:00)` latency sensitivity and stored `entry_ref_price` comparison), charges
       `15.0 bps` (`0.0015`) round-trip Taker friction and `9.5 bps` (`0.00095`: `2 bps` VIP-0
       Maker GTX entry + `5 bps` VIP-0 Taker Market exit + `2.5 bps` exit slippage) + `7.0 bps`
       ex-slippage sensitivity on the Maker track, and subtracts realized hold-period funding
       `funding_r` across all settled funding timestamps in `(t_entry, t_exit]`.
  4. Raw-DB Coverage & Statistical Inference Audit (MF-03, MF-41(4), D-F03):
     - Audits `bucket_hourly_telemetry` continuity (`COUNT(DISTINCT eval_hour_unix)` gap check).
     - Computes true raw-DB `B2`/`B5` (and `B1`/`B3`) readiness (`OI + dOI + LS + flow` across
       all `$10M+`/`$20M+` symbols), explicitly excluding
       `eval_hour_unix < flow_align_oi_cutover_unix + 6*3600` from `B2`/`B3`/`B5` full-universe
       OOS denominators.
     - Computes 12h block-cluster `SE_block` (`eval_hour_unix // 43200`), 24h block-cluster +
       lag-1 adjacent-block covariance sensitivity (`SE_block_lag1`), timestamp-matched
       randomization null (`B = 2,000`), `DSR(M_total >= 15, n_eff)`, and BTC 4h regime diversity
       (`>= 2` regimes, `>= 15` non-modal triggers).
"""
from __future__ import annotations

import argparse
import bisect
import datetime as dt
import hashlib
import json
import math
import os
import random
import sqlite3
import statistics
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from collections import defaultdict
from dataclasses import dataclass, field
from typing import Any, Iterable, Sequence

try:
    from scipy import stats as _scipy_stats  # type: ignore
except Exception:  # pragma: no cover - pure stdlib fallback always available
    _scipy_stats = None

UTC = dt.timezone.utc

# ==============================================================================
# Protocol & Audit Constants (Locked Pre-Registration + Audit Remediation)
# ==============================================================================

BUCKET_B1 = "p47_h1"
BUCKET_B2 = "p47_h5"
BUCKET_B3 = "b3_overhang_short"
BUCKET_B5 = "b5_oi_flush"
ALL_BUCKETS = (BUCKET_B1, BUCKET_B2, BUCKET_B3, BUCKET_B5)

# Default Virgin Window: [2026-12-10 06:00:00 UTC, 2026-12-16 06:00:00 UTC)
DEFAULT_VIRGIN_START_UNIX = 1796882400  # 2026-12-10T06:00:00Z
DEFAULT_VIRGIN_END_UNIX = 1797400800    # 2026-12-16T06:00:00Z
DEFAULT_SUBWINDOW_1211_UNIX = 1796947200  # 2026-12-11T00:00:00Z (pre-12-11 vs post-12-11)
DEFAULT_LIVE_SHADOW_BOOT_UNIX = 1797061500  # 2026-12-12T07:45:00Z (first eval 08:00:00Z)

# Flow & Snapshot Timing Constants
FLOW_BUCKET_SEC = 300            # 5-minute flow bucket width
FLOW_WINDOW_4H_SEC = 4 * 3600    # 14,400s = 48 x 5m buckets
FLOW_WINDOW_1H_SEC = 3600        # 3,600s = 12 x 5m buckets
MAX_SNAP_STALE_SEC = 600         # 10m snapshot staleness
MAX_HIST_SNAP_STALE_SEC = 900    # 15m historical snapshot staleness
MAX_LS_STALE_SEC = 7200          # 2h LS ratio staleness
COOLDOWN_12H_SEC = 12 * 3600     # 12h per-(symbol, direction) non-overlap

# Locked B1 (p47_h1) Parameters
B1_MIN_QV_USD = 10_000_000.0
B1_LS_DIV_MIN = 0.30
B1_LONG_FUNDING_MAX = 0.0
B1_SHORT_FUNDING_MIN = 0.0002
B1_MIN_FLOW_BUCKETS_4H = 36
B1_ATR_PERIOD = 14
B1_STOP_ATR_MULT = 2.0

# B2 / B3 / B5 Raw-DB Coverage Constants
B2_MIN_QV_USD = 10_000_000.0
B2_MIN_FLOW_BUCKETS_4H = 36
B2_ATR_COMP_MAX = 0.80
B2_RANGE24_ATR56_MAX = 3.8
B2_OI_LOOKBACK_SEC = 6 * 3600

B3_MIN_QV_USD = 10_000_000.0
B3_MIN_OI_VAL_USD = 5_000_000.0
B3_MIN_FLOW_BUCKETS_4H = 36
B3_OI_LOOKBACK_SEC = 4 * 3600

B5_MIN_QV_USD = 20_000_000.0
B5_MIN_OI_VAL_USD = 8_000_000.0
B5_MIN_FLOW_BUCKETS_1H = 10
B5_DISP_ATR_MIN = 2.5
B5_LOOKBACK_SEC = 4 * 3600

OI_CUTOVER_WARMUP_SEC = 6 * 3600  # Exclude eval_hour_unix < cutover + 6h for B2/B3/B5

# Corrected 1m Re-Grader Constants (MF-02)
DEFAULT_HOLD_HOURS = 12.0
MAKER_FILL_WINDOW_MINS = 10
POST_CLOSE_PROPAGATION_BUFFER_MINS = 2
MATURITY_BUFFER_SEC = (MAKER_FILL_WINDOW_MINS + POST_CLOSE_PROPAGATION_BUFFER_MINS) * 60  # 12m
MATURITY_TOTAL_12H_SEC = 12 * 3600 + MATURITY_BUFFER_SEC  # 12h12m = 43,920s
ONE_MIN_MS = 60_000
ONE_MIN_SEC = 60
EXPECTED_BARS_12H = 720
MIN_COMPLETE_BARS_12H = 648  # 90% of 720
BAR_COMPLETENESS_RATIO = 0.90

TAKER_ROUND_TRIP_FEE = 0.0015        # 15.0 bps
MAKER_ROUND_TRIP_FEE_9_5BPS = 0.00095  # 9.5 bps (2 bps Maker GTX + 5 bps Taker exit + 2.5 bps exit slip)
MAKER_ROUND_TRIP_FEE_7_0BPS = 0.00070  # 7.0 bps ex-slippage sensitivity
MAKER_ROUND_TRIP_FEE_LEGACY_5BPS = 0.00050  # 5.0 bps legacy BucketShadowService comparison

# Statistical Inference Constants (MF-41(4))
EULER_GAMMA = 0.5772156649015329
MIN_DSR_TRIALS_M = 15
DEFAULT_RANDOMIZATION_DRAWS = 2000
MIN_BTC_REGIMES_REQUIRED = 2
MIN_NON_MODAL_REGIME_TRIGGERS = 15

FAPI_BASE_URL = "https://fapi.binance.com"
STD_NORM = statistics.NormalDist(0.0, 1.0)


# ==============================================================================
# Timestamp & Numeric Utilities
# ==============================================================================

_ISO_TS_CACHE: dict[str, float] = {}


def parse_iso_timestamp(raw: str | int | float) -> float:
    """Fast cached parser for SQLite ISO-8601 datetime strings (nanosecond-safe, UTC)."""
    if isinstance(raw, (int, float)):
        return float(raw)
    s = raw.strip()
    cached = _ISO_TS_CACHE.get(s)
    if cached is not None:
        return cached
    norm = s.replace("Z", "+00:00")
    if " " in norm and "T" not in norm:
        norm = norm.replace(" ", "T", 1)
    if "." in norm:
        head, tail = norm.split(".", 1)
        tz_sep = "+" if "+" in tail else ("-" if "-" in tail else "")
        if tz_sep:
            frac, tz = tail.split(tz_sep, 1)
            norm = f"{head}.{frac[:6]}{tz_sep}{tz}"
        else:
            norm = f"{head}.{tail[:6]}+00:00"
    elif "+" not in norm[10:] and "-" not in norm[10:]:
        norm = f"{norm}+00:00"
    dt_obj = dt.datetime.fromisoformat(norm)
    if dt_obj.tzinfo is None:
        dt_obj = dt_obj.replace(tzinfo=UTC)
    ts_val = dt_obj.timestamp()
    if len(_ISO_TS_CACHE) < 200_000:
        _ISO_TS_CACHE[s] = ts_val
    return ts_val


def parse_cli_time_to_unix(val: str) -> int:
    """Parses either an integer Unix timestamp or an ISO-8601 UTC string into Unix seconds."""
    s = val.strip()
    if s.isdigit() or (s.startswith("-") and s[1:].isdigit()):
        return int(s)
    return int(round(parse_iso_timestamp(s)))


def fmt_utc(ts_unix: int | float | None) -> str:
    if ts_unix is None:
        return "N/A"
    return dt.datetime.fromtimestamp(float(ts_unix), tz=UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def _is_finite(v: float | int | None) -> bool:
    return v is not None and math.isfinite(float(v))


def _is_finite_pos(v: float | int | None) -> bool:
    return v is not None and math.isfinite(float(v)) and float(v) > 0.0


# ==============================================================================
# 1. Strict Read-Only SQLite Access & File Immutability Verification
# ==============================================================================

def is_live_production_db_path(db_path: str) -> bool:
    """
    Detects live production `/app/data/data.db` or `<repo>/data/data.db` paths so
    offline verdict tooling can never contend with `MaxOpenConns(1)` on a running container.
    Backup files (e.g. `data_20261216T181500Z.db`, `data.db.bak-*`) return False.
    """
    abs_norm = os.path.abspath(db_path).replace("\\", "/")
    base = os.path.basename(abs_norm)
    parent = os.path.basename(os.path.dirname(abs_norm))
    if abs_norm in ("/app/data/data.db", "/root/nofx/data/data.db"):
        return True
    if base == "data.db" and parent == "data":
        return True
    return False


def open_readonly_db(db_path: str, allow_live_db: bool = False) -> sqlite3.Connection:
    """
    Opens a SQLite database strictly in read-only URI mode (`?mode=ro`) and asserts
    `PRAGMA query_only = ON;` so no SQLite page can ever be mutated.
    """
    if not db_path or not str(db_path).strip():
        raise ValueError("db_path must be a non-empty path")
    abs_path = os.path.abspath(db_path)
    if not allow_live_db and is_live_production_db_path(abs_path):
        raise PermissionError(
            f"Refusing to open live DB path '{abs_path}'. Run verdict_1216_audit.py "
            f"exclusively against a P0-T1 VACUUM INTO backup copy (MaxOpenConns(1) lock safety)."
        )
    if not os.path.isfile(abs_path):
        raise FileNotFoundError(f"SQLite snapshot file does not exist: {abs_path}")

    # Exact URI read-only connection per brief; quote only URI-reserved query/fragment chars.
    uri_path = urllib.parse.quote(abs_path, safe="/:\\")
    conn = sqlite3.connect(f"file:{uri_path}?mode=ro", uri=True)
    try:
        conn.execute("PRAGMA query_only = ON;")
        row = conn.execute("PRAGMA query_only;").fetchone()
        if not row or int(row[0]) != 1:
            raise RuntimeError(f"Failed to assert PRAGMA query_only = ON (got {row!r})")
    except Exception:
        conn.close()
        raise
    return conn


def compute_file_fingerprint(path: str, include_sha256: bool = True) -> dict[str, Any]:
    """Captures exact file size, nanosecond mtime, and SHA-256 digest."""
    st = os.stat(path)
    digest = ""
    if include_sha256:
        h = hashlib.sha256()
        with open(path, "rb") as f:
            while True:
                chunk = f.read(1024 * 1024)
                if not chunk:
                    break
                h.update(chunk)
        digest = h.hexdigest()
    return {
        "path": os.path.abspath(path),
        "size_bytes": st.st_size,
        "mtime_ns": st.st_mtime_ns,
        "sha256": digest,
    }


def assert_file_untouched(before: dict[str, Any], after: dict[str, Any]) -> None:
    """Raises AssertionError if file size, mtime_ns, or SHA-256 changed during execution."""
    if before["size_bytes"] != after["size_bytes"]:
        raise AssertionError(
            f"DB size mutated: before={before['size_bytes']} after={after['size_bytes']}"
        )
    if before["mtime_ns"] != after["mtime_ns"]:
        raise AssertionError(
            f"DB mtime_ns mutated: before={before['mtime_ns']} after={after['mtime_ns']}"
        )
    if before.get("sha256") and after.get("sha256") and before["sha256"] != after["sha256"]:
        raise AssertionError(
            f"DB SHA-256 mutated: before={before['sha256']} after={after['sha256']}"
        )


# ==============================================================================
# Core Data Models
# ==============================================================================

@dataclass(frozen=True)
class MarketSnapRow:
    ts: float
    last_price: float
    mark_price: float
    high_24h: float
    low_24h: float
    pct_24h: float
    quote_volume_24h: float
    funding_rate: float | None
    funding_known: bool
    oi_base: float | None
    oi_value_usd: float | None


@dataclass(frozen=True)
class FlowBucketRow:
    ts: int
    open_interest: float | None = None
    open_interest_value: float | None = None
    global_ls_account: float | None = None
    top_ls_position: float | None = None
    net_flow_quote: float | None = None
    created_at_ts: float | None = None


@dataclass(frozen=True)
class KlineBar:
    open_time_ms: int
    open: float
    high: float
    low: float
    close: float
    volume: float = 0.0

    @property
    def open_time_sec(self) -> int:
        return self.open_time_ms // 1000


@dataclass(frozen=True)
class FundingSettlement:
    ts_unix: int
    rate: float
    mark_price: float | None = None


@dataclass
class SymbolDBHistory:
    symbol: str
    mkt_t: list[float] = field(default_factory=list)
    mkt_rows: list[MarketSnapRow] = field(default_factory=list)
    flow_t: list[int] = field(default_factory=list)
    flow_rows: list[FlowBucketRow] = field(default_factory=list)


# ==============================================================================
# 2. Causal Feature Extraction, B1 48-Bucket Replay & Discrepancy Reconciliation
# ==============================================================================

def extract_causal_closed_flow_4h(
    buckets: Sequence[FlowBucketRow],
    eval_hour_unix: int,
    window_sec: int = FLOW_WINDOW_4H_SEC,
    max_created_at_ts: float | None = None,
) -> tuple[float, int, list[int]]:
    """
    Strict causal closed-bucket net-flow aggregator over `[eval_hour_unix - window_sec, eval_hour_unix)`.

    Inclusion predicate (MF-05 fix):
        `b.ts >= eval_hour_unix - window_sec and b.ts + 300 <= eval_hour_unix`

    - Includes `ts == eval_hour_unix - 14400` (bucket #1/48, `[H-4:00, H-3:55)`).
    - Includes `ts == eval_hour_unix - 300`   (bucket #48/48, `[H-0:05, H:00)`).
    - EXCLUDES `ts == eval_hour_unix`         (`[HH:00, HH:05)` 5m lookahead!).
    - Deduplicates by `ts` and sums in ascending `ts` order for IEEE-754 determinism.
    """
    if not buckets or window_sec <= 0:
        return 0.0, 0, []
    win_start = eval_hour_unix - window_sec
    by_ts: dict[int, float] = {}
    for b in buckets:
        if b.net_flow_quote is None or not math.isfinite(b.net_flow_quote):
            continue
        if max_created_at_ts is not None and b.created_at_ts is not None and b.created_at_ts > max_created_at_ts:
            continue
        if b.ts >= win_start and (b.ts + FLOW_BUCKET_SEC) <= eval_hour_unix:
            by_ts[int(b.ts)] = float(b.net_flow_quote)
    if not by_ts:
        return 0.0, 0, []
    keys = sorted(by_ts.keys())
    total = sum(by_ts[k] for k in keys)
    return total, len(keys), keys


def extract_live_b1_truncated_flow_4h(
    buckets: Sequence[FlowBucketRow],
    eval_hour_unix: int,
    eval_time_unix: int,
    window_sec: int = FLOW_WINDOW_4H_SEC,
    max_created_at_ts: float | None = None,
) -> tuple[float, int, list[int]]:
    """
    Replicates live `B1H1Evaluator` + `computeNetFlow4h` (`bucket_b1_h1.go:98` + `p47_h1.go:296`)
    solely for boundary-discrepancy diagnosis:
      `b.ts > eval_time_unix - 14400 and b.ts + 300 <= eval_hour_unix` (45-47 buckets).
    """
    win_start = eval_time_unix - window_sec
    by_ts: dict[int, float] = {}
    for b in buckets:
        if b.net_flow_quote is None or not math.isfinite(b.net_flow_quote):
            continue
        if max_created_at_ts is not None and b.created_at_ts is not None and b.created_at_ts > max_created_at_ts:
            continue
        if b.ts > win_start and (b.ts + FLOW_BUCKET_SEC) <= eval_hour_unix:
            by_ts[int(b.ts)] = float(b.net_flow_quote)
    keys = sorted(by_ts.keys())
    return sum(by_ts[k] for k in keys), len(keys), keys


def extract_legacy_lookahead_flow_4h(
    buckets: Sequence[FlowBucketRow],
    eval_hour_unix: int,
    window_sec: int = FLOW_WINDOW_4H_SEC,
) -> tuple[float, int, list[int]]:
    """
    Replicates `p47_screen.py` / `h1_shadow.py` non-causal `(eval_hour_unix - 14400, eval_hour_unix]`
    solely to measure how many triggers were contaminated by `ts == eval_hour_unix` lookahead.
    """
    win_start = eval_hour_unix - window_sec
    by_ts: dict[int, float] = {}
    for b in buckets:
        if b.net_flow_quote is None or not math.isfinite(b.net_flow_quote):
            continue
        if b.ts > win_start and b.ts <= eval_hour_unix:
            by_ts[int(b.ts)] = float(b.net_flow_quote)
    keys = sorted(by_ts.keys())
    return sum(by_ts[k] for k in keys), len(keys), keys


def extract_causal_closed_ls_asof(
    buckets: Sequence[FlowBucketRow],
    eval_hour_unix: int,
    max_stale_sec: int = MAX_LS_STALE_SEC,
    max_created_at_ts: float | None = None,
) -> tuple[float, float, int, bool]:
    """
    Finds the newest strictly closed 5m flow bucket (`b.ts + 300 <= eval_hour_unix` and
    `eval_hour_unix - b.ts <= max_stale_sec`) carrying finite positive `global_ls_account`
    and `top_ls_position`. Excludes `ts == eval_hour_unix`.
    """
    best: FlowBucketRow | None = None
    for b in buckets:
        if (b.ts + FLOW_BUCKET_SEC) > eval_hour_unix or (eval_hour_unix - b.ts) > max_stale_sec:
            continue
        if max_created_at_ts is not None and b.created_at_ts is not None and b.created_at_ts > max_created_at_ts:
            continue
        if not (_is_finite_pos(b.global_ls_account) and _is_finite_pos(b.top_ls_position)):
            continue
        if best is None or b.ts >= best.ts:
            best = b
    if best is None:
        return 0.0, 0.0, 0, False
    return float(best.global_ls_account), float(best.top_ls_position), int(best.ts), True  # type: ignore[arg-type]


def resolve_snapshot_asof(
    sym_hist: SymbolDBHistory,
    target_ts: float,
    eval_ts: float,
    max_stale_sec: float = MAX_SNAP_STALE_SEC,
) -> MarketSnapRow | None:
    """Causal `market_snapshots` lookup: newest row with `ts <= min(target_ts, eval_ts)` within `max_stale_sec`."""
    if not sym_hist.mkt_rows:
        return None
    upper = min(float(target_ts), float(eval_ts))
    idx = bisect.bisect_right(sym_hist.mkt_t, upper) - 1
    while idx >= 0 and (target_ts - sym_hist.mkt_t[idx]) <= max_stale_sec:
        row = sym_hist.mkt_rows[idx]
        if _is_finite_pos(row.last_price):
            return row
        idx -= 1
    return None


def resolve_dual_table_contract_oi_asof(
    sym_hist: SymbolDBHistory,
    target_unix: int,
    eval_time_ts: float,
    eval_hour_unix: int,
    max_stale_sec: int,
) -> tuple[float, str, bool]:
    """Exact dual-table contract OI lookup matching `ExtractDualTableContractOIAsOf` (`kernel/route.go:511-547`)."""
    snap = resolve_snapshot_asof(sym_hist, float(target_unix), float(eval_time_ts), float(max_stale_sec))
    if snap is not None:
        if _is_finite_pos(snap.oi_base):
            return float(snap.oi_base), "market_snapshots.open_interest", True  # type: ignore[arg-type]
        if _is_finite_pos(snap.oi_value_usd):
            ref_p = snap.mark_price if _is_finite_pos(snap.mark_price) else snap.last_price
            if ref_p > 0:
                return float(snap.oi_value_usd) / ref_p, "market_snapshots.deflated_oi_value", True  # type: ignore[arg-type]

    upper_ts = min(target_unix, eval_hour_unix - FLOW_BUCKET_SEC)
    idx = bisect.bisect_right(sym_hist.flow_t, upper_ts) - 1
    while idx >= 0 and (target_unix - sym_hist.flow_t[idx]) <= max_stale_sec:
        b = sym_hist.flow_rows[idx]
        if b.ts <= target_unix and (b.ts + FLOW_BUCKET_SEC) <= eval_hour_unix and _is_finite_pos(b.open_interest):
            return float(b.open_interest), "flow_stats_snapshots.open_interest", True  # type: ignore[arg-type]
        idx -= 1
    return 0.0, "", False


def resolve_dual_table_oi_value_usd(
    sym_hist: SymbolDBHistory,
    cur_snap: MarketSnapRow,
    eval_hour_unix: int,
    max_stale_sec: int = MAX_SNAP_STALE_SEC,
) -> tuple[float, bool]:
    """Exact dual-table USD OI lookup matching `ExtractDualTableOIValueUSD` (`kernel/route.go:552-588`)."""
    ref_p = cur_snap.mark_price if _is_finite_pos(cur_snap.mark_price) else cur_snap.last_price
    if _is_finite_pos(cur_snap.oi_value_usd):
        return float(cur_snap.oi_value_usd), True  # type: ignore[arg-type]
    if _is_finite_pos(cur_snap.oi_base) and ref_p > 0:
        return float(cur_snap.oi_base) * ref_p, True  # type: ignore[arg-type]

    idx = bisect.bisect_right(sym_hist.flow_t, eval_hour_unix - FLOW_BUCKET_SEC) - 1
    while idx >= 0 and (eval_hour_unix - sym_hist.flow_t[idx]) <= max_stale_sec:
        b = sym_hist.flow_rows[idx]
        if (b.ts + FLOW_BUCKET_SEC) <= eval_hour_unix:
            if _is_finite_pos(b.open_interest_value):
                return float(b.open_interest_value), True  # type: ignore[arg-type]
            if _is_finite_pos(b.open_interest) and ref_p > 0:
                return float(b.open_interest) * ref_p, True  # type: ignore[arg-type]
        idx -= 1
    return 0.0, False


def compute_completed_1h_atrs(
    bars_1h: Sequence[KlineBar],
    eval_hour_unix: int,
) -> tuple[float, float, int, bool, bool]:
    """
    Computes strictly causal completed-bar ATR14(1h) and ATR56(1h) (`open_time_sec + 3600 <= eval_hour_unix`),
    matching `ComputeCompleted1hATRs` in `kernel/route.go` and `ComputeCompleted1hATR14` in `kernel/p47_h1.go`.
    """
    if len(bars_1h) < 2:
        return 0.0, 0.0, len(bars_1h), False, False
    cutoff_ms = eval_hour_unix * 1000
    hour_ms = 3600 * 1000
    valid = [
        b for b in bars_1h
        if b.open_time_ms > 0
        and (b.open_time_ms + hour_ms) <= cutoff_ms
        and b.high > 0 and b.low > 0 and b.close > 0 and b.high >= b.low
    ]
    if len(valid) < 2:
        return 0.0, 0.0, len(valid), False, False
    valid.sort(key=lambda x: x.open_time_ms)
    dedup: list[KlineBar] = [valid[0]]
    for b in valid[1:]:
        if b.open_time_ms == dedup[-1].open_time_ms:
            dedup[-1] = b
        else:
            dedup.append(b)
    n_comp = len(dedup)
    if n_comp < 2:
        return 0.0, 0.0, n_comp, False, False

    trs: list[float] = []
    start_idx = max(1, n_comp - 56)
    for i in range(start_idx, n_comp):
        cur, prev = dedup[i], dedup[i - 1]
        tr = max(cur.high - cur.low, abs(cur.high - prev.close), abs(cur.low - prev.close))
        trs.append(tr)

    atr14, ok14 = 0.0, False
    atr56, ok56 = 0.0, False
    if (n_comp - 1) >= 14 and len(trs) >= 14:
        c14 = sum(trs[-14:]) / 14.0
        if _is_finite_pos(c14):
            atr14, ok14 = c14, True
    if (n_comp - 1) >= 56 and len(trs) >= 56:
        c56 = sum(trs[-56:]) / 56.0
        if _is_finite_pos(c56):
            atr56, ok56 = c56, True
    return atr14, atr56, n_comp, ok14, ok56


def synthesize_1h_bars_from_snapshots(sym_hist: SymbolDBHistory) -> list[KlineBar]:
    """
    Zero-REST offline fallback: aggregates 5m `market_snapshots.last_price` observations
    into strictly bounded `[H, H+3600)` 1h OHLC bars when external 1h kline cache is absent.
    """
    if not sym_hist.mkt_rows:
        return []
    by_hour: dict[int, list[float]] = defaultdict(list)
    for row in sym_hist.mkt_rows:
        if _is_finite_pos(row.last_price):
            h_open = (int(row.ts) // 3600) * 3600
            # Exclude exact top-of-next-hour tick if integer-aligned; keep [H, H+3600)
            by_hour[h_open].append(row.last_price)
    bars: list[KlineBar] = []
    for h_open in sorted(by_hour.keys()):
        pts = by_hour[h_open]
        if not pts:
            continue
        bars.append(
            KlineBar(
                open_time_ms=h_open * 1000,
                open=pts[0],
                high=max(pts),
                low=min(pts),
                close=pts[-1],
            )
        )
    return bars


def synthesize_4h_bars_from_snapshots(sym_hist: SymbolDBHistory) -> list[KlineBar]:
    """Zero-REST offline fallback for BTCUSDT 4h bars when external 4h kline cache is absent."""
    if not sym_hist.mkt_rows:
        return []
    by_4h: dict[int, list[float]] = defaultdict(list)
    for row in sym_hist.mkt_rows:
        if _is_finite_pos(row.last_price):
            b_open = (int(row.ts) // (4 * 3600)) * (4 * 3600)
            by_4h[b_open].append(row.last_price)
    bars: list[KlineBar] = []
    for b_open in sorted(by_4h.keys()):
        pts = by_4h[b_open]
        if len(pts) < 2:
            continue
        bars.append(
            KlineBar(
                open_time_ms=b_open * 1000,
                open=pts[0],
                high=max(pts),
                low=min(pts),
                close=pts[-1],
            )
        )
    return bars


def slice_symbol_flow_window(
    sym_hist: SymbolDBHistory,
    since_unix: int,
    until_unix: int,
) -> Sequence[FlowBucketRow]:
    """O(log N) slice of `sym_hist.flow_rows` with `since_unix <= ts <= until_unix`."""
    if not sym_hist.flow_rows:
        return ()
    i0 = bisect.bisect_left(sym_hist.flow_t, since_unix)
    i1 = bisect.bisect_right(sym_hist.flow_t, until_unix)
    return sym_hist.flow_rows[i0:i1]


def evaluate_b1_symbol_at_hour(
    sym_hist: SymbolDBHistory,
    eval_hour_unix: int,
    bars_1h: Sequence[KlineBar] | None = None,
    fallback_atr14: float | None = None,
) -> dict[str, Any]:
    """
    Evaluates locked `B1` (`p47_h1`) feature predicates on one symbol at `eval_hour_unix`
    using strict causal 48-bucket `[eval_hour_unix - 14400, eval_hour_unix)` flow and closed LS.
    """
    snap = resolve_snapshot_asof(sym_hist, float(eval_hour_unix), float(eval_hour_unix), MAX_SNAP_STALE_SEC)
    if snap is None:
        return {"matched": False, "reason": "snapshot_missing_or_stale"}
    if snap.quote_volume_24h < B1_MIN_QV_USD:
        return {"matched": False, "reason": "low_quote_volume", "qv24": snap.quote_volume_24h}
    if not snap.funding_known or snap.funding_rate is None or not math.isfinite(snap.funding_rate):
        return {"matched": False, "reason": "funding_unavailable"}

    flow_slice = slice_symbol_flow_window(sym_hist, eval_hour_unix - max(FLOW_WINDOW_4H_SEC, MAX_LS_STALE_SEC) - 600, eval_hour_unix + 300)
    gls, tls, ls_ts, ok_ls = extract_causal_closed_ls_asof(flow_slice, eval_hour_unix, MAX_LS_STALE_SEC)
    if not ok_ls:
        return {"matched": False, "reason": "ls_missing_or_stale"}

    ls_diff = tls - gls
    fund = float(snap.funding_rate)
    direction = ""
    if ls_diff >= B1_LS_DIV_MIN and fund <= B1_LONG_FUNDING_MAX:
        direction = "long"
    elif (-ls_diff) >= B1_LS_DIV_MIN and fund >= B1_SHORT_FUNDING_MIN:
        direction = "short"
    if not direction:
        return {
            "matched": False,
            "reason": "no_ls_funding_signal",
            "ls_diff": ls_diff,
            "funding_rate": fund,
        }

    nf_sum, nf_cnt, _ = extract_causal_closed_flow_4h(flow_slice, eval_hour_unix, FLOW_WINDOW_4H_SEC)
    if nf_cnt < B1_MIN_FLOW_BUCKETS_4H:
        return {
            "matched": False,
            "reason": "bucket_shortage",
            "direction": direction,
            "net_flow_buckets": nf_cnt,
            "net_flow_4h": nf_sum,
        }
    if (direction == "long" and not (nf_sum > 0.0)) or (direction == "short" and not (nf_sum < 0.0)):
        return {
            "matched": False,
            "reason": "netflow_mismatch",
            "direction": direction,
            "net_flow_buckets": nf_cnt,
            "net_flow_4h": nf_sum,
        }

    atr14 = 0.0
    atr_source = "none"
    if bars_1h:
        c_atr, _, _, ok14, _ = compute_completed_1h_atrs(bars_1h, eval_hour_unix)
        if ok14 and c_atr > 0:
            atr14 = c_atr
            atr_source = "klines_1h"
    if atr14 <= 0 and _is_finite_pos(fallback_atr14):
        atr14 = float(fallback_atr14)  # type: ignore[arg-type]
        atr_source = "shadow_signal_db"
    if atr14 <= 0:
        synth_1h = synthesize_1h_bars_from_snapshots(sym_hist)
        c_atr, _, _, ok14, _ = compute_completed_1h_atrs(synth_1h, eval_hour_unix)
        if ok14 and c_atr > 0:
            atr14 = c_atr
            atr_source = "db_5m_synth_1h"

    if atr14 <= 0:
        return {"matched": False, "reason": "atr_unavailable", "direction": direction}

    stop_dist = B1_STOP_ATR_MULT * atr14
    stop_loss = (snap.last_price - stop_dist) if direction == "long" else (snap.last_price + stop_dist)
    if stop_loss <= 0:
        return {"matched": False, "reason": "invalid_stop_geometry", "direction": direction}

    return {
        "matched": True,
        "symbol": sym_hist.symbol,
        "direction": direction,
        "eval_hour_unix": eval_hour_unix,
        "eval_hour_utc": fmt_utc(eval_hour_unix),
        "snapshot_ts": snap.ts,
        "entry_ref_price": snap.last_price,
        "mark_price": snap.mark_price,
        "quote_volume_24h": snap.quote_volume_24h,
        "funding_rate": fund,
        "global_ls_account": gls,
        "top_ls_position": tls,
        "ls_divergence": ls_diff,
        "ls_ts": ls_ts,
        "net_flow_4h_quote": nf_sum,
        "net_flow_buckets_4h": nf_cnt,
        "atr14_1h": atr14,
        "atr_source": atr_source,
        "stop_distance": stop_dist,
        "stop_loss": stop_loss,
        "stop_pct": stop_dist / snap.last_price,
    }


def replay_b1_causal_48_window(
    symbols_by_name: dict[str, SymbolDBHistory],
    window_start_unix: int = DEFAULT_VIRGIN_START_UNIX,
    window_end_unix: int = DEFAULT_VIRGIN_END_UNIX,
    subwindow_cutover_unix: int = DEFAULT_SUBWINDOW_1211_UNIX,
    bars_1h_by_sym: dict[str, list[KlineBar]] | None = None,
    live_signals: Sequence[dict[str, Any]] | None = None,
    telemetry_hours_b1: set[int] | None = None,
    telemetry_reasons_b1: dict[int, dict[str, int]] | None = None,
) -> dict[str, Any]:
    """
    Replays `[window_start_unix, window_end_unix)` causally across exact 48-bucket
    `[eval_hour_unix - 14400, eval_hour_unix)` windows and reconciles against:
      (a) Full `12-10 06:00 -> 12-16 06:00` causal 48-bucket replay;
      (b) `pre-12-11` (`pool` Top-50) vs `post-12-11` (`shadow`/`decoupled` `$10M+`) sub-windows;
      (c) Live `bucket_shadow_signals` (`12-12 07:45 UTC+`, `45-47` buckets), diagnosing every
          discrepancy row and its exact boundary cause.
    """
    bars_map = bars_1h_by_sym or {}
    live_list = [s for s in (live_signals or []) if s.get("bucket_id") == BUCKET_B1]
    live_atr_lookup: dict[tuple[int, str], float] = {
        (int(s["eval_hour_unix"]), str(s["symbol"])): float(s["atr14_1h"])
        for s in live_list
        if _is_finite_pos(s.get("atr14_1h"))
    }
    live_by_key: dict[tuple[int, str, str], dict[str, Any]] = {
        (int(s["eval_hour_unix"]), str(s["symbol"]), str(s["direction"]).lower()): s
        for s in live_list
    }
    live_eval_time_by_hour: dict[int, float] = {}
    for s in live_list:
        h = int(s["eval_hour_unix"])
        trig_ts = float(s.get("trigger_time_unix") or (h + 20))
        if h not in live_eval_time_by_hour or trig_ts < live_eval_time_by_hour[h]:
            live_eval_time_by_hour[h] = trig_ts

    sorted_syms = sorted(symbols_by_name.keys())
    hours_grid = list(range(window_start_unix, window_end_unix, 3600))

    cooldowns: dict[tuple[str, str], int] = {}
    dedup_triggers: list[dict[str, Any]] = []
    raw_triggers: list[dict[str, Any]] = []
    raw_by_key: dict[tuple[int, str, str], dict[str, Any]] = {}
    cooldown_suppressed_by_key: dict[tuple[int, str, str], int] = {}

    # Also track legacy lookahead (ts == eval_hour_unix admitted) trigger delta
    legacy_lookahead_cds: dict[tuple[str, str], int] = {}
    legacy_lookahead_dedup_keys: set[tuple[int, str, str]] = set()
    empirical_shadow_ready_hour: int | None = None

    for h in hours_grid:
        eligible_10m_h = 0
        flow_ready_36_h = 0
        for sym in sorted_syms:
            sh = symbols_by_name[sym]
            snap_chk = resolve_snapshot_asof(sh, float(h), float(h), MAX_SNAP_STALE_SEC)
            if snap_chk is not None and snap_chk.quote_volume_24h >= B1_MIN_QV_USD:
                eligible_10m_h += 1
                f_slice = slice_symbol_flow_window(sh, h - FLOW_WINDOW_4H_SEC, h + 300)
                _, cnt48, _ = extract_causal_closed_flow_4h(f_slice, h, FLOW_WINDOW_4H_SEC)
                if cnt48 >= B1_MIN_FLOW_BUCKETS_4H:
                    flow_ready_36_h += 1

            ev = evaluate_b1_symbol_at_hour(
                sh,
                h,
                bars_1h=bars_map.get(sym),
                fallback_atr14=live_atr_lookup.get((h, sym)),
            )
            if ev.get("matched"):
                d = str(ev["direction"])
                ev_rec = dict(ev)
                ev_rec["subwindow"] = "pre_12_11_pool" if h < subwindow_cutover_unix else "post_12_11_shadow"
                raw_triggers.append(ev_rec)
                raw_by_key[(h, sym, d)] = ev_rec
                cd_key = (sym, d)
                prev_t = cooldowns.get(cd_key)
                if prev_t is not None and (h - prev_t) < COOLDOWN_12H_SEC:
                    cooldown_suppressed_by_key[(h, sym, d)] = prev_t
                else:
                    cooldowns[cd_key] = h
                    dedup_triggers.append(ev_rec)

            # Check legacy lookahead (`ts > h - 14400 and ts <= h`) for lookahead-elimination proof
            if snap_chk is not None and snap_chk.quote_volume_24h >= B1_MIN_QV_USD and snap_chk.funding_known and snap_chk.funding_rate is not None:
                f_slice = slice_symbol_flow_window(sh, h - max(FLOW_WINDOW_4H_SEC, MAX_LS_STALE_SEC), h + 300)
                # Legacy LS allowed ts <= h (including ts == h!)
                best_ls: FlowBucketRow | None = None
                for b in f_slice:
                    if b.ts <= h and (h - b.ts) <= MAX_LS_STALE_SEC and _is_finite_pos(b.global_ls_account) and _is_finite_pos(b.top_ls_position):
                        if best_ls is None or b.ts >= best_ls.ts:
                            best_ls = b
                if best_ls is not None:
                    ld = float(best_ls.top_ls_position) - float(best_ls.global_ls_account)  # type: ignore[arg-type]
                    fd = float(snap_chk.funding_rate)
                    ldir = "long" if (ld >= B1_LS_DIV_MIN and fd <= 0.0) else ("short" if (-ld >= B1_LS_DIV_MIN and fd >= 0.0002) else "")
                    if ldir:
                        lnf, lcnt, _ = extract_legacy_lookahead_flow_4h(f_slice, h, FLOW_WINDOW_4H_SEC)
                        if lcnt >= B1_MIN_FLOW_BUCKETS_4H and ((ldir == "long" and lnf > 0) or (ldir == "short" and lnf < 0)):
                            prev_l = legacy_lookahead_cds.get((sym, ldir))
                            if prev_l is None or (h - prev_l) >= COOLDOWN_12H_SEC:
                                legacy_lookahead_cds[(sym, ldir)] = h
                                legacy_lookahead_dedup_keys.add((h, sym, ldir))

        if (
            empirical_shadow_ready_hour is None
            and eligible_10m_h >= 60
            and (flow_ready_36_h / max(1, eligible_10m_h)) >= 0.85
        ):
            empirical_shadow_ready_hour = h

    replay_dedup_by_key: dict[tuple[int, str, str], dict[str, Any]] = {
        (int(e["eval_hour_unix"]), str(e["symbol"]), str(e["direction"])): e
        for e in dedup_triggers
    }

    # Live shadow active window bounds
    tel_hours = telemetry_hours_b1 or set()
    all_live_hours = sorted(tel_hours | {int(s["eval_hour_unix"]) for s in live_list})
    live_min_hour = min(all_live_hours) if all_live_hours else None
    live_max_hour = max(all_live_hours) if all_live_hours else None

    # Reconcile every discrepancy row in the live shadow epoch [live_min_hour, min(window_end - 3600, live_max_hour)]
    discrepancies: list[dict[str, Any]] = []
    matched_count = 0
    matched_bucket_counts: dict[int, int] = defaultdict(int)

    if live_min_hour is not None and live_max_hour is not None:
        eff_live_end = min(live_max_hour, window_end_unix - 3600) if window_end_unix > live_min_hour else live_max_hour
        live_in_scope = {
            k: v for k, v in live_by_key.items() if live_min_hour <= k[0] <= eff_live_end
        }
        replay_in_live_scope = {
            k: v for k, v in replay_dedup_by_key.items() if live_min_hour <= k[0] <= eff_live_end
        }
        live_trig_hours_by_sd: dict[tuple[str, str], list[tuple[int, float]]] = defaultdict(list)
        for (lh, lsym, ldir), lsig in sorted(live_by_key.items()):
            live_trig_hours_by_sd[(lsym, ldir)].append(
                (lh, float(lsig.get("trigger_time_unix") or (lh + 20)))
            )

        union_keys = sorted(set(live_in_scope.keys()) | set(replay_in_live_scope.keys()))
        for key in union_keys:
            h, sym, d = key
            in_live = key in live_in_scope
            in_replay = key in replay_in_live_scope
            if in_live and in_replay:
                matched_count += 1
                lsig = live_in_scope[key]
                b_cnt = int(lsig.get("live_net_flow_buckets") or 0)
                if b_cnt > 0:
                    matched_bucket_counts[b_cnt] += 1
                continue

            side = "live_only" if in_live else "replay_only"
            cause, detail = _classify_b1_discrepancy_cause(
                key=key,
                side=side,
                sym_hist=symbols_by_name.get(sym),
                live_sig=live_in_scope.get(key),
                replay_sig=replay_in_live_scope.get(key),
                raw_by_key=raw_by_key,
                cooldown_suppressed_by_key=cooldown_suppressed_by_key,
                live_trig_hours_by_sd=live_trig_hours_by_sd,
                live_eval_time_by_hour=live_eval_time_by_hour,
                live_min_hour=live_min_hour,
                telemetry_hours_b1=tel_hours,
                telemetry_reasons_b1=telemetry_reasons_b1 or {},
            )
            discrepancies.append(
                {
                    "eval_hour_unix": h,
                    "eval_hour_utc": fmt_utc(h),
                    "symbol": sym,
                    "direction": d,
                    "presence": side,
                    "boundary_cause": cause,
                    "detail": detail,
                }
            )

    pre_1211 = [e for e in dedup_triggers if int(e["eval_hour_unix"]) < subwindow_cutover_unix]
    post_1211 = [e for e in dedup_triggers if int(e["eval_hour_unix"]) >= subwindow_cutover_unix]
    causal_keys = set(replay_dedup_by_key.keys())

    return {
        "window_start_unix": window_start_unix,
        "window_start_utc": fmt_utc(window_start_unix),
        "window_end_unix": window_end_unix,
        "window_end_utc": fmt_utc(window_end_unix),
        "subwindow_cutover_unix": subwindow_cutover_unix,
        "subwindow_cutover_utc": fmt_utc(subwindow_cutover_unix),
        "empirical_85pct_flow_ready_hour_unix": empirical_shadow_ready_hour,
        "empirical_85pct_flow_ready_hour_utc": fmt_utc(empirical_shadow_ready_hour),
        "full_window_48b_replay": {
            "raw_triggers_n": len(raw_triggers),
            "dedup_triggers_n": len(dedup_triggers),
            "long_n": sum(1 for e in dedup_triggers if e["direction"] == "long"),
            "short_n": sum(1 for e in dedup_triggers if e["direction"] == "short"),
            "events": dedup_triggers,
        },
        "subwindows": {
            "pre_12_11_pool_top50": {
                "raw_triggers_n": sum(1 for e in raw_triggers if int(e["eval_hour_unix"]) < subwindow_cutover_unix),
                "dedup_triggers_n": len(pre_1211),
                "long_n": sum(1 for e in pre_1211 if e["direction"] == "long"),
                "short_n": sum(1 for e in pre_1211 if e["direction"] == "short"),
                "events": pre_1211,
            },
            "post_12_11_shadow_10m_plus": {
                "raw_triggers_n": sum(1 for e in raw_triggers if int(e["eval_hour_unix"]) >= subwindow_cutover_unix),
                "dedup_triggers_n": len(post_1211),
                "long_n": sum(1 for e in post_1211 if e["direction"] == "long"),
                "short_n": sum(1 for e in post_1211 if e["direction"] == "short"),
                "events": post_1211,
            },
        },
        "live_shadow_reconciliation": {
            "live_min_hour_unix": live_min_hour,
            "live_min_hour_utc": fmt_utc(live_min_hour),
            "live_max_hour_unix": live_max_hour,
            "live_max_hour_utc": fmt_utc(live_max_hour),
            "live_total_signals_in_db": len(live_list),
            "matched_triggers_n": matched_count,
            "matched_live_bucket_count_hist": dict(sorted(matched_bucket_counts.items())),
            "discrepancy_count": len(discrepancies),
            "live_only_n": sum(1 for r in discrepancies if r["presence"] == "live_only"),
            "replay_only_n": sum(1 for r in discrepancies if r["presence"] == "replay_only"),
            "discrepancies": discrepancies,
        },
        "lookahead_5m_delta_check": {
            "legacy_ts_le_hour_dedup_n": len(legacy_lookahead_dedup_keys),
            "strict_causal_48b_dedup_n": len(causal_keys),
            "lookahead_only_false_triggers_n": len(legacy_lookahead_dedup_keys - causal_keys),
            "causal_48b_only_triggers_n": len(causal_keys - legacy_lookahead_dedup_keys),
        },
    }


def _classify_b1_discrepancy_cause(
    key: tuple[int, str, str],
    side: str,
    sym_hist: SymbolDBHistory | None,
    live_sig: dict[str, Any] | None,
    replay_sig: dict[str, Any] | None,
    raw_by_key: dict[tuple[int, str, str], dict[str, Any]],
    cooldown_suppressed_by_key: dict[tuple[int, str, str], int],
    live_trig_hours_by_sd: dict[tuple[str, str], list[tuple[int, float]]],
    live_eval_time_by_hour: dict[int, float],
    live_min_hour: int,
    telemetry_hours_b1: set[int],
    telemetry_reasons_b1: dict[int, dict[str, int]],
) -> tuple[str, str]:
    """Determines the exact boundary cause for a replay-vs-live B1 trigger discrepancy."""
    h, sym, d = key

    # 1. Missing telemetry hour (container downtime or cycle-sync deferral across [HH:00:15, HH:10:00))
    if side == "replay_only" and telemetry_hours_b1 and h not in telemetry_hours_b1:
        return (
            "missed_telemetry_eval_hour",
            f"Hour {fmt_utc(h)} absent from bucket_hourly_telemetry (BucketShadowService downtime/deferral).",
        )

    # 2. Cold-start 12h cooldown carryover (live booted 12-12 07:45 UTC without pre-boot cooldowns)
    #    or cascaded cooldown phase shift
    if side == "live_only" and key in cooldown_suppressed_by_key:
        prev_h = cooldown_suppressed_by_key[key]
        if prev_h < live_min_hour:
            return (
                "cold_start_cooldown_carryover",
                f"48b raw rule matched at {fmt_utc(h)}, but continuous replay held 12h cooldown from pre-boot trigger at {fmt_utc(prev_h)} (< live start {fmt_utc(live_min_hour)}).",
            )
        return (
            "cascaded_cooldown_phase_shift",
            f"48b raw rule matched at {fmt_utc(h)}, suppressed in replay by prior 12h cooldown at {fmt_utc(prev_h)}.",
        )

    if side == "replay_only":
        prior_live = [
            (lh, lts)
            for (lh, lts) in live_trig_hours_by_sd.get((sym, d), [])
            if lh < h and (h - lh) <= COOLDOWN_12H_SEC
        ]
        if prior_live:
            lh, lts = prior_live[-1]
            eval_ts_h = live_eval_time_by_hour.get(h, float(h + 15))
            if (h - lh) < COOLDOWN_12H_SEC:
                return (
                    "cascaded_cooldown_phase_shift",
                    f"Live held active 12h cooldown from live-only trigger at {fmt_utc(lh)}.",
                )
            if (h - lh) == COOLDOWN_12H_SEC and (eval_ts_h - lts) < COOLDOWN_12H_SEC:
                return (
                    "subminute_evaltime_cooldown_jitter",
                    f"Exact +12h hour tick ({fmt_utc(lh)} -> {fmt_utc(h)}), but sub-minute evalTime delta={eval_ts_h - lts:.1f}s < 43200s suppressed live re-fire.",
                )

    if sym_hist is None:
        return ("symbol_absent_in_snapshots", f"No market_snapshots history found for {sym}.")

    eval_ts = float(
        (live_sig or {}).get("trigger_time_unix")
        or live_eval_time_by_hour.get(h, float(h + 25))
    )
    eval_unix_int = int(eval_ts)
    f_slice = slice_symbol_flow_window(sym_hist, h - max(FLOW_WINDOW_4H_SEC, MAX_LS_STALE_SEC) - 600, h + 600)

    nf48, cnt48, _ = extract_causal_closed_flow_4h(f_slice, h, FLOW_WINDOW_4H_SEC)
    nf_trunc, cnt_trunc, _ = extract_live_b1_truncated_flow_4h(f_slice, h, eval_unix_int, FLOW_WINDOW_4H_SEC)
    nf_live_asof, cnt_live_asof, _ = extract_live_b1_truncated_flow_4h(
        f_slice, h, eval_unix_int, FLOW_WINDOW_4H_SEC, max_created_at_ts=eval_ts
    )

    # 3. 48-bucket [H-14400, H) vs live 45-47 bucket window-start truncation (`b.Ts > evalTime - 14400`)
    sign_48 = (nf48 > 0) if d == "long" else (nf48 < 0)
    sign_trunc = (nf_trunc > 0) if d == "long" else (nf_trunc < 0)
    if (cnt48 >= B1_MIN_FLOW_BUCKETS_4H) != (cnt_trunc >= B1_MIN_FLOW_BUCKETS_4H):
        return (
            "b1_45_47_window_start_bucket_shortage",
            f"48b [H-4h,H) has {cnt48}/48 buckets vs truncated (evalTime-4h,H) {cnt_trunc}/48 across 36-bucket floor.",
        )
    if sign_48 != sign_trunc:
        return (
            "b1_45_47_window_start_netflow_sign_flip",
            f"Dropping bucket(s) <= evalTime-4h flipped 4h net_flow from {nf48:+.2f} ({cnt48} bkts) to {nf_trunc:+.2f} ({cnt_trunc} bkts).",
        )

    # 4. Top-of-hour unpolled [XX:55, HH:00) bucket (backfilled into SQLite after live HH:00:15..40 run)
    sign_live_asof = (nf_live_asof > 0) if d == "long" else (nf_live_asof < 0)
    if (cnt_trunc >= B1_MIN_FLOW_BUCKETS_4H) != (cnt_live_asof >= B1_MIN_FLOW_BUCKETS_4H):
        return (
            "top_of_hour_unpolled_xx55_bucket_shortage",
            f"Post-backfill DB has {cnt_trunc} buckets, but at live evalTime ({eval_ts - h:+.1f}s) only {cnt_live_asof} buckets were ingested (< 36).",
        )
    if sign_trunc != sign_live_asof:
        return (
            "top_of_hour_unpolled_xx55_netflow_sign_flip",
            f"[XX:55,HH:00) flow bucket arrived after live evalTime ({eval_ts - h:+.1f}s): live saw {nf_live_asof:+.2f} ({cnt_live_asof} bkts) vs post-backfill {nf_trunc:+.2f} ({cnt_trunc} bkts).",
        )

    gls_h, tls_h, ls_ts_h, ok_ls_h = extract_causal_closed_ls_asof(f_slice, h, MAX_LS_STALE_SEC)
    gls_live, tls_live, ls_ts_live, ok_ls_live = extract_causal_closed_ls_asof(
        f_slice, h, MAX_LS_STALE_SEC, max_created_at_ts=eval_ts
    )
    if ok_ls_h != ok_ls_live or ls_ts_h != ls_ts_live:
        div_h = (tls_h - gls_h) if ok_ls_h else float("nan")
        div_l = (tls_live - gls_live) if ok_ls_live else float("nan")
        return (
            "top_of_hour_unpolled_xx55_ls_update",
            f"Closed LS row ts={ls_ts_h} arrived after live evalTime: causal_div={div_h:+.4f} vs live_asof_div={div_l:+.4f}.",
        )

    # 5. Post-hour market_snapshot captured inside (HH:00:00, HH:00:15..59]
    snap_h = resolve_snapshot_asof(sym_hist, float(h), float(h), MAX_SNAP_STALE_SEC)
    snap_live = resolve_snapshot_asof(sym_hist, eval_ts, eval_ts, MAX_SNAP_STALE_SEC)
    if (snap_h is None) != (snap_live is None) or (
        snap_h is not None and snap_live is not None and snap_h.ts != snap_live.ts
    ):
        f_h = snap_h.funding_rate if snap_h else None
        f_l = snap_live.funding_rate if snap_live else None
        qv_h = snap_h.quote_volume_24h if snap_h else 0.0
        qv_l = snap_live.quote_volume_24h if snap_live else 0.0
        return (
            "post_hour_snapshot_drift_within_eval_window",
            f"HH:00:00 snapshot (ts={fmt_utc(snap_h.ts if snap_h else None)}, fund={f_h}, qv={qv_h:.0f}) differed from live evalTime snapshot (ts={fmt_utc(snap_live.ts if snap_live else None)}, fund={f_l}, qv={qv_l:.0f}).",
        )

    # 6. Transient Fetch1hKlines error / ATR14 drop in live run (MF-03)
    rc_h = telemetry_reasons_b1.get(h, {})
    if side == "replay_only" and rc_h.get("p47_h1_atr_unavailable", 0) > 0:
        return (
            "live_fetch1hklines_or_atr_drop",
            f"Telemetry recorded p47_h1_atr_unavailable={rc_h['p47_h1_atr_unavailable']} at {fmt_utc(h)} (MF-03).",
        )

    return (
        "residual_feature_or_atr_boundary",
        f"48b nf={nf48:+.2f} ({cnt48} bkts), trunc nf={nf_trunc:+.2f} ({cnt_trunc} bkts), live_sig_bkts={(live_sig or {}).get('live_net_flow_buckets')}.",
    )


# ==============================================================================
# 3. Corrected 1m Path, Friction & Funding Re-Grader (MF-02)
# ==============================================================================

def filter_closed_1m_klines(
    klines_1m: Iterable[KlineBar | dict[str, Any]],
    max_closed_ms: int,
) -> list[KlineBar]:
    """
    Filters 1m klines strictly to closed, valid bars (`open_time_ms + 60_000 <= max_closed_ms`),
    preventing unclosed forming candles from leaking into 1m path grading (MF-02).
    """
    valid: list[KlineBar] = []
    for k in klines_1m:
        if isinstance(k, KlineBar):
            bar = k
        else:
            if "open_time_ms" in k:
                ot_ms = int(k["open_time_ms"])
            elif "openTime" in k:
                ot_ms = int(k["openTime"])
            elif "t_ms" in k:
                ot_ms = int(k["t_ms"])
            else:
                ot_ms = int(k["t"]) * 1000
            bar = KlineBar(
                open_time_ms=ot_ms,
                open=float(k.get("open", k.get("o", 0.0))),
                high=float(k.get("high", k.get("h", 0.0))),
                low=float(k.get("low", k.get("l", 0.0))),
                close=float(k.get("close", k.get("c", 0.0))),
                volume=float(k.get("volume", k.get("v", 0.0)) or 0.0),
            )
        if bar.open_time_ms <= 0 or (bar.open_time_ms + ONE_MIN_MS) > max_closed_ms:
            continue
        if not (bar.open > 0 and bar.high > 0 and bar.low > 0 and bar.close > 0 and bar.high >= bar.low):
            continue
        valid.append(bar)

    if not valid:
        return []
    valid.sort(key=lambda b: b.open_time_ms)
    dedup: list[KlineBar] = [valid[0]]
    for b in valid[1:]:
        if b.open_time_ms == dedup[-1].open_time_ms:
            dedup[-1] = b
        else:
            dedup.append(b)
    return dedup


def compute_realized_hold_funding_r(
    funding_settlements: Sequence[FundingSettlement | dict[str, Any]],
    direction: str,
    t_entry_unix: int,
    t_exit_unix: int,
    entry_price: float,
    stop_distance: float,
) -> tuple[float, int]:
    """
    Computes realized hold-period funding COST `funding_r` across all settled funding
    timestamps strictly in `(t_entry_unix, t_exit_unix]` (`t_entry_unix < ts <= t_exit_unix`).

    Sign convention (matching brief `net_r = gross_r - fee_r - funding_r`):
      - `funding_r > 0`: position PAID net funding during hold (reduces net R).
      - `funding_r < 0`: position RECEIVED net funding rebate during hold (increases net R).
      - On linear USDT perps, `funding_rate > 0` means LONG pays SHORT (`dir_sign = +1` for long,
        `-1` for short), so per-unit funding cost at settlement `i` is:
            `cost_i = dir_sign * rate_i * ref_mark_price_i`
        and `funding_r = sum(cost_i) / stop_distance` (which simplifies to
        `dir_sign * sum(rate_i) / stop_pct` when `ref_mark_price_i == entry_price`).
    """
    if not funding_settlements or stop_distance <= 0 or entry_price <= 0 or t_exit_unix <= t_entry_unix:
        return 0.0, 0
    is_long = direction.strip().lower() == "long"
    dir_sign = 1.0 if is_long else -1.0

    norm_rows: list[FundingSettlement] = []
    for f in funding_settlements:
        if isinstance(f, FundingSettlement):
            norm_rows.append(f)
        else:
            ts_val = int(f["ts_unix"]) if "ts_unix" in f else (
                int(f["fundingTime"]) // 1000 if "fundingTime" in f else int(f["t"])
            )
            rate_val = float(f["rate"] if "rate" in f else f["fundingRate"])
            mp_raw = f.get("mark_price", f.get("markPrice"))
            mp_val = float(mp_raw) if (mp_raw is not None and str(mp_raw) != "" and float(mp_raw) > 0) else None
            norm_rows.append(FundingSettlement(ts_unix=ts_val, rate=rate_val, mark_price=mp_val))

    norm_rows.sort(key=lambda r: r.ts_unix)
    cost_per_unit = 0.0
    n_events = 0
    for row in norm_rows:
        if t_entry_unix < row.ts_unix <= t_exit_unix:
            ref_p = row.mark_price if _is_finite_pos(row.mark_price) else entry_price
            cost_per_unit += dir_sign * float(row.rate) * float(ref_p)
            n_events += 1
    return cost_per_unit / stop_distance, n_events


def extract_db_8h_funding_fallback(
    sym_hist: SymbolDBHistory | None,
    t_start_unix: int,
    t_end_unix: int,
) -> list[FundingSettlement]:
    """
    Offline zero-REST fallback: extracts `market_snapshots` `(funding_rate, mark_price)`
    as-of each canonical 8h settlement boundary (`00:00 / 08:00 / 16:00 UTC`) in `(t_start_unix, t_end_unix]`.
    """
    if sym_hist is None or not sym_hist.mkt_rows or t_end_unix <= t_start_unix:
        return []
    out: list[FundingSettlement] = []
    eight_h = 8 * 3600
    first_settle = ((t_start_unix // eight_h) + 1) * eight_h
    t_cur = first_settle
    while t_cur <= t_end_unix:
        # Check snapshot right before settlement (`[t_cur - 600, t_cur]`)
        snap = resolve_snapshot_asof(sym_hist, float(t_cur), float(t_cur), MAX_SNAP_STALE_SEC)
        if snap is not None and snap.funding_known and snap.funding_rate is not None and math.isfinite(snap.funding_rate):
            mp = snap.mark_price if _is_finite_pos(snap.mark_price) else None
            out.append(FundingSettlement(ts_unix=t_cur, rate=float(snap.funding_rate), mark_price=mp))
        t_cur += eight_h
    return out


def _grade_single_1m_hold_track(
    closed_bars: Sequence[KlineBar],
    bar_open_secs: Sequence[int],
    t_start_unix: int,
    horizon_sec: int,
    direction: str,
    entry_price: float,
    stop_distance: float,
    fee_rt: float,
    funding_settlements: Sequence[FundingSettlement | dict[str, Any]],
    min_required_bars: int = MIN_COMPLETE_BARS_12H,
    extra_fee_sensitivities: dict[str, float] | None = None,
) -> dict[str, Any]:
    """
    Grades one `[t_start_unix, t_start_unix + horizon_sec)` hold track on closed 1m bars.
    Enforces `>= min_required_bars` (`648 / 720` = `90%`), EXCEPT when `stop_loss` already
    triggered on a complete prefix (`>= 90%` bar presence up to `t_sl`) prior to a later gap.
    """
    if entry_price <= 0 or stop_distance <= 0:
        return {"status": "invalid_geometry", "incomplete_bars": False, "bars_1m": 0}
    is_long = direction.strip().lower() == "long"
    stop_loss = (entry_price - stop_distance) if is_long else (entry_price + stop_distance)
    stop_pct = stop_distance / entry_price
    if stop_loss <= 0 or stop_pct <= 0:
        return {"status": "invalid_geometry", "incomplete_bars": False, "bars_1m": 0}

    t_end_unix = t_start_unix + horizon_sec
    i0 = bisect.bisect_left(bar_open_secs, t_start_unix)
    i1 = bisect.bisect_right(bar_open_secs, t_end_unix - ONE_MIN_SEC)
    win = closed_bars[i0:i1]
    n_bars = len(win)
    if n_bars == 0:
        return {
            "status": "incomplete_bars",
            "incomplete_bars": True,
            "bars_1m": 0,
            "min_required_bars": min_required_bars,
        }

    hit_sl = False
    sl_bar_idx = -1
    max_mfe = -1e9
    min_mae = 1e9

    for idx, b in enumerate(win):
        if is_long:
            fav_r = (b.high - entry_price) / stop_distance
            adv_r = (b.low - entry_price) / stop_distance
            bar_hit_sl = b.low <= stop_loss
        else:
            fav_r = (entry_price - b.low) / stop_distance
            adv_r = (entry_price - b.high) / stop_distance
            bar_hit_sl = b.high >= stop_loss

        if idx == 0 or fav_r > max_mfe:
            max_mfe = fav_r
        if idx == 0 or adv_r < min_mae:
            min_mae = adv_r

        if bar_hit_sl:
            hit_sl = True
            sl_bar_idx = idx
            if min_mae > -1.0:
                min_mae = -1.0
            break

    if hit_sl:
        sl_bar = win[sl_bar_idx]
        exit_ts = sl_bar.open_time_sec + ONE_MIN_SEC
        expected_pre_sl = max(1, (exit_ts - t_start_unix) // ONE_MIN_SEC)
        observed_pre_sl = sl_bar_idx + 1
        min_pre_sl = int(math.ceil(BAR_COMPLETENESS_RATIO * expected_pre_sl))
        if n_bars < min_required_bars and observed_pre_sl < min_pre_sl:
            # A >10% data gap occurred PRIOR to the stop-loss bar
            return {
                "status": "incomplete_bars",
                "incomplete_bars": True,
                "bars_1m": n_bars,
                "min_required_bars": min_required_bars,
            }
        exit_reason = "stop_loss"
        exit_price = stop_loss
        gross_r = -1.0
    else:
        if n_bars < min_required_bars:
            return {
                "status": "incomplete_bars",
                "incomplete_bars": True,
                "bars_1m": n_bars,
                "min_required_bars": min_required_bars,
            }
        last_bar = win[-1]
        exit_reason = "time_exit"
        exit_price = last_bar.close
        exit_ts = last_bar.open_time_sec + ONE_MIN_SEC
        gross_r = (
            (exit_price - entry_price) / stop_distance
            if is_long
            else (entry_price - exit_price) / stop_distance
        )

    fee_r = fee_rt / stop_pct
    funding_r, funding_events = compute_realized_hold_funding_r(
        funding_settlements, direction, t_start_unix, exit_ts, entry_price, stop_distance
    )
    net_r = gross_r - fee_r - funding_r

    res: dict[str, Any] = {
        "status": "graded",
        "incomplete_bars": False,
        "entry_time_unix": t_start_unix,
        "entry_price": entry_price,
        "stop_loss": stop_loss,
        "stop_pct": stop_pct,
        "exit_reason": exit_reason,
        "exit_price": exit_price,
        "exit_time_unix": exit_ts,
        "hold_hours": round((exit_ts - t_start_unix) / 3600.0, 4),
        "bars_1m": n_bars,
        "gross_r": gross_r,
        "fee_r": fee_r,
        "funding_r": funding_r,
        "funding_events": funding_events,
        "net_r": net_r,
        "net_ex_funding_r": gross_r - fee_r,
        "mfe_r": max_mfe,
        "mae_r": min_mae,
    }
    if extra_fee_sensitivities:
        for label, alt_fee in extra_fee_sensitivities.items():
            alt_fee_r = alt_fee / stop_pct
            res[label] = gross_r - alt_fee_r - funding_r
    return res


def regrade_shadow_signal_1m(
    signal: dict[str, Any],
    klines_1m: Iterable[KlineBar | dict[str, Any]],
    now_unix: int,
    funding_settlements: Sequence[FundingSettlement | dict[str, Any]] = (),
    taker_fee_rt: float = TAKER_ROUND_TRIP_FEE,
    maker_fee_rt_primary: float = MAKER_ROUND_TRIP_FEE_9_5BPS,
    maker_fee_rt_ex_slip: float = MAKER_ROUND_TRIP_FEE_7_0BPS,
    maker_window_mins: int = MAKER_FILL_WINDOW_MINS,
    max_closed_ms: int | None = None,
) -> dict[str, Any]:
    """
    Corrected 1m Path, Friction & Funding Re-Grader (MF-02):
      1. Requires `now_unix >= eval_hour_unix + horizon_sec + 12*60` (`t0 + 12h12m`).
      2. Filters 1m klines strictly to closed bars (`open_time_ms + 60_000 <= max_closed_ms`).
      3. Enforces `>= 648 / 720` (`90%`) 1m bar completeness on both Taker `[t0, t0+12h)`
         and filled Maker `[t_fill, t_fill+12h)` tracks (unless SL triggered prior to a later gap).
      4. Anchors primary Taker entry and Maker `-5022` `wouldCross` to `Open(HH:00:00)`
         (plus `Open(HH:01:00)` latency sensitivity and stored `entry_ref_price` comparison).
      5. Charges `15.0 bps` Taker friction and `9.5 bps` (`2 + 5 + 2.5 bps`) + `7.0 bps`
         ex-slippage Maker friction, subtracting realized hold-period `funding_r` in `(t_entry, t_exit]`.
    """
    t0_unix = int(signal["eval_hour_unix"])
    direction = str(signal["direction"]).strip().lower()
    is_long = direction == "long"
    entry_ref_price = float(signal["entry_ref_price"])
    stop_distance = float(signal["stop_distance"])
    horizon_hours = float(signal.get("time_exit_hours") or DEFAULT_HOLD_HOURS)
    if horizon_hours <= 0:
        horizon_hours = DEFAULT_HOLD_HOURS
    horizon_sec = int(round(horizon_hours * 3600))
    min_req_bars = int(math.ceil(BAR_COMPLETENESS_RATIO * (horizon_sec // ONE_MIN_SEC)))

    maturity_required_unix = t0_unix + horizon_sec + (maker_window_mins + POST_CLOSE_PROPAGATION_BUFFER_MINS) * 60
    if now_unix < maturity_required_unix:
        return {
            "status": "immature",
            "eval_hour_unix": t0_unix,
            "maturity_required_unix": maturity_required_unix,
            "now_unix": now_unix,
            "incomplete_bars": False,
        }

    eff_max_closed_ms = max_closed_ms if max_closed_ms is not None else (now_unix * 1000)
    closed_bars = filter_closed_1m_klines(klines_1m, eff_max_closed_ms)
    bar_secs = [b.open_time_sec for b in closed_bars]
    bar_by_sec = {b.open_time_sec: b for b in closed_bars}

    # Resolve Open(HH:00:00) and Open(HH:01:00)
    bar_hh00 = bar_by_sec.get(t0_unix)
    bar_hh01 = bar_by_sec.get(t0_unix + 60)
    # Fallback to earliest bar inside [t0, t0+5m) only if exact HH:00 bar was omitted by exchange
    anchor_hh00_bar = bar_hh00
    hh00_exact_present = bar_hh00 is not None
    if anchor_hh00_bar is None:
        i_first = bisect.bisect_left(bar_secs, t0_unix)
        if i_first < len(closed_bars) and closed_bars[i_first].open_time_sec < (t0_unix + 300):
            anchor_hh00_bar = closed_bars[i_first]

    # --- A. Taker Tracks (Primary Open(HH:00), Latency Open(HH:01), Stored entry_ref_price) ---
    if anchor_hh00_bar is not None:
        taker_primary = _grade_single_1m_hold_track(
            closed_bars=closed_bars,
            bar_open_secs=bar_secs,
            t_start_unix=t0_unix,
            horizon_sec=horizon_sec,
            direction=direction,
            entry_price=anchor_hh00_bar.open,
            stop_distance=stop_distance,
            fee_rt=taker_fee_rt,
            funding_settlements=funding_settlements,
            min_required_bars=min_req_bars,
        )
    else:
        taker_primary = {
            "status": "incomplete_bars",
            "incomplete_bars": True,
            "bars_1m": 0,
            "min_required_bars": min_req_bars,
        }

    if bar_hh01 is not None:
        taker_hh01 = _grade_single_1m_hold_track(
            closed_bars=closed_bars,
            bar_open_secs=bar_secs,
            t_start_unix=t0_unix + 60,
            horizon_sec=horizon_sec,
            direction=direction,
            entry_price=bar_hh01.open,
            stop_distance=stop_distance,
            fee_rt=taker_fee_rt,
            funding_settlements=funding_settlements,
            min_required_bars=min_req_bars,
        )
    else:
        taker_hh01 = {
            "status": "incomplete_bars",
            "incomplete_bars": True,
            "bars_1m": 0,
            "min_required_bars": min_req_bars,
        }

    taker_entry_ref = _grade_single_1m_hold_track(
        closed_bars=closed_bars,
        bar_open_secs=bar_secs,
        t_start_unix=t0_unix,
        horizon_sec=horizon_sec,
        direction=direction,
        entry_price=entry_ref_price,
        stop_distance=stop_distance,
        fee_rt=taker_fee_rt,
        funding_settlements=funding_settlements,
        min_required_bars=min_req_bars,
    )

    # --- B. Simulated Post-Only (GTX) Maker Track ([t0, t0 + 10m) fill, [t_fill, t_fill + 12h) hold) ---
    maker_track = _grade_maker_post_only_track(
        closed_bars=closed_bars,
        bar_open_secs=bar_secs,
        t_order_unix=t0_unix,
        cross_anchor_open=(anchor_hh00_bar.open if anchor_hh00_bar is not None else None),
        limit_price=entry_ref_price,
        stop_distance=stop_distance,
        direction=direction,
        horizon_sec=horizon_sec,
        maker_window_mins=maker_window_mins,
        maker_fee_primary=maker_fee_rt_primary,
        maker_fee_ex_slip=maker_fee_rt_ex_slip,
        funding_settlements=funding_settlements,
        min_required_bars=min_req_bars,
    )

    maker_hh01_latency = _grade_maker_post_only_track(
        closed_bars=closed_bars,
        bar_open_secs=bar_secs,
        t_order_unix=t0_unix + 60,
        cross_anchor_open=(bar_hh01.open if bar_hh01 is not None else None),
        limit_price=entry_ref_price,
        stop_distance=stop_distance,
        direction=direction,
        horizon_sec=horizon_sec,
        maker_window_mins=maker_window_mins,
        maker_fee_primary=maker_fee_rt_primary,
        maker_fee_ex_slip=maker_fee_rt_ex_slip,
        funding_settlements=funding_settlements,
        min_required_bars=min_req_bars,
    )

    any_incomplete = bool(taker_primary.get("incomplete_bars") or maker_track.get("incomplete_bars"))
    overall_status = "incomplete_bars" if any_incomplete else "graded"

    # Pre-hour EntryRefPrice vs Open(HH:00) drift in bps (positive = adverse drift for trade direction)
    entry_drift_bps = None
    if anchor_hh00_bar is not None and entry_ref_price > 0:
        raw_diff_bps = ((anchor_hh00_bar.open / entry_ref_price) - 1.0) * 10_000.0
        entry_drift_bps = round(raw_diff_bps if is_long else -raw_diff_bps, 3)

    return {
        "status": overall_status,
        "incomplete_bars": any_incomplete,
        "eval_hour_unix": t0_unix,
        "eval_hour_utc": fmt_utc(t0_unix),
        "symbol": signal.get("symbol", ""),
        "direction": direction,
        "bucket_id": signal.get("bucket_id", BUCKET_B1),
        "hh00_exact_bar_present": hh00_exact_present,
        "open_hh00_price": anchor_hh00_bar.open if anchor_hh00_bar is not None else None,
        "open_hh01_price": bar_hh01.open if bar_hh01 is not None else None,
        "stored_entry_ref_price": entry_ref_price,
        "adverse_entry_drift_bps": entry_drift_bps,
        "taker_open_hh00": taker_primary,
        "taker_open_hh01_sensitivity": taker_hh01,
        "taker_stored_entry_ref_comparison": taker_entry_ref,
        "maker_10m": maker_track,
        "maker_10m_hh01_sensitivity": maker_hh01_latency,
        "stored_db_grade": {
            "status": signal.get("status"),
            "taker_gross_r": signal.get("taker_gross_r"),
            "taker_net_r": signal.get("taker_net_r"),
            "maker_sim_status": signal.get("maker_sim_status"),
            "maker_fill_time_unix": signal.get("maker_fill_time_unix"),
            "maker_gross_r": signal.get("maker_gross_r"),
            "maker_net_r": signal.get("maker_net_r"),
            "graded_bars_1m": signal.get("graded_bars_1m"),
        },
    }


def _grade_maker_post_only_track(
    closed_bars: Sequence[KlineBar],
    bar_open_secs: Sequence[int],
    t_order_unix: int,
    cross_anchor_open: float | None,
    limit_price: float,
    stop_distance: float,
    direction: str,
    horizon_sec: int,
    maker_window_mins: int,
    maker_fee_primary: float,
    maker_fee_ex_slip: float,
    funding_settlements: Sequence[FundingSettlement | dict[str, Any]],
    min_required_bars: int,
) -> dict[str, Any]:
    """Simulates a 10m Post-Only (`GTX`) Maker order + 12h `[t_fill, t_fill+12h)` hold path."""
    if limit_price <= 0 or stop_distance <= 0:
        return {"filled": False, "status": "invalid_geometry", "incomplete_bars": False}

    is_long = direction == "long"
    win_end_unix = t_order_unix + maker_window_mins * ONE_MIN_SEC
    i0 = bisect.bisect_left(bar_open_secs, t_order_unix)
    i1 = bisect.bisect_right(bar_open_secs, win_end_unix - ONE_MIN_SEC)
    maker_win = closed_bars[i0:i1]
    if not maker_win or cross_anchor_open is None:
        return {"filled": False, "status": "incomplete_bars", "incomplete_bars": True, "bars_1m": 0}

    # -5022 GTX wouldCross check anchored to Open(HH:00:00) (or Open(HH:01:00) for latency track)
    would_cross = (is_long and cross_anchor_open < limit_price) or (
        not is_long and cross_anchor_open > limit_price
    )
    if would_cross:
        return {
            "filled": False,
            "status": "rejected_would_cross",
            "incomplete_bars": False,
            "cross_anchor_open": cross_anchor_open,
            "limit_price": limit_price,
        }

    fill_unix: int | None = None
    for b in maker_win:
        touched = (is_long and b.low <= limit_price) or (not is_long and b.high >= limit_price)
        if touched:
            fill_unix = b.open_time_sec
            break

    if fill_unix is None:
        return {
            "filled": False,
            "status": "abandoned_timeout",
            "incomplete_bars": False,
            "window_bars_1m": len(maker_win),
            "limit_price": limit_price,
        }

    hold = _grade_single_1m_hold_track(
        closed_bars=closed_bars,
        bar_open_secs=bar_open_secs,
        t_start_unix=fill_unix,
        horizon_sec=horizon_sec,
        direction=direction,
        entry_price=limit_price,
        stop_distance=stop_distance,
        fee_rt=maker_fee_primary,
        funding_settlements=funding_settlements,
        min_required_bars=min_required_bars,
        extra_fee_sensitivities={
            "net_r_7_0bps_ex_slip": maker_fee_ex_slip,
            "net_r_legacy_5_0bps": MAKER_ROUND_TRIP_FEE_LEGACY_5BPS,
        },
    )
    if hold.get("incomplete_bars"):
        return {
            "filled": True,
            "status": "incomplete_bars",
            "incomplete_bars": True,
            "fill_time_unix": fill_unix,
            "fill_delay_mins": (fill_unix - t_order_unix) // 60,
            "bars_1m": hold.get("bars_1m", 0),
            "min_required_bars": min_required_bars,
        }

    return {
        "filled": True,
        "status": "filled",
        "incomplete_bars": False,
        "fill_time_unix": fill_unix,
        "fill_delay_mins": (fill_unix - t_order_unix) // 60,
        "limit_price": limit_price,
        "stop_loss": hold["stop_loss"],
        "stop_pct": hold["stop_pct"],
        "exit_reason": hold["exit_reason"],
        "exit_price": hold["exit_price"],
        "exit_time_unix": hold["exit_time_unix"],
        "bars_1m": hold["bars_1m"],
        "gross_r": hold["gross_r"],
        "funding_r": hold["funding_r"],
        "funding_events": hold["funding_events"],
        "maker_net_r_9_5bps": hold["net_r"],
        "maker_net_r_7_0bps_ex_slip": hold["net_r_7_0bps_ex_slip"],
        "maker_net_r_legacy_5_0bps_ex_fund": hold["gross_r"] - (MAKER_ROUND_TRIP_FEE_LEGACY_5BPS / hold["stop_pct"]),
    }


# ==============================================================================
# 4. Raw-DB Coverage, Cutover Partition & Statistical Inference Audit
# ==============================================================================

def audit_bucket_hourly_telemetry_continuity(conn: sqlite3.Connection) -> dict[str, Any]:
    """
    Audits `bucket_hourly_telemetry` continuity (`COUNT(DISTINCT eval_hour_unix)` gap check
    per D-F03) and quantifies `0/0 -> 100.0%` false-green target-cohort rows (MF-03).
    """
    tables = {
        r[0]
        for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
    }
    if "bucket_hourly_telemetry" not in tables:
        return {"table_present": False, "by_bucket": {}}

    rows = conn.execute(
        """
        SELECT bucket_id, eval_hour_unix, eligible_n, data_ready_n, global_data_ready_pct,
               target_cohort_eligible_n, target_cohort_ready_n, target_cohort_data_ready_pct,
               triggered_n, coverage_compromised, reason_counts_json
        FROM bucket_hourly_telemetry
        ORDER BY bucket_id ASC, eval_hour_unix ASC
        """
    ).fetchall()

    by_bucket_rows: dict[str, list[tuple[Any, ...]]] = defaultdict(list)
    for r in rows:
        by_bucket_rows[str(r[0])].append(r)

    summary_by_bucket: dict[str, Any] = {}
    for b_id in sorted(by_bucket_rows.keys()):
        b_rows = by_bucket_rows[b_id]
        hours = [int(r[1]) for r in b_rows]
        distinct_hours = sorted(set(hours))
        min_h = distinct_hours[0]
        max_h = distinct_hours[-1]
        expected_n = ((max_h - min_h) // 3600) + 1
        obs_set = set(distinct_hours)
        missing_hours = [h for h in range(min_h, max_h + 1, 3600) if h not in obs_set]
        dup_count = len(hours) - len(distinct_hours)
        zero_cohort_100pct = sum(
            1 for r in b_rows if int(r[5] or 0) == 0 and float(r[7] or 0.0) >= 99.9
        )
        summary_by_bucket[b_id] = {
            "total_rows": len(hours),
            "distinct_eval_hours": len(distinct_hours),
            "min_eval_hour_unix": min_h,
            "min_eval_hour_utc": fmt_utc(min_h),
            "max_eval_hour_unix": max_h,
            "max_eval_hour_utc": fmt_utc(max_h),
            "expected_contiguous_hours": expected_n,
            "missing_hours_n": len(missing_hours),
            "missing_hours_utc": [fmt_utc(h) for h in missing_hours],
            "duplicate_rows_n": dup_count,
            "continuity_ok": len(missing_hours) == 0 and dup_count == 0,
            "zero_target_cohort_100pct_hours_n": zero_cohort_100pct,
            "logged_mean_global_ready_pct": round(
                sum(float(r[4] or 0.0) for r in b_rows) / len(b_rows), 2
            ),
            "logged_mean_target_ready_pct": round(
                sum(float(r[7] or 0.0) for r in b_rows) / len(b_rows), 2
            ),
        }

    return {"table_present": True, "by_bucket": summary_by_bucket}


def detect_flow_align_oi_cutover_unix(
    symbols_by_name: dict[str, SymbolDBHistory],
    hours_grid: Sequence[int],
) -> int | None:
    """
    Auto-detects `flow_align_oi_cutover_unix` from raw `market_snapshots`:
    prior to `FLOW_ALIGN_SNAPSHOT_OI=true`, `market_snapshots.open_interest` was capped
    at Top-80 (`<= 82` symbols). Post-cutover, `>= 90%` of `$10M+` symbols (and `> 85` symbols,
    or `>= 90%` on synthetic test universes where rank >80 symbols gain snapshot OI)
    carry `market_snapshots.open_interest > 0`.
    """
    for h in hours_grid:
        elig_10m = 0
        snap_oi_present = 0
        for sh in symbols_by_name.values():
            snap = resolve_snapshot_asof(sh, float(h), float(h), MAX_SNAP_STALE_SEC)
            if snap is not None and snap.quote_volume_24h >= B2_MIN_QV_USD:
                elig_10m += 1
                if _is_finite_pos(snap.oi_base):
                    snap_oi_present += 1
        if elig_10m >= 85 and (snap_oi_present / elig_10m) >= 0.90 and snap_oi_present > 85:
            return h
    return None


def audit_raw_db_coverage(
    symbols_by_name: dict[str, SymbolDBHistory],
    hours_grid: Sequence[int],
    flow_align_oi_cutover_unix: int | None = None,
    bars_1h_by_sym: dict[str, list[KlineBar]] | None = None,
) -> dict[str, Any]:
    """
    Computes true raw-DB readiness across ALL `$10M+` (`B1`/`B2`/`B3`) and `$20M+` (`B5`)
    symbols (`OI + dOI + LS + flow`), including true coil/mover target-cohort readiness
    (remediating `MF-03` false-green `100.0%` blindness), and explicitly excludes
    `eval_hour_unix < flow_align_oi_cutover_unix + 6*3600` from `B2`/`B3`/`B5` full-universe
    OOS denominators.
    """
    bars_map = bars_1h_by_sym or {}
    detected_cutover = flow_align_oi_cutover_unix
    if detected_cutover is None:
        detected_cutover = detect_flow_align_oi_cutover_unix(symbols_by_name, hours_grid)

    clean_oos_start = (detected_cutover + OI_CUTOVER_WARMUP_SEC) if detected_cutover is not None else None

    def _new_accum() -> dict[str, int]:
        return {
            "hours_n": 0,
            "b1_elig": 0, "b1_ready": 0,
            "b2_elig_10m": 0, "b2_ready_db": 0,
            "b2_coil_elig": 0, "b2_coil_ready": 0,
            "b3_univ_10m": 0, "b3_elig_oival5m": 0, "b3_ready_db": 0,
            "b5_univ_20m": 0, "b5_ready_4domain_20m": 0,
            "b5_elig_oival8m": 0, "b5_ready_eval_db": 0,
            "b5_mover_elig": 0, "b5_mover_ready": 0,
        }

    pre_cutover = _new_accum()
    post_cutover_oos = _new_accum()

    # Pre-synthesize 1h bars once per symbol if external cache omitted
    resolved_1h: dict[str, list[KlineBar]] = {}
    for sym, sh in symbols_by_name.items():
        if sym in bars_map and bars_map[sym]:
            resolved_1h[sym] = bars_map[sym]
        else:
            resolved_1h[sym] = synthesize_1h_bars_from_snapshots(sh)

    for h in hours_grid:
        has_any_snap = False
        is_post_cutover_oos = (clean_oos_start is not None) and (h >= clean_oos_start)
        acc = post_cutover_oos if is_post_cutover_oos else pre_cutover

        for sym, sh in symbols_by_name.items():
            snap = resolve_snapshot_asof(sh, float(h), float(h), MAX_SNAP_STALE_SEC)
            if snap is None or not snap.funding_known or snap.funding_rate is None or not math.isfinite(snap.funding_rate):
                continue
            has_any_snap = True
            qv = snap.quote_volume_24h
            if qv < B1_MIN_QV_USD:
                continue

            f_slice = slice_symbol_flow_window(
                sh, h - max(FLOW_WINDOW_4H_SEC, MAX_LS_STALE_SEC) - 300, h + 300
            )
            _, _, _, ok_ls = extract_causal_closed_ls_asof(f_slice, h, MAX_LS_STALE_SEC)
            _, cnt4h, _ = extract_causal_closed_flow_4h(f_slice, h, FLOW_WINDOW_4H_SEC)
            _, cnt1h, _ = extract_causal_closed_flow_4h(f_slice, h, FLOW_WINDOW_1H_SEC)
            ok_flow_4h = cnt4h >= B2_MIN_FLOW_BUCKETS_4H
            ok_flow_1h = cnt1h >= B5_MIN_FLOW_BUCKETS_1H

            _, _, ok_oi_now = resolve_dual_table_contract_oi_asof(sh, h, float(h), h, MAX_SNAP_STALE_SEC)
            oi_6h, _, ok_oi_6h = resolve_dual_table_contract_oi_asof(
                sh, h - B2_OI_LOOKBACK_SEC, float(h), h, MAX_HIST_SNAP_STALE_SEC
            )
            oi_4h, _, ok_oi_4h = resolve_dual_table_contract_oi_asof(
                sh, h - B3_OI_LOOKBACK_SEC, float(h), h, MAX_HIST_SNAP_STALE_SEC
            )
            oi_val, has_oi_val = resolve_dual_table_oi_value_usd(sh, snap, h, MAX_SNAP_STALE_SEC)

            atr14, atr56, _, ok14, ok56 = compute_completed_1h_atrs(resolved_1h[sym], h)

            # B1 ($10M+: LS + 4h flow)
            acc["b1_elig"] += 1
            if ok_ls and ok_flow_4h:
                acc["b1_ready"] += 1

            # B2 ($10M+ with valid 24h range: OI_now + OI_6h + LS + 4h flow)
            range_ok = snap.high_24h > 0 and snap.low_24h > 0 and snap.high_24h >= snap.low_24h
            if range_ok:
                acc["b2_elig_10m"] += 1
                b2_db_ok = ok_oi_now and ok_oi_6h and oi_6h > 0 and ok_ls and ok_flow_4h
                if b2_db_ok:
                    acc["b2_ready_db"] += 1
                if ok14 and ok56 and atr14 > 0 and atr56 > 0:
                    range24 = snap.high_24h - snap.low_24h
                    if (atr14 / atr56) <= B2_ATR_COMP_MAX and (range24 / atr56) <= B2_RANGE24_ATR56_MAX:
                        acc["b2_coil_elig"] += 1
                        if b2_db_ok:
                            acc["b2_coil_ready"] += 1

            # B3 ($10M+ short overhang: OI_now + OI_4h + LS + 4h flow)
            acc["b3_univ_10m"] += 1
            b3_db_ok = has_oi_val and oi_val >= B3_MIN_OI_VAL_USD and ok_oi_now and ok_oi_4h and oi_4h > 0 and ok_ls and ok_flow_4h
            if has_oi_val and oi_val >= B3_MIN_OI_VAL_USD:
                acc["b3_elig_oival5m"] += 1
            if b3_db_ok:
                acc["b3_ready_db"] += 1

            # B5 ($20M+ flush: full 4-domain OI + dOI_4h + LS + 1h flow across ALL $20M+ symbols, plus exact evaluator DB gate)
            if qv >= B5_MIN_QV_USD:
                acc["b5_univ_20m"] += 1
                prev_4h = resolve_snapshot_asof(sh, float(h - B5_LOOKBACK_SEC), float(h), MAX_HIST_SNAP_STALE_SEC)
                b5_4domain_ok = ok_oi_now and ok_oi_4h and oi_4h > 0 and ok_ls and ok_flow_1h
                if b5_4domain_ok:
                    acc["b5_ready_4domain_20m"] += 1
                b5_eval_db_ok = (
                    has_oi_val and oi_val >= B5_MIN_OI_VAL_USD
                    and prev_4h is not None
                    and ok_oi_now and ok_oi_4h and oi_4h > 0
                    and ok_flow_1h
                )
                if has_oi_val and oi_val >= B5_MIN_OI_VAL_USD:
                    acc["b5_elig_oival8m"] += 1
                if b5_eval_db_ok:
                    acc["b5_ready_eval_db"] += 1
                # True target cohort across ALL $20M+ 4h movers (even if starved of OI!)
                if prev_4h is not None and ok14 and atr14 > 0:
                    z_dp = abs(snap.last_price - prev_4h.last_price) / atr14
                    if z_dp >= B5_DISP_ATR_MIN:
                        acc["b5_mover_elig"] += 1
                        if b5_4domain_ok and has_oi_val and oi_val >= B5_MIN_OI_VAL_USD:
                            acc["b5_mover_ready"] += 1

        if has_any_snap:
            acc["hours_n"] += 1

    def _pct(num: int, den: int) -> float | None:
        return round(100.0 * num / den, 2) if den > 0 else None

    def _format_partition(a: dict[str, int]) -> dict[str, Any]:
        return {
            "evaluated_hours_n": a["hours_n"],
            "b1_10m_plus": {
                "eligible_sym_hours": a["b1_elig"],
                "ready_sym_hours": a["b1_ready"],
                "ready_pct": _pct(a["b1_ready"], a["b1_elig"]),
            },
            "b2_10m_plus": {
                "eligible_sym_hours": a["b2_elig_10m"],
                "ready_oi_doi6h_ls_flow4h_sym_hours": a["b2_ready_db"],
                "global_ready_pct": _pct(a["b2_ready_db"], a["b2_elig_10m"]),
                "true_coil_target_eligible_sym_hours": a["b2_coil_elig"],
                "true_coil_target_ready_sym_hours": a["b2_coil_ready"],
                "true_coil_target_ready_pct": _pct(a["b2_coil_ready"], a["b2_coil_elig"]),
            },
            "b3_10m_plus": {
                "all_10m_sym_hours": a["b3_univ_10m"],
                "oival_5m_eligible_sym_hours": a["b3_elig_oival5m"],
                "ready_sym_hours": a["b3_ready_db"],
                "ready_vs_all_10m_pct": _pct(a["b3_ready_db"], a["b3_univ_10m"]),
                "ready_vs_oival5m_pct": _pct(a["b3_ready_db"], a["b3_elig_oival5m"]),
            },
            "b5_20m_plus": {
                "all_20m_sym_hours": a["b5_univ_20m"],
                "ready_4domain_oi_doi4h_ls_flow1h_sym_hours": a["b5_ready_4domain_20m"],
                "ready_4domain_vs_all_20m_pct": _pct(a["b5_ready_4domain_20m"], a["b5_univ_20m"]),
                "oival_8m_eligible_sym_hours": a["b5_elig_oival8m"],
                "ready_eval_db_sym_hours": a["b5_ready_eval_db"],
                "true_mover_target_eligible_sym_hours": a["b5_mover_elig"],
                "true_mover_target_ready_sym_hours": a["b5_mover_ready"],
                "true_mover_target_ready_pct": _pct(a["b5_mover_ready"], a["b5_mover_elig"]),
            },
        }

    return {
        "flow_align_oi_cutover_unix": detected_cutover,
        "flow_align_oi_cutover_utc": fmt_utc(detected_cutover),
        "b2_b3_b5_clean_oos_start_unix": clean_oos_start,
        "b2_b3_b5_clean_oos_start_utc": fmt_utc(clean_oos_start),
        "pre_cutover_excluded_from_b2_b3_b5_oos": _format_partition(pre_cutover),
        "post_cutover_clean_b2_b3_b5_oos": _format_partition(post_cutover_oos),
    }


# ==============================================================================
# Statistical Inference Helpers (Cluster SE, Lag-1 HAC, Randomization Null, DSR, BTC Regime)
# ==============================================================================

def _student_t_sf(t_val: float, df: int) -> float:
    """One-sided Student-t survival function P(T >= t_val) with pure-stdlib exact fallback."""
    if not math.isfinite(t_val) or df <= 0:
        return 1.0
    if _scipy_stats is not None:
        return float(_scipy_stats.t.sf(t_val, df=df))
    # Pure-stdlib regularized incomplete beta I_x(df/2, 1/2) via Lentz's continued fraction
    x = df / (df + t_val * t_val)
    ib = _reg_incomplete_beta(0.5 * df, 0.5, x)
    p_two_sided = min(1.0, max(0.0, ib))
    return 0.5 * p_two_sided if t_val >= 0 else 1.0 - 0.5 * p_two_sided


def _reg_incomplete_beta(a: float, b: float, x: float) -> float:
    if x <= 0.0:
        return 0.0
    if x >= 1.0:
        return 1.0
    lbeta = math.lgamma(a) + math.lgamma(b) - math.lgamma(a + b)
    front = math.exp(a * math.log(x) + b * math.log(1.0 - x) - lbeta)
    if x < (a + 1.0) / (a + b + 2.0):
        return front * _betacf(a, b, x) / a
    return 1.0 - front * _betacf(b, a, 1.0 - x) / b


def _betacf(a: float, b: float, x: float) -> float:
    qab = a + b
    qap = a + 1.0
    qam = a - 1.0
    c = 1.0
    d = 1.0 - qab * x / qap
    if abs(d) < 1e-30:
        d = 1e-30
    d = 1.0 / d
    h = d
    for m in range(1, 201):
        m2 = 2 * m
        aa = m * (b - m) * x / ((qam + m2) * (a + m2))
        d = 1.0 + aa * d
        if abs(d) < 1e-30:
            d = 1e-30
        c = 1.0 + aa / c
        if abs(c) < 1e-30:
            c = 1e-30
        d = 1.0 / d
        h *= d * c
        aa = -(a + m) * (qab + m) * x / ((a + m2) * (qap + m2))
        d = 1.0 + aa * d
        if abs(d) < 1e-30:
            d = 1e-30
        c = 1.0 + aa / c
        if abs(c) < 1e-30:
            c = 1e-30
        d = 1.0 / d
        delta = d * c
        h *= delta
        if abs(delta - 1.0) < 1e-14:
            break
    return h


def _sample_skew_and_raw_kurtosis(vals: Sequence[float]) -> tuple[float, float]:
    """Unbiased sample skewness (G1) and raw kurtosis (G2 + 3.0), matching scipy bias=False."""
    n = len(vals)
    if n < 3:
        return 0.0, 3.0
    mean_v = sum(vals) / n
    diffs = [v - mean_v for v in vals]
    m2 = sum(d * d for d in diffs) / n
    if m2 <= 1e-18:
        return 0.0, 3.0
    m3 = sum(d * d * d for d in diffs) / n
    g1 = m3 / (m2 ** 1.5)
    skew = (math.sqrt(n * (n - 1.0)) / (n - 2.0)) * g1
    if n < 4:
        return skew, 3.0
    m4 = sum((d * d) ** 2 for d in diffs) / n
    g2_excess = ((n - 1.0) / ((n - 2.0) * (n - 3.0))) * ((n + 1.0) * (m4 / (m2 * m2)) - 3.0 * (n - 1.0))
    return skew, g2_excess + 3.0


def compute_block_cluster_se_and_lag1(
    events: Sequence[dict[str, Any]],
    r_field: str = "net_r",
) -> dict[str, Any]:
    """
    Computes:
      1. 12h UTC block-cluster `SE_block` (`eval_hour_unix // 43200`), DEFF, `n_eff`, `t_block`
         (MULTI-ROUTE-DESIGN.md §1.1).
      2. 24h UTC block-cluster `SE_block_24h` (`eval_hour_unix // 86400`) + 12h lag-1
         adjacent-block covariance sensitivity `SE_block_lag1` (`Var + 2*Cov(B_k, B_{k+1})`
         for MA(1) 12h forward-path boundary overlap across consecutive 12h blocks, plus
         Bartlett L=1 sensitivity, MF-41(4)).
    """
    pts = [
        (int(e["eval_hour_unix"]), float(e[r_field]))
        for e in events
        if e.get(r_field) is not None and math.isfinite(float(e[r_field]))
    ]
    n = len(pts)
    if n == 0:
        return {"n": 0, "empty": True}
    vals = [p[1] for p in pts]
    r_bar = sum(vals) / n
    if n < 2:
        return {
            "n": 1,
            "empty": False,
            "mean_r": round(r_bar, 6),
            "se_iid": None,
            "se_block": None,
            "se_block_24h": None,
            "se_block_lag1": None,
            "deff_12h": 1.0,
            "deff_lag1": 1.0,
            "n_eff_12h": 1.0,
            "n_eff_lag1": 1.0,
        }

    var_iid = sum((v - r_bar) ** 2 for v in vals) / (n - 1.0)
    se_iid = math.sqrt(var_iid / n)

    def _cluster_for_width(width_sec: int) -> tuple[int, float, dict[int, float]]:
        blocks: dict[int, list[float]] = defaultdict(list)
        for h_unix, val in pts:
            blocks[h_unix // width_sec].append(val)
        g = len(blocks)
        residuals = {b_id: (sum(b_vals) - len(b_vals) * r_bar) for b_id, b_vals in blocks.items()}
        if g < 2 or se_iid <= 0:
            return g, se_iid, residuals
        sq_sum = sum(u * u for u in residuals.values())
        var_cl = (g / (g - 1.0)) * sq_sum / (n * n)
        return g, max(se_iid, math.sqrt(max(0.0, var_cl))), residuals

    g12, se_block_12h, resid_12h = _cluster_for_width(43200)
    g24, se_block_24h, _ = _cluster_for_width(86400)

    # Lag-1 adjacent 12h block covariance term: sum_{k} u_k * u_{k+1} for consecutive 12h blocks
    adj_cross_sum = 0.0
    adj_pairs_n = 0
    for b_id, u_k in resid_12h.items():
        if (b_id + 1) in resid_12h:
            adj_cross_sum += u_k * resid_12h[b_id + 1]
            adj_pairs_n += 1

    if g12 >= 2 and se_iid > 0:
        scale = (g12 / (g12 - 1.0)) / (n * n)
        sq_sum_12 = sum(u * u for u in resid_12h.values())
        # MA(1) truncated lag-1: Var + 2 * Cov(B_k, B_{k+1}), conservatively floored at max(se_block_12h, se_block_24h)
        var_ma1 = scale * (sq_sum_12 + 2.0 * adj_cross_sum)
        var_bartlett1 = scale * (sq_sum_12 + 1.0 * adj_cross_sum)
        se_ma1_raw = math.sqrt(max(0.0, var_ma1))
        se_bartlett1 = max(se_iid, math.sqrt(max(0.0, var_bartlett1)))
        se_block_lag1 = max(se_block_12h, se_block_24h, se_ma1_raw)
    else:
        se_bartlett1 = se_block_12h
        se_block_lag1 = max(se_block_12h, se_block_24h)

    deff_12h = ((se_block_12h / se_iid) ** 2) if se_iid > 0 else 1.0
    deff_lag1 = ((se_block_lag1 / se_iid) ** 2) if se_iid > 0 else 1.0
    n_eff_12h = n / max(1.0, deff_12h)
    n_eff_lag1 = n / max(1.0, deff_lag1)

    t_block_12h = (r_bar / se_block_12h) if se_block_12h > 0 else 0.0
    t_block_lag1 = (r_bar / se_block_lag1) if se_block_lag1 > 0 else 0.0
    df_12 = max(1, g12 - 1)
    df_lag1 = max(1, min(g12, g24) - 1) if min(g12, g24) >= 2 else df_12

    return {
        "n": n,
        "empty": False,
        "mean_r": round(r_bar, 6),
        "se_iid": round(se_iid, 6),
        "n_blocks_12h": g12,
        "se_block": round(se_block_12h, 6),
        "deff_12h": round(deff_12h, 4),
        "n_eff": round(n_eff_12h, 2),
        "t_block_12h": round(t_block_12h, 4),
        "p_block_12h_1s": round(_student_t_sf(t_block_12h, df_12), 6),
        "n_blocks_24h": g24,
        "se_block_24h": round(se_block_24h, 6),
        "adjacent_12h_pairs_n": adj_pairs_n,
        "adjacent_12h_cross_product": round(adj_cross_sum, 6),
        "se_block_bartlett_l1": round(se_bartlett1, 6),
        "se_block_lag1": round(se_block_lag1, 6),
        "deff_lag1": round(deff_lag1, 4),
        "n_eff_lag1": round(n_eff_lag1, 2),
        "t_block_lag1": round(t_block_lag1, 4),
        "p_block_lag1_1s": round(_student_t_sf(t_block_lag1, df_lag1), 6),
    }


def expected_max_sharpe(n_trials: int, sr_std: float) -> float:
    """Bailey & López de Prado (2014) expected maximum Sharpe across `n_trials` unskilled trials."""
    if n_trials < 1:
        raise ValueError("n_trials must be >= 1")
    if sr_std < 0:
        raise ValueError("sr_std must be >= 0")
    if n_trials == 1 or sr_std == 0.0:
        return 0.0
    a = STD_NORM.inv_cdf(1.0 - 1.0 / n_trials)
    b = STD_NORM.inv_cdf(1.0 - 1.0 / (n_trials * math.e))
    return float(sr_std * ((1.0 - EULER_GAMMA) * a + EULER_GAMMA * b))


def compute_deflated_sharpe_ratio(
    returns_r: Sequence[float],
    n_eff: float,
    m_total: int = MIN_DSR_TRIALS_M,
    sr_std_trials: float = 0.15,
) -> dict[str, Any]:
    """
    Computes `DSR(M_total >= 15, n_eff)` per Bailey & López de Prado (2014) and `qtmath`.
    Enforces `M_total >= 15` to account for historical P46/P47/Multi-Route trial multiplicity.
    """
    eff_m = max(MIN_DSR_TRIALS_M, int(m_total))
    clean = [float(x) for x in returns_r if x is not None and math.isfinite(float(x))]
    n = len(clean)
    if n < 2:
        return {"n": n, "m_total": eff_m, "dsr_neff": None, "per_trade_sharpe": None}

    mean_r = sum(clean) / n
    sd_r = math.sqrt(sum((x - mean_r) ** 2 for x in clean) / (n - 1.0))
    if sd_r <= 1e-12:
        return {"n": n, "m_total": eff_m, "dsr_neff": None, "per_trade_sharpe": 0.0}

    sr = mean_r / sd_r
    skew, kurt_raw = _sample_skew_and_raw_kurtosis(clean)
    eff_sr_std = max(0.05, float(sr_std_trials))
    sr0 = expected_max_sharpe(eff_m, eff_sr_std)

    eff_n = max(2.0, float(n_eff))
    var_sr = 1.0 - skew * sr + ((kurt_raw - 1.0) / 4.0) * (sr * sr)
    if var_sr <= 1e-12:
        var_sr = 1.0
    z_neff = (sr - sr0) * math.sqrt(eff_n - 1.0) / math.sqrt(var_sr)
    z_iid = (sr - sr0) * math.sqrt(n - 1.0) / math.sqrt(var_sr)
    z_psr0 = sr * math.sqrt(eff_n - 1.0) / math.sqrt(var_sr)

    return {
        "n_obs": n,
        "n_eff_used": round(eff_n, 2),
        "m_total": eff_m,
        "sr_std_trials": round(eff_sr_std, 4),
        "expected_max_sr0": round(sr0, 4),
        "per_trade_sharpe": round(sr, 4),
        "skew": round(skew, 4),
        "kurtosis_raw": round(kurt_raw, 4),
        "psr_vs_zero_neff": round(float(STD_NORM.cdf(z_psr0)), 4),
        "dsr_neff": round(float(STD_NORM.cdf(z_neff)), 4),
        "dsr_iid": round(float(STD_NORM.cdf(z_iid)), 4),
    }


def run_timestamp_matched_randomization_null(
    events: Sequence[dict[str, Any]],
    null_pool_by_hour: dict[int, Sequence[dict[str, Any]]],
    n_draws: int = DEFAULT_RANDOMIZATION_DRAWS,
    seed: int = 42,
    taker_fee_rt: float = TAKER_ROUND_TRIP_FEE,
) -> dict[str, Any]:
    """
    Timestamp- & direction-matched conditional randomization null (`B = 2,000`, Design §1.3).
    For each triggered event `(t_i, sym_i, dir_i)`, draws a random non-triggered eligible
    universe symbol at exact hour `t_i` and direction `dir_i` across `B = 2,000` synthetic books.
    """
    trig_by_hd: dict[tuple[int, str], set[str]] = defaultdict(set)
    for e in events:
        trig_by_hd[(int(e["eval_hour_unix"]), str(e["direction"]).lower())].add(str(e["symbol"]))

    event_pools: list[tuple[list[float], list[float]]] = []
    obs_gross: list[float] = []
    obs_net: list[float] = []

    for e in events:
        if e.get("gross_r") is None:
            continue
        h = int(e["eval_hour_unix"])
        d = str(e["direction"]).lower()
        cands_raw = null_pool_by_hour.get(h, ())
        if not cands_raw:
            continue
        excl = trig_by_hd[(h, d)]
        cands = [c for c in cands_raw if str(c["symbol"]) not in excl]
        if not cands:
            cands = list(cands_raw)
        g_list: list[float] = []
        n_list: list[float] = []
        for c in cands:
            g_val = float(c["long_gross_r"] if d == "long" else c["short_gross_r"])
            sp_val = max(1e-6, float(c["stop_pct"]))
            g_list.append(g_val)
            n_list.append(g_val - (taker_fee_rt / sp_val))
        event_pools.append((g_list, n_list))
        obs_gross.append(float(e["gross_r"]))
        obs_net.append(float(e.get("net_ex_funding_r", float(e["gross_r"]) - (taker_fee_rt / float(e["stop_pct"])))))

    m_ev = len(event_pools)
    if m_ev == 0 or n_draws <= 0:
        return {"n_matched": 0, "n_draws": n_draws}

    rng = random.Random(seed)
    sim_gross = [0.0] * n_draws
    sim_net = [0.0] * n_draws
    for g_pool, n_pool in event_pools:
        pool_len = len(g_pool)
        for b_idx in range(n_draws):
            pick = rng.randrange(pool_len)
            sim_gross[b_idx] += g_pool[pick]
            sim_net[b_idx] += n_pool[pick]

    sim_gross = [v / m_ev for v in sim_gross]
    sim_net = [v / m_ev for v in sim_net]
    obs_g_mean = sum(obs_gross) / m_ev
    obs_n_mean = sum(obs_net) / m_ev
    null_g_mean = sum(sim_gross) / n_draws
    null_n_mean = sum(sim_net) / n_draws

    p_gross = (1 + sum(1 for v in sim_gross if v >= obs_g_mean)) / (n_draws + 1)
    p_net = (1 + sum(1 for v in sim_net if v >= obs_n_mean)) / (n_draws + 1)

    return {
        "n_matched": m_ev,
        "n_draws": n_draws,
        "obs_gross_mean_r": round(obs_g_mean, 4),
        "null_gross_mean_r": round(null_g_mean, 4),
        "excess_gross_vs_null_r": round(obs_g_mean - null_g_mean, 4),
        "p_rand_gross_1s": round(p_gross, 4),
        "obs_fee_net_mean_r": round(obs_n_mean, 4),
        "null_fee_net_mean_r": round(null_n_mean, 4),
        "excess_fee_net_vs_null_r": round(obs_n_mean - null_n_mean, 4),
        "p_rand_fee_net_1s": round(p_net, 4),
    }


def build_universe_12h_null_pool(
    symbols_by_name: dict[str, SymbolDBHistory],
    target_hours: Iterable[int],
    bars_1h_by_sym: dict[str, list[KlineBar]] | None = None,
    max_closed_unix: int | None = None,
) -> tuple[dict[int, list[dict[str, Any]]], str]:
    """
    Precomputes 12h SL1+12h forward `(long_gross_r, short_gross_r, stop_pct)` outcomes across
    all `$10M+` universe symbols at `target_hours` for the `B = 2,000` randomization null.
    Uses completed 1h OHLC bars when available (algebraically identical to 1m for SL1+12h),
    falling back to 5m `market_snapshots`-synthesized 1h bars in pure-offline mode.
    """
    bars_map = bars_1h_by_sym or {}
    used_external = bool(bars_map)
    resolved_1h: dict[str, list[KlineBar]] = {}
    resolved_1h_t: dict[str, list[int]] = {}
    for sym, sh in symbols_by_name.items():
        b_list = bars_map.get(sym) if (sym in bars_map and bars_map[sym]) else synthesize_1h_bars_from_snapshots(sh)
        if max_closed_unix is not None:
            b_list = [b for b in b_list if (b.open_time_sec + 3600) <= max_closed_unix]
        b_list = sorted(b_list, key=lambda b: b.open_time_ms)
        resolved_1h[sym] = b_list
        resolved_1h_t[sym] = [b.open_time_sec for b in b_list]

    pool: dict[int, list[dict[str, Any]]] = {}
    for h in sorted(set(int(x) for x in target_hours)):
        if max_closed_unix is not None and (h + 12 * 3600) > max_closed_unix:
            continue
        rows_h: list[dict[str, Any]] = []
        for sym, sh in symbols_by_name.items():
            snap = resolve_snapshot_asof(sh, float(h), float(h), MAX_SNAP_STALE_SEC)
            if snap is None or snap.quote_volume_24h < B1_MIN_QV_USD or snap.last_price <= 0:
                continue
            b_list = resolved_1h[sym]
            b_times = resolved_1h_t[sym]
            atr14, _, _, ok14, _ = compute_completed_1h_atrs(b_list, h)
            if not ok14 or atr14 <= 0:
                continue
            stop_dist = B1_STOP_ATR_MULT * atr14
            entry = snap.last_price
            stop_pct = stop_dist / entry
            if stop_pct <= 0 or (entry - stop_dist) <= 0:
                continue

            i0 = bisect.bisect_left(b_times, h)
            i1 = bisect.bisect_right(b_times, h + 11 * 3600)
            fwd = b_list[i0:i1]
            if len(fwd) < 11:
                continue
            sl_l = entry - stop_dist
            sl_s = entry + stop_dist
            hit_l = any(b.low <= sl_l for b in fwd)
            hit_s = any(b.high >= sl_s for b in fwd)
            exit_c = fwd[-1].close
            r_long = -1.0 if hit_l else ((exit_c - entry) / stop_dist)
            r_short = -1.0 if hit_s else ((entry - exit_c) / stop_dist)
            rows_h.append(
                {
                    "symbol": sym,
                    "long_gross_r": r_long,
                    "short_gross_r": r_short,
                    "stop_pct": stop_pct,
                }
            )
        if rows_h:
            pool[h] = rows_h

    src = "klines_1h_cache" if used_external else "db_5m_synthesized_1h"
    return pool, src


def classify_btc_4h_regime(btc_4h_bars: Sequence[KlineBar], eval_hour_unix: int) -> str:
    """
    Locked P47 3-state BTC 4h EMA20/EMA50 regime clock (`P47-PREREGISTRATION.md:34` & `p47_screen.py:115-130`).
    Uses strictly completed 4h bars (`open_time_sec + 14400 <= eval_hour_unix`).
    """
    closed = [
        b for b in btc_4h_bars
        if (b.open_time_sec + 4 * 3600) <= eval_hour_unix and b.close > 0
    ]
    closed.sort(key=lambda b: b.open_time_ms)
    if len(closed) < 55:
        return "range"
    closes = [b.close for b in closed]

    def _ema(vals: Sequence[float], period: int) -> float:
        k = 2.0 / (period + 1.0)
        e = vals[0]
        for v in vals[1:]:
            e = v * k + e * (1.0 - k)
        return e

    e20 = _ema(closes, 20)
    e50 = _ema(closes, 50)
    last = closes[-1]
    if last > e50 and e20 > e50:
        return "up"
    if last < e50 and e20 < e50:
        return "down"
    return "range"


def audit_btc_regime_diversity(
    events: Sequence[dict[str, Any]],
    btc_4h_bars: Sequence[KlineBar],
    min_regimes: int = MIN_BTC_REGIMES_REQUIRED,
    min_non_modal_triggers: int = MIN_NON_MODAL_REGIME_TRIGGERS,
) -> dict[str, Any]:
    """
    Evaluates BTC 4h regime diversity (`>= 2` distinct regimes AND `>= 15` non-modal triggers).
    Enforces the Audit §2 #3 Asymmetry Rule: single-regime dominance cannot confirm a PASS.
    """
    counts = {"up": 0, "down": 0, "range": 0}
    r_by_reg: dict[str, list[float]] = {"up": [], "down": [], "range": []}
    for e in events:
        reg = e.get("btc_regime") or classify_btc_4h_regime(btc_4h_bars, int(e["eval_hour_unix"]))
        if reg not in counts:
            reg = "range"
        counts[reg] += 1
        if e.get("net_r") is not None and math.isfinite(float(e["net_r"])):
            r_by_reg[reg].append(float(e["net_r"]))

    total = sum(counts.values())
    distinct_sampled = sum(1 for c in counts.values() if c > 0)
    modal_regime = max(counts.items(), key=lambda kv: kv[1])[0] if total > 0 else "none"
    modal_count = max(counts.values()) if total > 0 else 0
    non_modal_count = total - modal_count
    passes = (distinct_sampled >= min_regimes) and (non_modal_count >= min_non_modal_triggers)

    mean_by_reg = {
        reg: (round(sum(vals) / len(vals), 4) if vals else None)
        for reg, vals in r_by_reg.items()
    }
    return {
        "total_triggers": total,
        "counts_by_regime": counts,
        "mean_net_r_by_regime": mean_by_reg,
        "distinct_regimes_sampled": distinct_sampled,
        "modal_regime": modal_regime,
        "modal_triggers": modal_count,
        "non_modal_triggers": non_modal_count,
        "min_regimes_required": min_regimes,
        "min_non_modal_required": min_non_modal_triggers,
        "passes_diversity_gate": passes,
    }


# ==============================================================================
# Cache & Optional Serial Rate-Limited Public Market-Data Loader
# ==============================================================================

class PublicBinanceCacheLoader:
    """
    Reads cached `1m`, `1h`, `4h` (BTCUSDT), and `fundingRate` JSON files from `cache_dir`,
    and optionally fetches missing closed intervals serially (`<= 4.5 req/s`) when
    `allow_network=True`. Never writes to SQLite.
    """

    def __init__(self, cache_dir: str | None, allow_network: bool = False, min_interval_sec: float = 0.22):
        self.cache_dir = os.path.abspath(cache_dir) if cache_dir else None
        self.allow_network = allow_network
        self.min_interval_sec = max(0.20, min_interval_sec)
        self._last_req_ts = 0.0
        self.http_requests = 0

    def _get_json(self, url: str) -> Any:
        if not self.allow_network:
            return None
        elapsed = time.monotonic() - self._last_req_ts
        if elapsed < self.min_interval_sec:
            time.sleep(self.min_interval_sec - elapsed)
        req = urllib.request.Request(url, headers={"User-Agent": "nofx-verdict-1216-audit/1.0"})
        try:
            with urllib.request.urlopen(req, timeout=20) as resp:
                self._last_req_ts = time.monotonic()
                self.http_requests += 1
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            self._last_req_ts = time.monotonic()
            if exc.code in (418, 429):
                # Hard stop network fetches on rate-limit signal to protect shared egress IP
                self.allow_network = False
            return None
        except Exception:
            self._last_req_ts = time.monotonic()
            return None

    def _parse_cached_kline_doc(self, raw_doc: Any) -> list[KlineBar]:
        rows = raw_doc.get("bars", []) if isinstance(raw_doc, dict) else raw_doc
        out: list[KlineBar] = []
        if not isinstance(rows, list):
            return out
        for k in rows:
            if isinstance(k, list) and len(k) >= 5:
                out.append(KlineBar(int(k[0]), float(k[1]), float(k[2]), float(k[3]), float(k[4])))
            elif isinstance(k, dict):
                ot_ms = (
                    int(k["open_time_ms"]) if "open_time_ms" in k
                    else (int(k["openTime"]) if "openTime" in k else int(k["t"]) * 1000)
                )
                out.append(
                    KlineBar(
                        open_time_ms=ot_ms,
                        open=float(k.get("open", k.get("o", k.get("c", 0.0)))),
                        high=float(k.get("high", k.get("h", 0.0))),
                        low=float(k.get("low", k.get("l", 0.0))),
                        close=float(k.get("close", k.get("c", 0.0))),
                    )
                )
        return out

    def load_klines(
        self,
        symbol: str,
        interval: str,
        start_unix: int,
        end_unix: int,
    ) -> list[KlineBar]:
        bars_by_ms: dict[int, KlineBar] = {}
        cache_file = None
        if self.cache_dir:
            sub = f"klines_{interval}"
            cache_file = os.path.join(self.cache_dir, sub, f"{symbol}.json")
            alt_btc = os.path.join(self.cache_dir, "btc_4h.json") if (symbol == "BTCUSDT" and interval == "4h") else None
            for cand in (cache_file, alt_btc):
                if cand and os.path.isfile(cand):
                    try:
                        with open(cand, encoding="utf-8") as f:
                            for b in self._parse_cached_kline_doc(json.load(f)):
                                bars_by_ms[b.open_time_ms] = b
                    except Exception:
                        pass

        step_ms = {"1m": 60_000, "1h": 3_600_000, "4h": 14_400_000}.get(interval, 60_000)
        need_start_ms = start_unix * 1000
        need_end_ms = end_unix * 1000
        have_in_range = sum(
            1 for ms in bars_by_ms if need_start_ms <= ms < need_end_ms
        )
        expected_bars = max(1, (need_end_ms - need_start_ms) // step_ms)

        if self.allow_network and have_in_range < int(0.95 * expected_bars):
            cur_ms = need_start_ms
            qsym = urllib.parse.quote(symbol)
            fetched_any = False
            while cur_ms < need_end_ms and self.allow_network:
                url = (
                    f"{FAPI_BASE_URL}/fapi/v1/klines?symbol={qsym}&interval={interval}"
                    f"&startTime={cur_ms}&endTime={need_end_ms}&limit=1500"
                )
                raw = self._get_json(url)
                if not isinstance(raw, list) or not raw:
                    break
                for k in raw:
                    ot = int(k[0])
                    bars_by_ms[ot] = KlineBar(ot, float(k[1]), float(k[2]), float(k[3]), float(k[4]))
                fetched_any = True
                last_ms = int(raw[-1][0])
                if len(raw) < 1500 or last_ms < cur_ms:
                    break
                cur_ms = last_ms + step_ms

            if fetched_any and cache_file:
                os.makedirs(os.path.dirname(cache_file), exist_ok=True)
                serial_bars = [
                    {"t": b.open_time_sec, "o": b.open, "h": b.high, "l": b.low, "c": b.close}
                    for _, b in sorted(bars_by_ms.items())
                ]
                tmp_p = f"{cache_file}.tmp.{os.getpid()}"
                with open(tmp_p, "w", encoding="utf-8") as f:
                    json.dump({"symbol": symbol, "interval": interval, "bars": serial_bars}, f)
                os.replace(tmp_p, cache_file)

        return [bars_by_ms[k] for k in sorted(bars_by_ms.keys())]

    def load_funding(self, symbol: str, start_unix: int, end_unix: int) -> list[FundingSettlement]:
        by_ts: dict[int, FundingSettlement] = {}
        cache_file = os.path.join(self.cache_dir, "funding", f"{symbol}.json") if self.cache_dir else None
        if cache_file and os.path.isfile(cache_file):
            try:
                with open(cache_file, encoding="utf-8") as f:
                    raw_doc = json.load(f)
                rows = raw_doc if isinstance(raw_doc, list) else raw_doc.get("rows", [])
                for r in rows:
                    ts_u = int(r["ts_unix"]) if "ts_unix" in r else (
                        int(r["fundingTime"]) // 1000 if "fundingTime" in r else int(r["t"])
                    )
                    rate = float(r["rate"] if "rate" in r else r["fundingRate"])
                    mp_raw = r.get("mark_price", r.get("markPrice"))
                    mp = float(mp_raw) if (mp_raw is not None and str(mp_raw) != "" and float(mp_raw) > 0) else None
                    by_ts[ts_u] = FundingSettlement(ts_unix=ts_u, rate=rate, mark_price=mp)
            except Exception:
                pass

        if self.allow_network and not any(start_unix <= t <= end_unix for t in by_ts):
            qsym = urllib.parse.quote(symbol)
            cur_ms = max(0, (start_unix - 8 * 3600) * 1000)
            end_ms = (end_unix + 3600) * 1000
            fetched_any = False
            while cur_ms < end_ms and self.allow_network:
                url = (
                    f"{FAPI_BASE_URL}/fapi/v1/fundingRate?symbol={qsym}"
                    f"&startTime={cur_ms}&endTime={end_ms}&limit=1000"
                )
                raw = self._get_json(url)
                if not isinstance(raw, list) or not raw:
                    break
                for r in raw:
                    ts_u = int(r["fundingTime"]) // 1000
                    rate = float(r["fundingRate"])
                    mp_raw = r.get("markPrice")
                    mp = float(mp_raw) if (mp_raw is not None and str(mp_raw) != "" and float(mp_raw) > 0) else None
                    by_ts[ts_u] = FundingSettlement(ts_unix=ts_u, rate=rate, mark_price=mp)
                fetched_any = True
                last_ms = int(raw[-1]["fundingTime"])
                if len(raw) < 1000 or last_ms <= cur_ms:
                    break
                cur_ms = last_ms + 1000

            if fetched_any and cache_file:
                os.makedirs(os.path.dirname(cache_file), exist_ok=True)
                serial = [
                    {"t": r.ts_unix, "rate": r.rate, "mark_price": r.mark_price}
                    for _, r in sorted(by_ts.items())
                ]
                tmp_p = f"{cache_file}.tmp.{os.getpid()}"
                with open(tmp_p, "w", encoding="utf-8") as f:
                    json.dump(serial, f)
                os.replace(tmp_p, cache_file)

        return [by_ts[k] for k in sorted(by_ts.keys())]


# ==============================================================================
# SQLite Snapshot Loader (Read-Only)
# ==============================================================================

def load_sqlite_audit_dataset(
    conn: sqlite3.Connection,
    window_start_unix: int,
    window_end_unix: int,
) -> dict[str, Any]:
    """Loads bounded `market_snapshots`, Binance `flow_stats_snapshots`, `bucket_shadow_signals`, and telemetry."""
    tables = {
        r[0]
        for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
    }
    symbols: dict[str, SymbolDBHistory] = {}

    def _get_sym(s: str) -> SymbolDBHistory:
        key = s.strip().upper()
        obj = symbols.get(key)
        if obj is None:
            obj = SymbolDBHistory(symbol=key)
            symbols[key] = obj
        return obj

    # Load market_snapshots covering [window_start - 12d (for BTC 4h EMA50 if present), window_end + 14h]
    mkt_since_str = dt.datetime.fromtimestamp(max(0, window_start_unix - 12 * 86400), tz=UTC).strftime(
        "%Y-%m-%d %H:%M:%S"
    )
    mkt_until_str = dt.datetime.fromtimestamp(window_end_unix + 15 * 3600, tz=UTC).strftime(
        "%Y-%m-%d %H:%M:%S"
    )
    mkt_rows_count = 0
    max_snapshot_ts = 0.0
    min_snapshot_ts: float | None = None

    if "market_snapshots" in tables:
        mkt_cols = {r[1] for r in conn.execute("PRAGMA table_info(market_snapshots)").fetchall()}
        has_mark = "mark_price" in mkt_cols
        has_oib = "open_interest" in mkt_cols
        has_oiv = "open_interest_value" in mkt_cols
        has_hi = "high_price" in mkt_cols
        has_lo = "low_price" in mkt_cols
        has_pct = "price_change_pct" in mkt_cols
        sql_mkt = (
            f"SELECT symbol, captured_at, last_price, "
            f"{'mark_price' if has_mark else 'NULL'}, "
            f"{'high_price' if has_hi else '0'}, "
            f"{'low_price' if has_lo else '0'}, "
            f"{'price_change_pct' if has_pct else '0'}, "
            f"quote_volume, funding_rate, "
            f"{'open_interest' if has_oib else 'NULL'}, "
            f"{'open_interest_value' if has_oiv else 'NULL'} "
            f"FROM market_snapshots WHERE captured_at >= ? AND captured_at <= ?"
        )
        for sym, cap, lp, mp, hi, lo, pct, qv, fund, oib, oiv in conn.execute(
            sql_mkt, (mkt_since_str, mkt_until_str)
        ):
            if not sym or lp is None or float(lp) <= 0:
                continue
            ts_f = parse_iso_timestamp(cap)
            if min_snapshot_ts is None or ts_f < min_snapshot_ts:
                min_snapshot_ts = ts_f
            if ts_f > max_snapshot_ts:
                max_snapshot_ts = ts_f
            lp_f = float(lp)
            mp_f = float(mp) if (mp is not None and float(mp) > 0) else lp_f
            row = MarketSnapRow(
                ts=ts_f,
                last_price=lp_f,
                mark_price=mp_f,
                high_24h=float(hi or 0.0),
                low_24h=float(lo or 0.0),
                pct_24h=float(pct or 0.0),
                quote_volume_24h=float(qv or 0.0),
                funding_rate=float(fund) if fund is not None else None,
                funding_known=(fund is not None),
                oi_base=float(oib) if (oib is not None and float(oib) > 0) else None,
                oi_value_usd=float(oiv) if (oiv is not None and float(oiv) > 0) else None,
            )
            _get_sym(str(sym)).mkt_rows.append(row)
            mkt_rows_count += 1

    for sh in symbols.values():
        sh.mkt_rows.sort(key=lambda r: r.ts)
        sh.mkt_t = [r.ts for r in sh.mkt_rows]

    # Load Binance flow_stats_snapshots
    flow_rows_count = 0
    max_flow_ts = 0
    if "flow_stats_snapshots" in tables:
        f_cols = {r[1] for r in conn.execute("PRAGMA table_info(flow_stats_snapshots)").fetchall()}
        has_foi = "open_interest" in f_cols
        has_foiv = "open_interest_value" in f_cols
        has_fcreated = "created_at" in f_cols
        sql_flow = (
            f"SELECT symbol, ts, "
            f"{'open_interest' if has_foi else 'NULL'}, "
            f"{'open_interest_value' if has_foiv else 'NULL'}, "
            f"global_ls_account, top_ls_position, net_flow_quote, "
            f"{'created_at' if has_fcreated else 'NULL'} "
            f"FROM flow_stats_snapshots WHERE exchange = 'binance' AND ts >= ? AND ts <= ?"
        )
        f_since = max(0, window_start_unix - 8 * 3600)
        f_until = window_end_unix + 3600
        for sym, ts, oib, oiv, gls, tls, nf, created_raw in conn.execute(sql_flow, (f_since, f_until)):
            if not sym or ts is None:
                continue
            ts_i = int(ts)
            if ts_i > max_flow_ts:
                max_flow_ts = ts_i
            c_ts = parse_iso_timestamp(created_raw) if created_raw else None
            frow = FlowBucketRow(
                ts=ts_i,
                open_interest=float(oib) if (oib is not None and float(oib) > 0) else None,
                open_interest_value=float(oiv) if (oiv is not None and float(oiv) > 0) else None,
                global_ls_account=float(gls) if (gls is not None and float(gls) > 0) else None,
                top_ls_position=float(tls) if (tls is not None and float(tls) > 0) else None,
                net_flow_quote=float(nf) if nf is not None else None,
                created_at_ts=c_ts,
            )
            _get_sym(str(sym)).flow_rows.append(frow)
            flow_rows_count += 1

    for sh in symbols.values():
        sh.flow_rows.sort(key=lambda r: r.ts)
        sh.flow_t = [r.ts for r in sh.flow_rows]

    # Load bucket_shadow_signals
    live_signals: list[dict[str, Any]] = []
    if "bucket_shadow_signals" in tables:
        cur = conn.execute("SELECT * FROM bucket_shadow_signals ORDER BY eval_hour_unix ASC, id ASC")
        col_names = [d[0] for d in cur.description]
        for raw_row in cur.fetchall():
            rec = dict(zip(col_names, raw_row))
            rec["symbol"] = str(rec.get("symbol", "")).strip().upper()
            rec["direction"] = str(rec.get("direction", "")).strip().lower()
            rec["eval_hour_unix"] = int(rec.get("eval_hour_unix") or 0)
            trig_raw = rec.get("trigger_time")
            rec["trigger_time_unix"] = parse_iso_timestamp(trig_raw) if trig_raw else float(rec["eval_hour_unix"])
            # Extract live bucket count from features_json if present
            live_bkts = None
            live_nf = None
            try:
                feats = json.loads(rec.get("features_json") or "[]")
                if isinstance(feats, list):
                    for kv in feats:
                        if kv.get("key") == "net_flow_buckets_4h":
                            live_bkts = int(round(float(kv.get("value", 0))))
                        elif kv.get("key") == "net_flow_4h_quote":
                            live_nf = float(kv.get("value", 0.0))
            except Exception:
                pass
            rec["live_net_flow_buckets"] = live_bkts
            rec["live_net_flow_4h_quote"] = live_nf
            live_signals.append(rec)

    # Load B1 telemetry hours & reason counts
    tel_hours_b1: set[int] = set()
    tel_reasons_b1: dict[int, dict[str, int]] = {}
    if "bucket_hourly_telemetry" in tables:
        for h_u, rc_json in conn.execute(
            "SELECT eval_hour_unix, reason_counts_json FROM bucket_hourly_telemetry WHERE bucket_id = ?",
            (BUCKET_B1,),
        ):
            hi = int(h_u)
            tel_hours_b1.add(hi)
            try:
                parsed = json.loads(rc_json or "{}")
                if isinstance(parsed, dict):
                    tel_reasons_b1[hi] = {str(k): int(v) for k, v in parsed.items()}
            except Exception:
                tel_reasons_b1[hi] = {}

    return {
        "symbols": symbols,
        "live_signals": live_signals,
        "telemetry_hours_b1": tel_hours_b1,
        "telemetry_reasons_b1": tel_reasons_b1,
        "db_stats": {
            "market_snapshots_loaded": mkt_rows_count,
            "flow_stats_binance_loaded": flow_rows_count,
            "distinct_symbols": len(symbols),
            "min_snapshot_utc": fmt_utc(min_snapshot_ts),
            "max_snapshot_utc": fmt_utc(max_snapshot_ts if max_snapshot_ts > 0 else None),
            "max_snapshot_unix": int(max_snapshot_ts) if max_snapshot_ts > 0 else None,
            "max_flow_bucket_utc": fmt_utc(max_flow_ts if max_flow_ts > 0 else None),
            "live_shadow_signals_loaded": len(live_signals),
        },
    }


# ==============================================================================
# Full End-to-End Audit Pipeline & Markdown Report Formatter
# ==============================================================================

def summarize_regraded_cohort(
    regraded_rows: Sequence[dict[str, Any]],
    btc_4h_bars: Sequence[KlineBar],
    null_pool_by_hour: dict[int, Sequence[dict[str, Any]]],
    m_total_dsr: int = MIN_DSR_TRIALS_M,
    n_null_draws: int = DEFAULT_RANDOMIZATION_DRAWS,
) -> dict[str, Any]:
    """Aggregates re-graded Taker & Maker R metrics, cluster/lag-1 SE, randomization null, DSR, and BTC regime diversity."""
    total_n = len(regraded_rows)
    immature_n = sum(1 for r in regraded_rows if r["status"] == "immature")
    incomplete_n = sum(1 for r in regraded_rows if r["incomplete_bars"])

    taker_graded = [
        r for r in regraded_rows
        if r["status"] != "immature" and r.get("taker_open_hh00", {}).get("status") == "graded"
    ]
    taker_events_flat: list[dict[str, Any]] = []
    for r in taker_graded:
        tk = r["taker_open_hh00"]
        reg = classify_btc_4h_regime(btc_4h_bars, int(r["eval_hour_unix"]))
        taker_events_flat.append(
            {
                "eval_hour_unix": int(r["eval_hour_unix"]),
                "symbol": r["symbol"],
                "direction": r["direction"],
                "btc_regime": reg,
                "gross_r": tk["gross_r"],
                "net_r": tk["net_r"],
                "net_ex_funding_r": tk["net_ex_funding_r"],
                "funding_r": tk["funding_r"],
                "stop_pct": tk["stop_pct"],
            }
        )

    maker_eval = [
        r for r in regraded_rows
        if r["status"] != "immature" and not r.get("maker_10m", {}).get("incomplete_bars", False)
    ]
    maker_filled = [r for r in maker_eval if r.get("maker_10m", {}).get("status") == "filled"]
    maker_cross = sum(1 for r in maker_eval if r.get("maker_10m", {}).get("status") == "rejected_would_cross")
    maker_timeout = sum(1 for r in maker_eval if r.get("maker_10m", {}).get("status") == "abandoned_timeout")

    def _mean(vals: Sequence[float]) -> float | None:
        return round(sum(vals) / len(vals), 4) if vals else None

    t_gross = [e["gross_r"] for e in taker_events_flat]
    t_net = [e["net_r"] for e in taker_events_flat]
    t_fund = [e["funding_r"] for e in taker_events_flat]
    t_hh01 = [
        float(r["taker_open_hh01_sensitivity"]["net_r"])
        for r in regraded_rows
        if r.get("taker_open_hh01_sensitivity", {}).get("status") == "graded"
    ]
    t_eref = [
        float(r["taker_stored_entry_ref_comparison"]["net_r"])
        for r in regraded_rows
        if r.get("taker_stored_entry_ref_comparison", {}).get("status") == "graded"
    ]
    t_stored_db = [
        float(r["stored_db_grade"]["taker_net_r"])
        for r in regraded_rows
        if r.get("stored_db_grade", {}).get("taker_net_r") is not None
    ]

    m_net_95 = [float(r["maker_10m"]["maker_net_r_9_5bps"]) for r in maker_filled]
    m_net_70 = [float(r["maker_10m"]["maker_net_r_7_0bps_ex_slip"]) for r in maker_filled]
    m_net_leg5 = [float(r["maker_10m"]["maker_net_r_legacy_5_0bps_ex_fund"]) for r in maker_filled]
    m_fund = [float(r["maker_10m"]["funding_r"]) for r in maker_filled]
    m_stored_db = [
        float(r["stored_db_grade"]["maker_net_r"])
        for r in regraded_rows
        if r.get("stored_db_grade", {}).get("maker_net_r") is not None
    ]

    cluster_stats = compute_block_cluster_se_and_lag1(taker_events_flat, r_field="net_r")
    n_eff_for_dsr = float(cluster_stats.get("n_eff_lag1") or cluster_stats.get("n_eff") or len(t_net) or 1.0)
    dsr_stats = compute_deflated_sharpe_ratio(t_net, n_eff=n_eff_for_dsr, m_total=m_total_dsr)
    rand_null = run_timestamp_matched_randomization_null(
        taker_events_flat, null_pool_by_hour, n_draws=n_null_draws
    )
    regime_div = audit_btc_regime_diversity(taker_events_flat, btc_4h_bars)

    ex_top2_gross = round(sum(sorted(t_gross)[:-2]) / (len(t_gross) - 2), 4) if len(t_gross) > 2 else None

    # Pre-registered P47 Step-2 Virgin Verdict Gate evaluation (with single-regime asymmetry rule)
    taker_mean = _mean(t_net)
    maker_mean = _mean(m_net_95)
    verdict = "INSUFFICIENT_MATURED_SAMPLE"
    if len(t_net) >= 30:
        passes_return = (taker_mean is not None and taker_mean > 0.08) or (
            maker_mean is not None and len(m_net_95) >= 15 and maker_mean > 0.12
        )
        if not passes_return:
            verdict = "FALSIFIED_BELOW_THRESHOLD"
        elif not regime_div["passes_diversity_gate"]:
            verdict = "INCONCLUSIVE_EXTEND_REGIME_DIVERSITY"
        else:
            verdict = "CANDIDATE_PASS_PENDING_SUBSLICE_CHECK"

    return {
        "total_signals": total_n,
        "immature_deferred_n": immature_n,
        "incomplete_bars_flagged_n": incomplete_n,
        "taker_graded_n": len(taker_events_flat),
        "taker_open_hh00_gross_mean_r": _mean(t_gross),
        "taker_open_hh00_ex_top2_gross_r": ex_top2_gross,
        "taker_open_hh00_net_15bps_mean_r": taker_mean,
        "taker_funding_cost_mean_r": _mean(t_fund),
        "taker_open_hh01_latency_net_mean_r": _mean(t_hh01),
        "taker_entry_ref_anchor_net_mean_r": _mean(t_eref),
        "stored_db_taker_net_mean_r": _mean(t_stored_db),
        "maker_evaluable_n": len(maker_eval),
        "maker_filled_n": len(maker_filled),
        "maker_fill_rate_pct": round(100.0 * len(maker_filled) / len(maker_eval), 2) if maker_eval else None,
        "maker_rejected_would_cross_n": maker_cross,
        "maker_abandoned_timeout_n": maker_timeout,
        "maker_net_9_5bps_mean_r": maker_mean,
        "maker_net_7_0bps_ex_slip_mean_r": _mean(m_net_70),
        "maker_legacy_5_0bps_ex_fund_mean_r": _mean(m_net_leg5),
        "maker_funding_cost_mean_r": _mean(m_fund),
        "stored_db_maker_net_mean_r": _mean(m_stored_db),
        "cluster_and_lag1_inference": cluster_stats,
        "dsr": dsr_stats,
        "randomization_null_b2000": rand_null,
        "btc_4h_regime_diversity": regime_div,
        "verdict_classification": verdict,
    }


def run_verdict_1216_audit(
    db_path: str,
    window_start_unix: int = DEFAULT_VIRGIN_START_UNIX,
    window_end_unix: int = DEFAULT_VIRGIN_END_UNIX,
    subwindow_cutover_unix: int = DEFAULT_SUBWINDOW_1211_UNIX,
    flow_align_oi_cutover_unix: int | None = None,
    now_unix: int | None = None,
    cache_dir: str | None = None,
    allow_network: bool = False,
    allow_live_db: bool = False,
    m_total_dsr: int = MIN_DSR_TRIALS_M,
    n_null_draws: int = DEFAULT_RANDOMIZATION_DRAWS,
    verify_sha256: bool = True,
) -> dict[str, Any]:
    """
    Executes the complete P0-T2 read-only offline `12-16` Virgin-Window Verdict Re-Grader
    and Window/Coverage/Statistical Audit against `db_path`.
    """
    pre_fp = compute_file_fingerprint(db_path, include_sha256=verify_sha256)
    conn = open_readonly_db(db_path, allow_live_db=allow_live_db)
    try:
        dataset = load_sqlite_audit_dataset(conn, window_start_unix, window_end_unix)
        telemetry_audit = audit_bucket_hourly_telemetry_continuity(conn)
    finally:
        conn.close()

    symbols: dict[str, SymbolDBHistory] = dataset["symbols"]
    live_signals: list[dict[str, Any]] = dataset["live_signals"]
    db_max_snap = dataset["db_stats"]["max_snapshot_unix"]
    eff_now_unix = int(now_unix) if now_unix is not None else (
        int(db_max_snap) if db_max_snap is not None else int(time.time())
    )

    loader = PublicBinanceCacheLoader(cache_dir=cache_dir, allow_network=allow_network)

    # Load BTC 4h bars (cache/network -> fallback to DB BTCUSDT 5m snapshots)
    btc_4h_bars = loader.load_klines(
        "BTCUSDT", "4h", window_start_unix - 16 * 86400, max(window_end_unix, eff_now_unix)
    )
    btc_regime_source = "klines_4h_cache"
    if not btc_4h_bars and "BTCUSDT" in symbols:
        btc_4h_bars = synthesize_4h_bars_from_snapshots(symbols["BTCUSDT"])
        btc_regime_source = "db_5m_synthesized_4h"

    # Load 1h klines if cached/network enabled for triggered or universe symbols
    bars_1h_by_sym: dict[str, list[KlineBar]] = {}
    if cache_dir or allow_network:
        cand_syms = sorted(symbols.keys()) if not allow_network else sorted(
            {s["symbol"] for s in live_signals}
        )
        for sym in cand_syms:
            b1h = loader.load_klines(sym, "1h", window_start_unix - 7 * 86400, max(window_end_unix, eff_now_unix))
            if b1h:
                bars_1h_by_sym[sym] = b1h

    # 1. Causal 48-bucket B1 replay & live reconciliation
    replay_recon = replay_b1_causal_48_window(
        symbols_by_name=symbols,
        window_start_unix=window_start_unix,
        window_end_unix=window_end_unix,
        subwindow_cutover_unix=subwindow_cutover_unix,
        bars_1h_by_sym=bars_1h_by_sym,
        live_signals=live_signals,
        telemetry_hours_b1=dataset["telemetry_hours_b1"],
        telemetry_reasons_b1=dataset["telemetry_reasons_b1"],
    )

    # 2. Raw-DB Coverage Audit (B1/B2/B3/B5 + flow_align_oi_cutover_unix + 6h partition)
    cov_end = max(window_end_unix, (max(dataset["telemetry_hours_b1"]) + 3600) if dataset["telemetry_hours_b1"] else window_end_unix)
    cov_hours = [
        h for h in range(window_start_unix, cov_end, 3600)
        if db_max_snap is None or h <= db_max_snap
    ]
    coverage_audit = audit_raw_db_coverage(
        symbols_by_name=symbols,
        hours_grid=cov_hours,
        flow_align_oi_cutover_unix=flow_align_oi_cutover_unix,
        bars_1h_by_sym=bars_1h_by_sym,
    )

    # 3. Re-grade both:
    #    (i)  Causal 48-bucket replay B1 signals (Full + pre-12-11 + post-12-11)
    #    (ii) Persisted live `bucket_shadow_signals` rows (B1 and any other bucket rows)
    replay_events = replay_recon["full_window_48b_replay"]["events"]
    all_sigs_to_grade_syms = sorted(
        {str(e["symbol"]) for e in replay_events} | {str(s["symbol"]) for s in live_signals}
    )
    klines_1m_by_sym: dict[str, list[KlineBar]] = {}
    funding_by_sym: dict[str, list[FundingSettlement]] = {}

    for sym in all_sigs_to_grade_syms:
        sym_hours = [
            int(e["eval_hour_unix"]) for e in replay_events if e["symbol"] == sym
        ] + [
            int(s["eval_hour_unix"]) for s in live_signals if s["symbol"] == sym
        ]
        if not sym_hours:
            continue
        min_t = min(sym_hours) - 120
        max_t = min(eff_now_unix, max(sym_hours) + 13 * 3600)
        if max_t > min_t:
            klines_1m_by_sym[sym] = loader.load_klines(sym, "1m", min_t, max_t)
            f_rows = loader.load_funding(sym, min_t, max_t)
            if not f_rows:
                f_rows = extract_db_8h_funding_fallback(symbols.get(sym), min_t, max_t)
            funding_by_sym[sym] = f_rows

    regraded_replay_full: list[dict[str, Any]] = []
    for ev in replay_events:
        sym = str(ev["symbol"])
        rg = regrade_shadow_signal_1m(
            signal=ev,
            klines_1m=klines_1m_by_sym.get(sym, ()),
            now_unix=eff_now_unix,
            funding_settlements=funding_by_sym.get(sym, ()),
        )
        rg["subwindow"] = ev["subwindow"]
        regraded_replay_full.append(rg)

    regraded_live_b1: list[dict[str, Any]] = []
    regraded_live_other: dict[str, list[dict[str, Any]]] = defaultdict(list)
    for sig in live_signals:
        sym = str(sig["symbol"])
        rg = regrade_shadow_signal_1m(
            signal=sig,
            klines_1m=klines_1m_by_sym.get(sym, ()),
            now_unix=eff_now_unix,
            funding_settlements=funding_by_sym.get(sym, ()),
        )
        if sig.get("bucket_id") == BUCKET_B1:
            regraded_live_b1.append(rg)
        else:
            regraded_live_other[str(sig.get("bucket_id"))].append(rg)

    # Build universe 12h randomization null pool across all triggered hours
    all_trig_hours = {int(e["eval_hour_unix"]) for e in replay_events} | {
        int(s["eval_hour_unix"]) for s in live_signals
    }
    null_pool, null_source = build_universe_12h_null_pool(
        symbols_by_name=symbols,
        target_hours=all_trig_hours,
        bars_1h_by_sym=bars_1h_by_sym,
        max_closed_unix=eff_now_unix,
    )

    regraded_pre1211 = [r for r in regraded_replay_full if int(r["eval_hour_unix"]) < subwindow_cutover_unix]
    regraded_post1211 = [r for r in regraded_replay_full if int(r["eval_hour_unix"]) >= subwindow_cutover_unix]

    cohort_summaries = {
        "full_1210_1216_causal_48b": summarize_regraded_cohort(
            regraded_replay_full, btc_4h_bars, null_pool, m_total_dsr, n_null_draws
        ),
        "pre_1211_pool_top50": summarize_regraded_cohort(
            regraded_pre1211, btc_4h_bars, null_pool, m_total_dsr, n_null_draws
        ),
        "post_1211_shadow_10m_plus": summarize_regraded_cohort(
            regraded_post1211, btc_4h_bars, null_pool, m_total_dsr, n_null_draws
        ),
        "live_bucket_shadow_signals_b1": summarize_regraded_cohort(
            regraded_live_b1, btc_4h_bars, null_pool, m_total_dsr, n_null_draws
        ),
    }

    post_fp = compute_file_fingerprint(db_path, include_sha256=verify_sha256)
    assert_file_untouched(pre_fp, post_fp)

    return {
        "generated_at_utc": fmt_utc(time.time()),
        "as_of_now_unix": eff_now_unix,
        "as_of_now_utc": fmt_utc(eff_now_unix),
        "db_immutability_proof": {
            "readonly_uri_enforced": True,
            "pragma_query_only": 1,
            "before": pre_fp,
            "after": post_fp,
            "unchanged": True,
        },
        "data_sources": {
            "http_requests_made": loader.http_requests,
            "btc_4h_regime_source": btc_regime_source,
            "null_universe_12h_source": null_source,
            "db_stats": dataset["db_stats"],
        },
        "causal_replay_and_reconciliation": replay_recon,
        "cohort_regraded_summaries": cohort_summaries,
        "telemetry_continuity_audit": telemetry_audit,
        "raw_db_coverage_audit": coverage_audit,
        "regraded_signals": {
            "causal_48b_replay": regraded_replay_full,
            "live_shadow_b1": regraded_live_b1,
            "live_shadow_other_buckets": dict(regraded_live_other),
        },
    }


def render_markdown_report(result: dict[str, Any]) -> str:
    """Formats the structured audit result into side-by-side Markdown tables."""
    fp = result["db_immutability_proof"]["before"]
    recon = result["causal_replay_and_reconciliation"]
    cohorts = result["cohort_regraded_summaries"]
    tel = result["telemetry_continuity_audit"]
    cov = result["raw_db_coverage_audit"]

    def _f(val: Any, fmt_str: str = "{:+.4f}") -> str:
        if val is None or (isinstance(val, float) and not math.isfinite(val)):
            return "N/A"
        if isinstance(val, (int, float)):
            return fmt_str.format(val)
        return str(val)

    lines: list[str] = [
        "# NOFX 12-16 Virgin-Window Read-Only Verdict Re-Grader & Coverage Audit",
        "",
        f"- **Snapshot DB:** `{fp['path']}` (`{fp['size_bytes']}` bytes, SHA-256 `{fp['sha256'] or 'skipped'}` — **unchanged verified**)",
        f"- **Evaluation Maturity Clock (`now_utc`):** `{result['as_of_now_utc']}` (`{result['as_of_now_unix']}`)",
        f"- **Virgin Window:** `[{recon['window_start_utc']}, {recon['window_end_utc']})` | **Sub-window Cutover:** `{recon['subwindow_cutover_utc']}` (empirical `>=85%` `$10M+` flow-ready hour: `{recon['empirical_85pct_flow_ready_hour_utc']}`)",
        f"- **Lookahead Elimination Check (`ts == eval_hour_unix`):** strict causal 48-bucket triggers = `{recon['lookahead_5m_delta_check']['strict_causal_48b_dedup_n']}` vs legacy `ts <= HH:00` = `{recon['lookahead_5m_delta_check']['legacy_ts_le_hour_dedup_n']}` (`{recon['lookahead_5m_delta_check']['lookahead_only_false_triggers_n']}` lookahead-only triggers eliminated)",
        "",
        "## 1. Side-by-Side Cohort Replay & Corrected 1m Re-Grader Summary (`B1` / `p47_h1`)",
        "",
        "| Metric | (a) Full `12-10 -> 12-16` Causal 48b | (b1) `pre-12-11` (`pool` Top-50) | (b2) `post-12-11` (`shadow` `$10M+`) | (c) Live `bucket_shadow_signals` (`45-47b`) |",
        "| :--- | ---: | ---: | ---: | ---: |",
    ]

    cols = [
        cohorts["full_1210_1216_causal_48b"],
        cohorts["pre_1211_pool_top50"],
        cohorts["post_1211_shadow_10m_plus"],
        cohorts["live_bucket_shadow_signals_b1"],
    ]

    row_specs = [
        ("Dedup Triggers (`N`)", lambda c: str(c["total_signals"])),
        ("Immature (`< t0+12h12m`)", lambda c: str(c["immature_deferred_n"])),
        ("Incomplete 1m Bars (`< 648/720`)", lambda c: str(c["incomplete_bars_flagged_n"])),
        ("Graded 1m Taker (`N`)", lambda c: str(c["taker_graded_n"])),
        ("Taker `Open(HH:00)` Gross Mean R", lambda c: _f(c["taker_open_hh00_gross_mean_r"])),
        ("Taker `Open(HH:00)` Ex-Top-2 Gross R", lambda c: _f(c["taker_open_hh00_ex_top2_gross_r"])),
        ("Taker `Open(HH:00)` Net R (`15.0 bps` + fund)", lambda c: _f(c["taker_open_hh00_net_15bps_mean_r"])),
        ("Taker Realized Funding Cost `funding_r`", lambda c: _f(c["taker_funding_cost_mean_r"])),
        ("Taker `Open(HH:01)` Latency Net R", lambda c: _f(c["taker_open_hh01_latency_net_mean_r"])),
        ("Taker `entry_ref_price` Anchor Net R", lambda c: _f(c["taker_entry_ref_anchor_net_mean_r"])),
        ("Stored Uncorrected DB `taker_net_r`", lambda c: _f(c["stored_db_taker_net_mean_r"])),
        ("Maker 10m Filled / Evaluable", lambda c: f"{c['maker_filled_n']} / {c['maker_evaluable_n']} ({_f(c['maker_fill_rate_pct'], '{:.1f}%')})"),
        ("Maker `-5022` Would-Cross / Timeout", lambda c: f"{c['maker_rejected_would_cross_n']} / {c['maker_abandoned_timeout_n']}"),
        ("Maker Net R (`9.5 bps` + fund, Primary)", lambda c: _f(c["maker_net_9_5bps_mean_r"])),
        ("Maker Net R (`7.0 bps` ex-slip + fund)", lambda c: _f(c["maker_net_7_0bps_ex_slip_mean_r"])),
        ("Maker Legacy (`5.0 bps` ex-fund)", lambda c: _f(c["maker_legacy_5_0bps_ex_fund_mean_r"])),
        ("Stored Uncorrected DB `maker_net_r`", lambda c: _f(c["stored_db_maker_net_mean_r"])),
        ("12h Block-Cluster `SE_block` (`n_eff`)", lambda c: f"{_f(c['cluster_and_lag1_inference'].get('se_block'), '{:.4f}')} ({_f(c['cluster_and_lag1_inference'].get('n_eff'), '{:.1f}')})"),
        ("24h + Lag-1 Adj-Block `SE_block_lag1`", lambda c: _f(c["cluster_and_lag1_inference"].get("se_block_lag1"), "{:.4f}")),
        ("Randomization Null `p_rand` (`B=2000`, Net)", lambda c: _f(c["randomization_null_b2000"].get("p_rand_fee_net_1s"), "{:.4f}")),
        ("`DSR(M>=15, n_eff)`", lambda c: _f(c["dsr"].get("dsr_neff"), "{:.4f}")),
        ("BTC 4h Regimes (`up/down/range`, non-modal)", lambda c: f"{c['btc_4h_regime_diversity']['counts_by_regime']['up']}/{c['btc_4h_regime_diversity']['counts_by_regime']['down']}/{c['btc_4h_regime_diversity']['counts_by_regime']['range']} ({c['btc_4h_regime_diversity']['non_modal_triggers']})"),
        ("Verdict Classification", lambda c: f"`{c['verdict_classification']}`"),
    ]
    for label, fn in row_specs:
        lines.append(f"| {label} | " + " | ".join(fn(c) for c in cols) + " |")

    # Section 2: Live vs Causal 48-Bucket Discrepancy Table
    lr = recon["live_shadow_reconciliation"]
    lines.extend(
        [
            "",
            "## 2. Live `bucket_shadow_signals` vs Causal 48-Bucket Discrepancy Reconciliation (`MF-05`)",
            "",
            f"- **Live Shadow Span:** `{lr['live_min_hour_utc']}` -> `{lr['live_max_hour_utc']}` | **Matched Triggers:** `{lr['matched_triggers_n']}` (live bucket-count histogram: `{lr['matched_live_bucket_count_hist']}`) | **Discrepancies:** `{lr['discrepancy_count']}` (`live_only={lr['live_only_n']}`, `replay_only={lr['replay_only_n']}`)",
            "",
            "| Eval Hour (UTC) | Symbol | Dir | Presence | Exact Boundary Cause | Diagnostic Detail |",
            "| :--- | :--- | :--- | :--- | :--- | :--- |",
        ]
    )
    if lr["discrepancies"]:
        for d in lr["discrepancies"]:
            lines.append(
                f"| `{d['eval_hour_utc']}` | `{d['symbol']}` | `{d['direction']}` | `{d['presence']}` | `{d['boundary_cause']}` | {d['detail']} |"
            )
    else:
        lines.append("| *(none)* | — | — | — | — | Zero discrepancies in overlapping live shadow window. |")

    # Section 3: Telemetry Continuity & Raw-DB B2/B3/B5 Readiness
    lines.extend(
        [
            "",
            "## 3. `bucket_hourly_telemetry` Continuity (`D-F03`) & True Raw-DB Coverage (`MF-03`)",
            "",
            "| Bucket | Distinct / Expected Hours | Missing Gaps | False-Green `0/0 -> 100%` Hours | Logged Mean Global % | Logged Mean Target % |",
            "| :--- | ---: | ---: | ---: | ---: | ---: |",
        ]
    )
    for b_id, t_row in sorted(tel.get("by_bucket", {}).items()):
        lines.append(
            f"| `{b_id}` | `{t_row['distinct_eval_hours']} / {t_row['expected_contiguous_hours']}` | `{t_row['missing_hours_n']}` | `{t_row['zero_target_cohort_100pct_hours_n']}` | `{t_row['logged_mean_global_ready_pct']:.1f}%` | `{t_row['logged_mean_target_ready_pct']:.1f}%` |"
        )

    pre_c = cov["pre_cutover_excluded_from_b2_b3_b5_oos"]
    post_c = cov["post_cutover_clean_b2_b3_b5_oos"]
    lines.extend(
        [
            "",
            f"- **`FLOW_ALIGN_SNAPSHOT_OI` Cutover:** `{cov['flow_align_oi_cutover_utc']}` | **Clean `B2`/`B3`/`B5` Full-Universe OOS Start (`cutover + 6h`):** `{cov['b2_b3_b5_clean_oos_start_utc']}`",
            "",
            "| Raw-DB Coverage Domain | Pre-Cutover (`< cutover + 6h`, Excluded from B2/B3/B5 OOS) | Post-Cutover (`>= cutover + 6h`, Clean Full-Universe OOS) |",
            "| :--- | ---: | ---: |",
            f"| Evaluated Hours | `{pre_c['evaluated_hours_n']}` | `{post_c['evaluated_hours_n']}` |",
            f"| `B1` (`$10M+`: `LS + 4h flow`) | `{_f(pre_c['b1_10m_plus']['ready_pct'], '{:.2f}%')}` (`{pre_c['b1_10m_plus']['ready_sym_hours']}/{pre_c['b1_10m_plus']['eligible_sym_hours']}`) | `{_f(post_c['b1_10m_plus']['ready_pct'], '{:.2f}%')}` (`{post_c['b1_10m_plus']['ready_sym_hours']}/{post_c['b1_10m_plus']['eligible_sym_hours']}`) |",
            f"| `B2` (`$10M+`: `OI + dOI_6h + LS + 4h flow`) | `{_f(pre_c['b2_10m_plus']['global_ready_pct'], '{:.2f}%')}` (`{pre_c['b2_10m_plus']['ready_oi_doi6h_ls_flow4h_sym_hours']}/{pre_c['b2_10m_plus']['eligible_sym_hours']}`) | `{_f(post_c['b2_10m_plus']['global_ready_pct'], '{:.2f}%')}` (`{post_c['b2_10m_plus']['ready_oi_doi6h_ls_flow4h_sym_hours']}/{post_c['b2_10m_plus']['eligible_sym_hours']}`) |",
            f"| `B2` True Compressed-Coil Target Cohort ('H5 Guard') | `{_f(pre_c['b2_10m_plus']['true_coil_target_ready_pct'], '{:.2f}%')}` (`{pre_c['b2_10m_plus']['true_coil_target_ready_sym_hours']}/{pre_c['b2_10m_plus']['true_coil_target_eligible_sym_hours']}`) | `{_f(post_c['b2_10m_plus']['true_coil_target_ready_pct'], '{:.2f}%')}` (`{post_c['b2_10m_plus']['true_coil_target_ready_sym_hours']}/{post_c['b2_10m_plus']['true_coil_target_eligible_sym_hours']}`) |",
            f"| `B3` (`$10M+`: `OI>=$5M + dOI_4h + LS + 4h flow` vs all `$10M+`) | `{_f(pre_c['b3_10m_plus']['ready_vs_all_10m_pct'], '{:.2f}%')}` (`{pre_c['b3_10m_plus']['ready_sym_hours']}/{pre_c['b3_10m_plus']['all_10m_sym_hours']}`) | `{_f(post_c['b3_10m_plus']['ready_vs_all_10m_pct'], '{:.2f}%')}` (`{post_c['b3_10m_plus']['ready_sym_hours']}/{post_c['b3_10m_plus']['all_10m_sym_hours']}`) |",
            f"| `B5` (`$20M+`: `OI + dOI_4h + LS + 1h flow` vs all `$20M+`) | `{_f(pre_c['b5_20m_plus']['ready_4domain_vs_all_20m_pct'], '{:.2f}%')}` (`{pre_c['b5_20m_plus']['ready_4domain_oi_doi4h_ls_flow1h_sym_hours']}/{pre_c['b5_20m_plus']['all_20m_sym_hours']}`) | `{_f(post_c['b5_20m_plus']['ready_4domain_vs_all_20m_pct'], '{:.2f}%')}` (`{post_c['b5_20m_plus']['ready_4domain_oi_doi4h_ls_flow1h_sym_hours']}/{post_c['b5_20m_plus']['all_20m_sym_hours']}`) |",
            f"| `B5` True `>=2.5 ATR` Mover Target Cohort | `{_f(pre_c['b5_20m_plus']['true_mover_target_ready_pct'], '{:.2f}%')}` (`{pre_c['b5_20m_plus']['true_mover_target_ready_sym_hours']}/{pre_c['b5_20m_plus']['true_mover_target_eligible_sym_hours']}`) | `{_f(post_c['b5_20m_plus']['true_mover_target_ready_pct'], '{:.2f}%')}` (`{post_c['b5_20m_plus']['true_mover_target_ready_sym_hours']}/{post_c['b5_20m_plus']['true_mover_target_eligible_sym_hours']}`) |",
            "",
        ]
    )
    return "\n".join(lines)


# ==============================================================================
# CLI Entrypoint
# ==============================================================================

def build_arg_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(
        description="Read-only offline 12-16 Virgin-Window Verdict Re-Grader & Window/Coverage Audit Harness (P0-T2)."
    )
    ap.add_argument(
        "--db-path",
        required=True,
        help="Path to VACUUM INTO backup SQLite file (never live /app/data/data.db).",
    )
    ap.add_argument(
        "--window-start",
        default="2026-12-10T06:00:00Z",
        help="Virgin window start (ISO-8601 UTC or Unix sec, default: 2026-12-10T06:00:00Z).",
    )
    ap.add_argument(
        "--window-end",
        default="2026-12-16T06:00:00Z",
        help="Virgin window exclusive end (ISO-8601 UTC or Unix sec, default: 2026-12-16T06:00:00Z).",
    )
    ap.add_argument(
        "--subwindow-cutover",
        default="2026-12-11T00:00:00Z",
        help="Sub-window partition between pre-12-11 pool and post-12-11 shadow (default: 2026-12-11T00:00:00Z).",
    )
    ap.add_argument(
        "--flow-align-oi-cutover",
        default=None,
        help="Optional explicit FLOW_ALIGN_SNAPSHOT_OI cutover timestamp (auto-detected from market_snapshots if omitted).",
    )
    ap.add_argument(
        "--now",
        default=None,
        help="Evaluation wall-clock cutoff for t0+12h12m maturity & closed 1m bar filtering (defaults to DB max snapshot ts).",
    )
    ap.add_argument(
        "--cache-dir",
        default=None,
        help="Optional local JSON cache directory for 1m/1h/4h klines and fundingRate.",
    )
    ap.add_argument(
        "--fetch-missing-klines",
        action="store_true",
        help="Fetch missing closed 1m/1h/4h klines & fundingRate serially from Binance public API into --cache-dir.",
    )
    ap.add_argument(
        "--dsr-m-total",
        type=int,
        default=MIN_DSR_TRIALS_M,
        help="Total historical trials M_total for Deflated Sharpe Ratio (floored at >= 15).",
    )
    ap.add_argument(
        "--null-draws",
        type=int,
        default=DEFAULT_RANDOMIZATION_DRAWS,
        help="Monte Carlo draws B for timestamp-matched randomization null (default: 2000).",
    )
    ap.add_argument("--out-md", default=None, help="Optional output path for Markdown report.")
    ap.add_argument("--out-json", default=None, help="Optional output path for structured JSON report.")
    ap.add_argument(
        "--allow-live-db-path",
        action="store_true",
        help="Override live /app/data/data.db path safety check (NOT recommended in production).",
    )
    return ap


def main(argv: Sequence[str] | None = None) -> int:
    ap = build_arg_parser()
    args = ap.parse_args(argv)

    win_start = parse_cli_time_to_unix(args.window_start)
    win_end = parse_cli_time_to_unix(args.window_end)
    sub_cut = parse_cli_time_to_unix(args.subwindow_cutover)
    oi_cut = parse_cli_time_to_unix(args.flow_align_oi_cutover) if args.flow_align_oi_cutover else None
    now_u = parse_cli_time_to_unix(args.now) if args.now else None

    result = run_verdict_1216_audit(
        db_path=args.db_path,
        window_start_unix=win_start,
        window_end_unix=win_end,
        subwindow_cutover_unix=sub_cut,
        flow_align_oi_cutover_unix=oi_cut,
        now_unix=now_u,
        cache_dir=args.cache_dir,
        allow_network=bool(args.fetch_missing_klines),
        allow_live_db=bool(args.allow_live_db_path),
        m_total_dsr=max(MIN_DSR_TRIALS_M, int(args.dsr_m_total)),
        n_null_draws=int(args.null_draws),
        verify_sha256=True,
    )

    md = render_markdown_report(result)
    if args.out_md:
        os.makedirs(os.path.dirname(os.path.abspath(args.out_md)), exist_ok=True)
        with open(args.out_md, "w", encoding="utf-8") as f:
            f.write(md + "\n")
    else:
        print(md)

    if args.out_json:
        os.makedirs(os.path.dirname(os.path.abspath(args.out_json)), exist_ok=True)
        with open(args.out_json, "w", encoding="utf-8") as f:
            json.dump(result, f, indent=2)

    return 0


if __name__ == "__main__":
    sys.exit(main())

#!/usr/bin/env python3
"""
Unit & regression test suite for `scripts/verdict_1216_audit.py` (Phase 0 Task P0-T2).

Run from repo root:
    python3 -m unittest scripts/test_verdict_1216_audit.py
"""
from __future__ import annotations

import datetime as dt
import json
import os
import sqlite3
import sys
import tempfile
import unittest

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import verdict_1216_audit as va  # noqa: E402

UTC = dt.timezone.utc


class TestVerdict1216Audit(unittest.TestCase):
    # --------------------------------------------------------------------------
    # Mandatory Regression Test #1: Causal 48-bucket boundary & lookahead exclusion
    # --------------------------------------------------------------------------
    def test_rejects_ts_eq_eval_hour_lookahead(self) -> None:
        """
        Verifies `ts == eval_hour_unix` (`[HH:00, HH:05)` lookahead) flow & LS bucket is
        excluded while `ts == eval_hour_unix - 14400` (`#1/48`) and
        `ts == eval_hour_unix - 300` (`#48/48`) are included.
        """
        eval_hour = 1796882400  # 2026-12-10T06:00:00Z

        buckets: list[va.FlowBucketRow] = []
        # Too old: ts == eval_hour - 14700 (must be excluded)
        buckets.append(va.FlowBucketRow(ts=eval_hour - 14700, net_flow_quote=500_000.0))
        # Exact 48 closed 5m buckets: #1/48 (eval_hour - 14400) .. #48/48 (eval_hour - 300)
        # Put -1,000 USDT on each of the 46 middle buckets (-46,000), +25,000 on #1/48,
        # and +20,000 on #48/48 -> causal 48-bucket sum = -1,000.0 (negative!).
        buckets.append(
            va.FlowBucketRow(
                ts=eval_hour - 14400,
                global_ls_account=1.00,
                top_ls_position=1.20,
                net_flow_quote=25_000.0,
            )
        )
        for idx in range(1, 47):
            buckets.append(
                va.FlowBucketRow(
                    ts=eval_hour - 14400 + idx * 300,
                    global_ls_account=1.00,
                    top_ls_position=1.25,  # diff = +0.25 (< 0.30 threshold)
                    net_flow_quote=-1_000.0,
                )
            )
        buckets.append(
            va.FlowBucketRow(
                ts=eval_hour - 300,
                global_ls_account=1.00,
                top_ls_position=1.28,  # diff = +0.28 (< 0.30 threshold)
                net_flow_quote=20_000.0,
            )
        )
        # Future lookahead bucket at exact top-of-hour `ts == eval_hour` ([HH:00, HH:05)):
        # Huge +900,000 flow and fake +0.60 LS divergence that would trigger LONG if leaked!
        buckets.append(
            va.FlowBucketRow(
                ts=eval_hour,
                global_ls_account=1.00,
                top_ls_position=1.60,
                net_flow_quote=900_000.0,
            )
        )

        nf_sum, nf_count, ts_included = va.extract_causal_closed_flow_4h(buckets, eval_hour)
        self.assertEqual(nf_count, 48)
        self.assertIn(eval_hour - 14400, ts_included)   # #1/48 included
        self.assertIn(eval_hour - 300, ts_included)     # #48/48 included
        self.assertNotIn(eval_hour, ts_included)        # lookahead excluded
        self.assertNotIn(eval_hour - 14700, ts_included)
        self.assertAlmostEqual(nf_sum, -1_000.0, places=6)

        # Verify closed LS lookup also rejects ts == eval_hour and picks ts == eval_hour - 300
        gls, tls, ls_ts, ok_ls = va.extract_causal_closed_ls_asof(buckets, eval_hour)
        self.assertTrue(ok_ls)
        self.assertEqual(ls_ts, eval_hour - 300)
        self.assertAlmostEqual(tls - gls, 0.28, places=6)

        # End-to-end B1 symbol evaluation: even if closed LS divergence >= 0.30,
        # causal 48-bucket sum is -1,000 (< 0) so LONG does NOT fire despite +900,000 at ts == eval_hour
        buckets_with_ls = list(buckets[:-2]) + [
            va.FlowBucketRow(
                ts=eval_hour - 300,
                global_ls_account=1.00,
                top_ls_position=1.40,  # valid +0.40 closed LS divergence
                net_flow_quote=20_000.0,
            ),
            buckets[-1],  # lookahead ts == eval_hour with +900,000
        ]
        sh = va.SymbolDBHistory(
            symbol="TESTUSDT",
            mkt_t=[float(eval_hour - 60)],
            mkt_rows=[
                va.MarketSnapRow(
                    ts=float(eval_hour - 60),
                    last_price=100.0,
                    mark_price=100.0,
                    high_24h=105.0,
                    low_24h=95.0,
                    pct_24h=1.0,
                    quote_volume_24h=25_000_000.0,
                    funding_rate=-0.0001,
                    funding_known=True,
                    oi_base=100_000.0,
                    oi_value_usd=10_000_000.0,
                )
            ],
            flow_t=[b.ts for b in buckets_with_ls],
            flow_rows=buckets_with_ls,
        )
        ev_res = va.evaluate_b1_symbol_at_hour(sh, eval_hour, fallback_atr14=2.0)
        self.assertFalse(ev_res["matched"])
        self.assertEqual(ev_res["reason"], "netflow_mismatch")

    # --------------------------------------------------------------------------
    # Mandatory Regression Test #2: Late 9m Maker fill + 9.5 bps + funding + <648 completeness
    # --------------------------------------------------------------------------
    def test_maker_late_fill_9m_and_9_5bps_plus_funding(self) -> None:
        """
        Verifies:
          1. A `t0 + 9m` Maker fill hitting SL at `t0 + 12h07m` is deferred (`immature`) at
             `t0 + 12h02m` (not prematurely graded as `time_exit` at `+12h02m`), and at
             `t0 + 12h12m` grades as `-1.0 - (0.00095 / stop_pct) - funding_r` (plus `7.0 bps`
             ex-slippage sensitivity `-1.0 - (0.00070 / stop_pct) - funding_r`).
          2. `< 648` non-SL bars flags `incomplete_bars`.
        """
        t0 = 1797062400  # 2026-12-12T08:00:00Z
        entry_ref = 100.0
        stop_dist = 4.0  # stop_pct = 0.04 (4.0%), LONG SL = 96.0
        stop_pct = stop_dist / entry_ref

        sig = {
            "bucket_id": "p47_h1",
            "symbol": "LATEFILLUSDT",
            "direction": "long",
            "eval_hour_unix": t0,
            "entry_ref_price": entry_ref,
            "stop_distance": stop_dist,
            "stop_loss": 96.0,
            "time_exit_hours": 12.0,
        }

        # Construct 1m klines from t0 through t0 + 12h15m:
        #   - Minutes 0..8: Open=100.5 (>= 100.0, no -5022 cross!), Low=100.2 (unfilled)
        #   - Minute 9 (t0 + 9m): Low=99.90 <= 100.0 -> Maker fills at t_fill = t0 + 9m!
        #   - Minutes 10..726 (t0 + 10m .. t0 + 12h06m): calm drift around 101.0 (above SL=96.0)
        #   - Minute 727 (t0 + 12h07m, inside [t_fill, t_fill+12h) = [t0+9m, t0+12h09m)):
        #     Low=95.50 <= 96.0 -> hits SL!
        bars: list[va.KlineBar] = []
        for m in range(0, 735):
            open_sec = t0 + m * 60
            o, h, lo, c = 101.0, 101.5, 100.4, 101.1
            if m == 0:
                o, h, lo, c = 100.5, 101.0, 100.2, 100.8
            elif 1 <= m <= 8:
                o, h, lo, c = 100.8, 101.2, 100.2, 100.7
            elif m == 9:
                # Maker limit 100.0 touched at t0 + 9m
                o, h, lo, c = 100.4, 100.6, 99.9, 100.3
            elif m == 727:
                # t0 + 12h07m (718m after t_fill): SL wick <= 96.0!
                o, h, lo, c = 98.0, 98.2, 95.5, 96.2
            bars.append(va.KlineBar(open_time_ms=open_sec * 1000, open=o, high=h, low=lo, close=c))

        # Settled funding timestamps:
        # t0 = 08:00 UTC, t_fill = 08:09 UTC, SL exit_ts = t0 + 12h08m = 20:08 UTC.
        #   - Settlement at 08:00 UTC (ts == t0 <= t_fill): outside (t_fill, t_exit], MUST NOT count.
        #   - Settlement at 16:00 UTC (t0 + 8h, inside (t_fill, t_exit]): rate = +0.0004 (+4 bps paid by LONG), mark=100.0.
        #   - Settlement at 24:00 UTC (t0 + 16h > t_exit): outside, MUST NOT count.
        funding = [
            va.FundingSettlement(ts_unix=t0, rate=0.0010, mark_price=100.0),
            va.FundingSettlement(ts_unix=t0 + 8 * 3600, rate=0.0004, mark_price=100.0),
            va.FundingSettlement(ts_unix=t0 + 16 * 3600, rate=0.0009, mark_price=100.0),
        ]
        expected_funding_r = (1.0 * 0.0004 * 100.0) / stop_dist  # +0.01R cost

        # 1) Premature check at t0 + 12h02m (old buggy BucketShadowService release point): MUST defer as immature
        premature = va.regrade_shadow_signal_1m(
            signal=sig,
            klines_1m=bars,
            now_unix=t0 + 12 * 3600 + 2 * 60,
            funding_settlements=funding,
        )
        self.assertEqual(premature["status"], "immature")

        # 2) Mature check at t0 + 12h12m: catches SL at t0 + 12h07m and deducts 9.5 bps + funding_r
        graded = va.regrade_shadow_signal_1m(
            signal=sig,
            klines_1m=bars,
            now_unix=t0 + 12 * 3600 + 12 * 60,
            funding_settlements=funding,
        )
        self.assertEqual(graded["status"], "graded")
        self.assertFalse(graded["incomplete_bars"])

        m_res = graded["maker_10m"]
        self.assertTrue(m_res["filled"])
        self.assertEqual(m_res["status"], "filled")
        self.assertEqual(m_res["fill_time_unix"], t0 + 9 * 60)
        self.assertEqual(m_res["exit_reason"], "stop_loss")
        self.assertEqual(m_res["exit_time_unix"], t0 + 727 * 60 + 60)
        self.assertAlmostEqual(m_res["gross_r"], -1.0, places=9)
        self.assertAlmostEqual(m_res["funding_r"], expected_funding_r, places=9)
        self.assertEqual(m_res["funding_events"], 1)

        expected_net_9_5bps = -1.0 - (0.00095 / stop_pct) - expected_funding_r
        expected_net_7_0bps = -1.0 - (0.00070 / stop_pct) - expected_funding_r
        self.assertAlmostEqual(m_res["maker_net_r_9_5bps"], expected_net_9_5bps, places=9)
        self.assertAlmostEqual(m_res["maker_net_r_7_0bps_ex_slip"], expected_net_7_0bps, places=9)

        # 3) Truncate non-SL path to 647 bars (< 648 = 90% of 720): MUST flag `incomplete_bars`
        non_sl_sparse = [
            va.KlineBar(
                open_time_ms=(t0 + m * 60) * 1000,
                open=100.5 if m == 0 else 100.2,
                high=101.0,
                low=99.9 if m == 9 else 100.1,  # fills at +9m, never touches SL=96.0
                close=100.6,
            )
            for m in range(0, 647)  # Taker gets 647 (< 648) and Maker gets 638 (< 648)
        ]
        sparse_grade = va.regrade_shadow_signal_1m(
            signal=sig,
            klines_1m=non_sl_sparse,
            now_unix=t0 + 12 * 3600 + 12 * 60,
            funding_settlements=funding,
        )
        self.assertEqual(sparse_grade["status"], "incomplete_bars")
        self.assertTrue(sparse_grade["incomplete_bars"])
        self.assertEqual(sparse_grade["taker_open_hh00"]["status"], "incomplete_bars")
        self.assertEqual(sparse_grade["maker_10m"]["status"], "incomplete_bars")

    # --------------------------------------------------------------------------
    # Mandatory Regression Test #3: Strict read-only URI + query_only blocks writes
    # --------------------------------------------------------------------------
    def test_readonly_uri_blocks_writes(self) -> None:
        """Verifies any accidental INSERT/UPDATE/DELETE/DDL raises `sqlite3.OperationalError`."""
        with tempfile.TemporaryDirectory() as tmpdir:
            db_path = os.path.join(tmpdir, "backup_snapshot_test.db")
            wconn = sqlite3.connect(db_path)
            wconn.execute("CREATE TABLE system_config (key TEXT PRIMARY KEY, value TEXT NOT NULL)")
            wconn.execute("INSERT INTO system_config (key, value) VALUES ('k1', 'v1')")
            wconn.commit()
            wconn.close()

            fp_before = va.compute_file_fingerprint(db_path, include_sha256=True)
            ro_conn = va.open_readonly_db(db_path)
            try:
                qo = ro_conn.execute("PRAGMA query_only;").fetchone()
                self.assertEqual(qo[0], 1)

                with self.assertRaises(sqlite3.OperationalError):
                    ro_conn.execute("INSERT INTO system_config (key, value) VALUES ('k2', 'v2')")

                with self.assertRaises(sqlite3.OperationalError):
                    ro_conn.execute("UPDATE system_config SET value = 'mutated' WHERE key = 'k1'")

                with self.assertRaises(sqlite3.OperationalError):
                    ro_conn.execute("DELETE FROM system_config WHERE key = 'k1'")

                with self.assertRaises(sqlite3.OperationalError):
                    ro_conn.execute("CREATE TABLE illegal_tbl (id INT)")
            finally:
                ro_conn.close()

            fp_after = va.compute_file_fingerprint(db_path, include_sha256=True)
            va.assert_file_untouched(fp_before, fp_after)

    # --------------------------------------------------------------------------
    # Additional Coverage Tests: Live-DB guard, unclosed bars, raw-DB coverage, stats, E2E CLI
    # --------------------------------------------------------------------------
    def test_live_db_path_guard_blocks_production_data_db(self) -> None:
        self.assertTrue(va.is_live_production_db_path("/app/data/data.db"))
        self.assertTrue(va.is_live_production_db_path("/root/nofx/data/data.db"))
        self.assertFalse(va.is_live_production_db_path("/root/nofx/data/backups/data_20261216T181500Z.db"))
        self.assertFalse(
            va.is_live_production_db_path(
                "/home/hatch/workspace/nofx-audit/evidence-backup/data.db.bak-20261214-virgin-evidence"
            )
        )
        with self.assertRaises(PermissionError):
            va.open_readonly_db("/app/data/data.db")

    def test_unclosed_forming_1m_bar_filtered_and_early_sl_before_gap_allowed(self) -> None:
        t0 = 1797062400
        sig = {
            "bucket_id": "p47_h1",
            "symbol": "SLGAPUSDT",
            "direction": "short",
            "eval_hour_unix": t0,
            "entry_ref_price": 50.0,
            "stop_distance": 2.0,  # SHORT SL at Open(HH:00) + 2.0
            "stop_loss": 52.0,
            "time_exit_hours": 12.0,
        }
        # Contiguous bars for minutes 0..40, SL hit on minute 25 (`High >= 52.0`), then exchange halt -> only 41 bars total
        bars = [
            va.KlineBar(
                open_time_ms=(t0 + m * 60) * 1000,
                open=50.0,
                high=52.5 if m == 25 else 50.4,
                low=49.7,
                close=50.1,
            )
            for m in range(0, 41)
        ]
        # Append an unclosed forming bar at `now_unix` (`open_time_ms + 60_000 > now_unix * 1000`)
        now_u = t0 + 12 * 3600 + 12 * 60
        bars.append(va.KlineBar(open_time_ms=now_u * 1000 - 15_000, open=10.0, high=99.0, low=1.0, close=10.0))

        filtered = va.filter_closed_1m_klines(bars, max_closed_ms=now_u * 1000)
        self.assertEqual(len(filtered), 41)

        rg = va.regrade_shadow_signal_1m(sig, bars, now_unix=now_u)
        # Because SL triggered on bar 25 across a 100%-complete 26-bar prefix prior to the later gap, Taker & Maker grade as stop_loss!
        self.assertEqual(rg["status"], "graded")
        self.assertEqual(rg["taker_open_hh00"]["exit_reason"], "stop_loss")
        self.assertAlmostEqual(rg["taker_open_hh00"]["gross_r"], -1.0, places=9)

    def test_raw_db_coverage_cutover_partition_and_statistical_suite(self) -> None:
        cutover = 1797249600  # e.g. 2026-12-14T12:00:00Z
        clean_start = cutover + 6 * 3600
        h_pre = cutover + 2 * 3600     # < cutover + 6h -> MUST be excluded from B2/B3/B5 clean OOS
        h_post = clean_start           # >= cutover + 6h -> included in clean OOS

        # Create 2 compressed-coil symbols ($25M QV): SYM_READY has OI+dOI+LS+flow; SYM_STARVED lacks OI
        bars_1h = [
            va.KlineBar(
                open_time_ms=(cutover - (80 - i) * 3600) * 1000,
                open=100.0,
                high=102.0 if i < 65 else 100.4,  # ATR14 << ATR56 (coil!)
                low=98.0 if i < 65 else 99.8,
                close=100.0,
            )
            for i in range(95)
        ]

        def _make_sym(name: str, with_oi: bool) -> va.SymbolDBHistory:
            snaps = []
            for h in (h_pre - 6 * 3600, h_pre - 4 * 3600, h_pre, h_post - 6 * 3600, h_post - 4 * 3600, h_post):
                snaps.append(
                    va.MarketSnapRow(
                        ts=float(h - 30),
                        last_price=100.0,
                        mark_price=100.0,
                        high_24h=101.0,
                        low_24h=99.5,  # range24 = 1.5 <= 3.8 * ATR56
                        pct_24h=-1.0,
                        quote_volume_24h=25_000_000.0,
                        funding_rate=0.0001,
                        funding_known=True,
                        oi_base=200_000.0 if with_oi else None,
                        oi_value_usd=20_000_000.0 if with_oi else None,
                    )
                )
            snaps = sorted({s.ts: s for s in snaps}.values(), key=lambda x: x.ts)
            f_rows = [
                va.FlowBucketRow(
                    ts=t,
                    open_interest=200_000.0 if with_oi else None,
                    open_interest_value=20_000_000.0 if with_oi else None,
                    global_ls_account=1.0,
                    top_ls_position=1.2,
                    net_flow_quote=1000.0,
                )
                for t in range(cutover - 6 * 3600, clean_start + 3600, 300)
            ]
            return va.SymbolDBHistory(
                symbol=name,
                mkt_t=[s.ts for s in snaps],
                mkt_rows=snaps,
                flow_t=[f.ts for f in f_rows],
                flow_rows=f_rows,
            )

        syms = {"SYM_READY": _make_sym("SYM_READY", True), "SYM_STARVED": _make_sym("SYM_STARVED", False)}
        cov = va.audit_raw_db_coverage(
            symbols_by_name=syms,
            hours_grid=[h_pre, h_post],
            flow_align_oi_cutover_unix=cutover,
            bars_1h_by_sym={"SYM_READY": bars_1h, "SYM_STARVED": bars_1h},
        )
        self.assertEqual(cov["b2_b3_b5_clean_oos_start_unix"], clean_start)
        self.assertEqual(cov["pre_cutover_excluded_from_b2_b3_b5_oos"]["evaluated_hours_n"], 1)
        post_b2 = cov["post_cutover_clean_b2_b3_b5_oos"]["b2_10m_plus"]
        self.assertEqual(cov["post_cutover_clean_b2_b3_b5_oos"]["evaluated_hours_n"], 1)
        # Exposes 50.0% true coil readiness (1/2), NOT the 100.0% false-green H5-Guard bug!
        self.assertEqual(post_b2["true_coil_target_eligible_sym_hours"], 2)
        self.assertEqual(post_b2["true_coil_target_ready_sym_hours"], 1)
        self.assertAlmostEqual(post_b2["true_coil_target_ready_pct"], 50.0, places=2)

        # Verify SE_block, SE_block_lag1, randomization null (B=2000), DSR(M>=15), and BTC regime diversity
        synth_events = []
        for idx in range(36):
            # Alternate positively correlated adjacent 12h blocks
            blk_hour = 1796882400 + (idx // 3) * (12 * 3600) + (idx % 3) * 3600
            r_val = 0.35 if ((idx // 6) % 2 == 0) else -0.10
            synth_events.append(
                {
                    "eval_hour_unix": blk_hour,
                    "symbol": f"S{idx}USDT",
                    "direction": "long",
                    "btc_regime": "up" if idx < 20 else "down",
                    "gross_r": r_val + 0.04,
                    "net_r": r_val,
                    "net_ex_funding_r": r_val,
                    "stop_pct": 0.04,
                }
            )
        cl = va.compute_block_cluster_se_and_lag1(synth_events, r_field="net_r")
        self.assertGreaterEqual(cl["se_block"], cl["se_iid"])
        self.assertGreaterEqual(cl["se_block_lag1"], cl["se_block"])

        dsr = va.compute_deflated_sharpe_ratio(
            [e["net_r"] for e in synth_events], n_eff=cl["n_eff_lag1"], m_total=8  # floored to >= 15!
        )
        self.assertEqual(dsr["m_total"], 15)
        self.assertIsNotNone(dsr["dsr_neff"])
        self.assertTrue(0.0 <= dsr["dsr_neff"] <= 1.0)

        null_pool = {
            int(e["eval_hour_unix"]): [
                {"symbol": f"U{k}USDT", "long_gross_r": 0.01 * (k - 5), "short_gross_r": -0.01 * (k - 5), "stop_pct": 0.04}
                for k in range(12)
            ]
            for e in synth_events
        }
        rnull = va.run_timestamp_matched_randomization_null(synth_events, null_pool, n_draws=2000, seed=42)
        self.assertEqual(rnull["n_draws"], 2000)
        self.assertEqual(rnull["n_matched"], 36)
        self.assertTrue(0.0 < rnull["p_rand_fee_net_1s"] <= 1.0)

        reg_div = va.audit_btc_regime_diversity(synth_events, btc_4h_bars=[])
        self.assertEqual(reg_div["distinct_regimes_sampled"], 2)
        self.assertEqual(reg_div["non_modal_triggers"], 16)
        self.assertTrue(reg_div["passes_diversity_gate"])

    def test_end_to_end_cli_preserves_db_mtime_and_sha256(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            db_path = os.path.join(tmpdir, "virgin_backup_20261216T181500Z.db")
            out_md = os.path.join(tmpdir, "verdict.md")
            out_json = os.path.join(tmpdir, "verdict.json")

            t_live = 1797062400  # 2026-12-12T08:00:00Z
            conn = sqlite3.connect(db_path)
            conn.executescript(
                """
                CREATE TABLE market_snapshots (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    captured_at DATETIME NOT NULL,
                    symbol TEXT NOT NULL,
                    last_price REAL NOT NULL,
                    mark_price REAL NOT NULL DEFAULT 0,
                    high_price REAL NOT NULL DEFAULT 0,
                    low_price REAL NOT NULL DEFAULT 0,
                    price_change_pct REAL NOT NULL DEFAULT 0,
                    quote_volume REAL NOT NULL DEFAULT 0,
                    funding_rate REAL,
                    open_interest REAL,
                    open_interest_value REAL
                );
                CREATE TABLE flow_stats_snapshots (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    exchange TEXT NOT NULL,
                    symbol TEXT NOT NULL,
                    ts INTEGER NOT NULL,
                    open_interest REAL,
                    open_interest_value REAL,
                    global_ls_account REAL,
                    top_ls_position REAL,
                    net_flow_quote REAL,
                    created_at DATETIME
                );
                CREATE TABLE bucket_hourly_telemetry (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    bucket_id TEXT NOT NULL,
                    eval_hour_unix INTEGER NOT NULL,
                    eligible_n INTEGER NOT NULL DEFAULT 0,
                    data_ready_n INTEGER NOT NULL DEFAULT 0,
                    global_data_ready_pct REAL NOT NULL DEFAULT 100,
                    target_cohort_eligible_n INTEGER NOT NULL DEFAULT 0,
                    target_cohort_ready_n INTEGER NOT NULL DEFAULT 0,
                    target_cohort_data_ready_pct REAL NOT NULL DEFAULT 100,
                    triggered_n INTEGER NOT NULL DEFAULT 0,
                    coverage_compromised NUMERIC NOT NULL DEFAULT 0,
                    reason_counts_json TEXT NOT NULL DEFAULT '{}'
                );
                CREATE TABLE bucket_shadow_signals (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    bucket_id TEXT NOT NULL,
                    symbol TEXT NOT NULL,
                    direction TEXT NOT NULL,
                    eval_hour_unix INTEGER NOT NULL,
                    trigger_time DATETIME NOT NULL,
                    snapshot_at DATETIME NOT NULL,
                    entry_ref_price REAL NOT NULL,
                    mark_price REAL NOT NULL DEFAULT 0,
                    atr14_1h REAL NOT NULL DEFAULT 2.0,
                    stop_distance REAL NOT NULL DEFAULT 4.0,
                    stop_loss REAL NOT NULL DEFAULT 96.0,
                    time_exit_hours REAL NOT NULL DEFAULT 12.0,
                    status TEXT NOT NULL DEFAULT 'graded',
                    taker_gross_r REAL,
                    taker_net_r REAL,
                    maker_sim_status TEXT NOT NULL DEFAULT 'filled',
                    maker_fill_time_unix INTEGER NOT NULL DEFAULT 0,
                    maker_gross_r REAL,
                    maker_net_r REAL,
                    graded_bars_1m INTEGER NOT NULL DEFAULT 720,
                    features_json TEXT NOT NULL DEFAULT '[]'
                );
                """
            )
            # Insert snapshots & 48 closed flow buckets where bucket #1/48 (t_live - 14400) flips sign:
            # 48-bucket sum = +5000 (triggers in 48b replay!), 47-bucket sum = -5000 (missed in live 47b!)
            for step in range(-20, 4):
                ts_snap = t_live + step * 3600 - 30
                cap_iso = dt.datetime.fromtimestamp(ts_snap, tz=UTC).strftime("%Y-%m-%d %H:%M:%S+00:00")
                px = 100.0 + (2.0 if (step % 2 == 0) else 0.0)
                conn.execute(
                    "INSERT INTO market_snapshots (captured_at, symbol, last_price, mark_price, high_price, low_price, quote_volume, funding_rate, open_interest, open_interest_value) VALUES (?, 'ALPHAUSDT', ?, ?, 104.0, 96.0, 30000000.0, -0.0001, 150000.0, 15000000.0)",
                    (cap_iso, px, px),
                )
            for idx in range(48):
                b_ts = (t_live - 14400) + idx * 300
                nf = 10_000.0 if idx == 0 else (-5_000.0 / 47.0)
                c_iso = dt.datetime.fromtimestamp(b_ts + 305, tz=UTC).strftime("%Y-%m-%d %H:%M:%S+00:00")
                conn.execute(
                    "INSERT INTO flow_stats_snapshots (exchange, symbol, ts, open_interest, open_interest_value, global_ls_account, top_ls_position, net_flow_quote, created_at) VALUES ('binance', 'ALPHAUSDT', ?, 150000.0, 15000000.0, 1.0, 1.45, ?, ?)",
                    (b_ts, nf, c_iso),
                )
            conn.execute(
                "INSERT INTO bucket_hourly_telemetry (bucket_id, eval_hour_unix, eligible_n, data_ready_n, target_cohort_eligible_n, target_cohort_ready_n, target_cohort_data_ready_pct) VALUES ('p47_h1', ?, 1, 1, 0, 0, 100.0)",
                (t_live,),
            )
            conn.commit()
            conn.close()

            fp_before = va.compute_file_fingerprint(db_path, include_sha256=True)
            rc = va.main(
                [
                    "--db-path", db_path,
                    "--window-start", str(t_live),
                    "--window-end", str(t_live + 3600),
                    "--now", str(t_live + 13 * 3600),
                    "--out-md", out_md,
                    "--out-json", out_json,
                ]
            )
            self.assertEqual(rc, 0)
            fp_after = va.compute_file_fingerprint(db_path, include_sha256=True)
            va.assert_file_untouched(fp_before, fp_after)

            with open(out_json, encoding="utf-8") as fj:
                doc = json.load(fj)
            discs = doc["causal_replay_and_reconciliation"]["live_shadow_reconciliation"]["discrepancies"]
            self.assertEqual(len(discs), 1)
            self.assertEqual(discs[0]["symbol"], "ALPHAUSDT")
            self.assertEqual(discs[0]["presence"], "replay_only")
            self.assertEqual(discs[0]["boundary_cause"], "b1_45_47_window_start_netflow_sign_flip")


if __name__ == "__main__":
    unittest.main()

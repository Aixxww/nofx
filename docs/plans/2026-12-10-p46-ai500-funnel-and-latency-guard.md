# P46 Design & Implementation Plan: Two-Stage AI500 Funnel + Latency Drift Guard

- **Base Commit**: `d36fea6d`
- **Date**: 2026-12-10
- **Goal**: Raise AI500 candidate win rate toward 60%+, eliminate post-entry profit giveback caused by exhausted momentum / obstructed HTF room, and protect market-order execution against 10–40s full-pipeline latency.

## 1. Root-Cause Diagnosis (Commit `d36fea6d`)

1. **Full-Pipeline Latency & Missing Entry Drift Guard**:
   - `fetchMarketDataWithStrategy` (`kernel/engine_analysis.go`) fetched multi-timeframe Klines serially in a `for` loop (3–8s for 10 candidates), followed by 10–30s LLM inference and a fresh price check before market execution.
   - `validateDecision` validated R:R against the pre-LLM snapshot price, while `executeOpenLongWithRecord` / `executeOpenShortWithRecord` executed market orders without checking how far the live price had drifted during inference.
2. **AI500 Screening = Lagging Gainers Board**:
   - `DefaultScoreWeights` (`Momentum24h 0.35 + OIDelta1h 0.30 + ...`) and pure cross-sectional percentiles systematically rank coins that have already released 70–90% of their 24h range, leaving insufficient room to reach the P44 `+1.0R` protector trigger.
   - High-value local data already collected (`CoinFlowData` CVD slope / taker net flow) was not fed back into screening.
   - P43 structural checks ran *after* LLM inference rather than pre-filtering Stage 1 candidates, causing 60–80% of the 10 prompt slots to be wasted on structurally ineligible coins.
3. **No Code-Level BTC Regime Gate**:
   - Altcoin longs remained open even when BTC was bearish on 4h/1h or flash-dumping on 15m.

## 2. P46-1: Concurrent Fetch + Execution Price-Drift Guard

- **Concurrent Multi-TF Fetch** (`kernel/engine_analysis.go`):
  - Bounded worker pool (`maxConcurrentFetches = 6`) for positions and candidates, preserving deterministic ordering and drop-reason accounting.
- **Decision Reference Capture** (`kernel/engine.go`, `kernel/engine_position.go`):
  - Capture `DecisionRefPrice` and `DecisionATR14` on admitted `open_long` / `open_short` decisions at validation time.
- **Opt-In Price-Drift Guard** (`store/strategy.go`, `trader/price_drift.go`, `trader/auto_trader_orders.go`, `trader/auto_trader_loop.go`):
  - `RiskControlConfig.PriceDriftMaxATR` (0 = off; recommended `0.35`): blocks market open if live price moved favorably beyond `0.35 * ATR14` from `DecisionRefPrice`.
  - `RiskControlConfig.PriceDriftMinRR` (0 = off; recommended `1.35`): blocks market open if live-price R:R fell below `1.35`.
  - Blocked opens return `*PriceDriftBlockedError`, recorded with `actionRecord.Blocked = true` (consistent with P44 blocked-action accounting).

## 3. P46-2: Two-Stage AI500 Funnel Screening

Opt-in via `CoinSourceConfig.AI500FunnelEnabled` (default `false` preserves exact pre-P46 behavior and replay tests).

### Stage 1: Coarse Snapshot Funnel (`provider/localdata/selection_funnel.go`)
Filters the 5m Binance universe into ~35 active, non-exhausted candidates before ranking:
- **Liquidity / OI Floor**: `QuoteVolume >= $10M`, `OIValue >= $8M` (unless overridden by `MinOIValueUSD`).
- **Absolute Momentum Corridor**:
  - Long: `24h in [+3%, +18%]`, `1h in [-1.5%, +3.5%]`, `OIDelta1h > -0.5%`, `FundingRate < +0.03%/8h`.
  - Short: `(24h in [-18%, -3%] OR exhausted rally 24h > +12% && 1h < -1.5%)`, `1h in [-3.5%, +1.5%]`, `FundingRate > -0.03%/8h`.
- **CLV / 24h Range Location** (`pos24h = (Last - Low24h) / (High24h - Low24h)`):
  - Long: `pos24h in [0.55, 0.88]` (avoids chasing >0.90 highs and broken <0.50 structures).
  - Short: `pos24h in [0.12, 0.45]` (distribution shorts exempt up to `0.85`).
- **CoinFlow Consistency**: wired via `FlowStatsSince` in `SelectAI500Coins` when `FunnelMode == true`; drops longs with negative 1h taker net flow + negative CVD slope (distribution) and shorts with positive 1h taker net flow + positive CVD slope (absorption). Gracefully exempts symbols without flow history.

### Stage 2: Pre-LLM Structure, Room-to-Run & BTC Regime Funnel (`kernel/p46_funnel.go`)
Runs on Stage 1 survivors after concurrent Kline fetch, passing only the **Top 5–6 Strike-Zone** candidates to the LLM:
- **BTC Regime Gate** (`AI500FunnelBTCRegimeGate`): freezes altcoin longs when BTC is bearish on 4h/1h or shows a 15m flash dump (`> 1.5 * ATR14`).
- **Pre-LLM Structural Pre-Filter**:
  - Longs: `4h_aligned && 1h_aligned`, `dist_to_ema20 in [-0.6, +1.0] ATR`, `1h RSI <= 72`, not in `[1.0, 1.5)` chasing volume band while extended.
  - Shorts: `1h` bearish (`price < EMA20 && EMA20 < EMA50`) or `4h` broken, `dist_to_ema20 in [-0.6, +0.6] ATR`, `1h RSI >= 28`.
- **Room-to-Run (`RoomATR >= 2.5`)**: distance to nearest opposing 1h/4h swing high (long) or swing low (short) divided by primary-TF `ATR14`. Also printed in `Computed checks` so the LLM can verify `+1.0R Clear?: YES/NO`.
- **Strike-Zone Readiness Ranking**: prioritizes proximity to EMA20, higher `RoomATR`, and volatility contraction (`squeezeRatio in [0.55, 0.85]`), truncating to `AI500FunnelPromptLimit` (default `6`).

## 4. Production Strategy Prompt Template (English-Only)

> Note: `kernel/engine_prompt.go` (`englishOnlyPromptSection`) strips any custom prompt section containing CJK characters. Paste the pure English prompt below into Strategy Studio (`Entry Standards` / `Custom Prompt`).

```markdown
# STRATEGY PLAYBOOK: LATENCY-RESILIENT STRUCTURE TRADING (60%+ WIN-RATE FOCUS)

## 0. CORE OPERATING PRINCIPLE
This engine polls periodically and executes market orders with 10-40s latency, paired with a mechanical +1.0R profit protector (50% partial + breakeven stop).
Therefore:
- NEVER chase live breakout candles or catch falling knives/wicks (latency destroys edge).
- ONLY enter durable 15m structural setups whose entry window lasts 15-45 minutes AND whose +1.0R mark sits cleanly BEFORE major 1h/4h opposing structure.
- Pick AT MOST ONE highest-quality setup per cycle (Best-of-Batch). If no candidate passes cleanly, output `wait`.

## 1. MANDATORY KILL-SWITCH AUDIT (RUN FIRST ON EVERY CANDIDATE)
- [KS-1 BTC Regime Conflict]: Reject LONGS if BTC 1h is sharply negative (<-0.8%) or actively dumping. Reject SHORTS if BTC 1h is surging (>+1.0%).
- [KS-2 Exhausted Room-to-Run]: Reject if room_atr < 2.0 or price is within 1.5 x 15m ATR14 of an obvious 1h/4h swing high (long) or swing low (short).
- [KS-3 Distribution / Absorption Trap]: Reject LONGS on repeated long upper wicks with rising volume or negative CVD/Taker flow divergence. Reject SHORTS on lower-wick absorption with positive CVD.
- [KS-4 Chasing / Knife-Catching]: Reject oversized climax bars (>1.8 x ATR14 body) moving away from EMA20, or single vertical wicks without 2+ bar higher-low / lower-high confirmation.
- [KS-5 Crowded Positioning]: Reject LONGS if funding >= +0.04%/8h; reject SHORTS if funding <= -0.04%/8h.

## 2. APPROVED ENTRY PLAYBOOKS
- **Playbook A [LONG — Primary] Trend Pullback & Stabilization**: 4h/1h aligned, 15m dist_to_ema20 in [-0.50, +0.75] ATR, quiet pullback (VolRatio < 1.0) with stabilization; SL below swing_low - 0.25*ATR14; unobstructed +1.0R.
- **Playbook B [SHORT — Primary] Distribution Breakdown & Weak Retest**: exhausted rally or 4h/1h bearish with distribution (upper wicks / falling OI / negative CVD), broke 15m support and bouncing weakly toward EMA20 (dist_to_ema20 in [-0.60, +0.40] ATR, VolRatio < 1.0); SL above swing_high + 0.25*ATR14.
- **Playbook C [LONG — Secondary] Post-Breakout Tight Consolidation**: 4h/1h aligned, expansion breakout (VolRatio >= 1.5) 2-6 bars ago, holding tightly above breakout on quiet volume (VolRatio < 1.0), dist_to_ema20 in [+0.20, +1.10] ATR.

## 3. TIERED SIZING
- **Tier A (100% risk budget)**: Zero Kill-Switches + clean Playbook A/B/C + OrderFlow/OI confirms + structural R:R >= 1.8.
- **Tier B (50% risk budget — state "Tier B half-size applied")**: Zero Kill-Switches + clean Playbook A/B/C + EXACTLY ONE minor imperfection (OI flat/unavailable, or R:R 1.40-1.79 with clear +1.0R).
- **Skip (`wait`)**: Any Kill-Switch triggered OR 2+ minor imperfections.

## 4. REQUIRED REASONING FORMAT
For each candidate: `SYMBOL | KS: PASS/FAIL(code) | Playbook: A/B/C/None | VolRegime & Meaning | +1.0R Clear?: YES/NO | Tier: A/B/Skip`
```

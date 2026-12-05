package costmap

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"nofx/market"
	"nofx/store"
)

// ErrNoData is returned when a symbol has no usable candle history.
var ErrNoData = errors.New("costmap: no usable market data for symbol")

// ErrNotSupported is returned when a symbol has no Binance USDT
// perpetual market at all (e.g. a tokenized stock like SP500): a typed
// "not applicable" outcome, not a computation failure. Detection is via
// the futures symbol set (exchangeInfo) or Binance's structured
// invalid-symbol response (code -1121) — never error-text matching.
var ErrNotSupported = errors.New("costmap: symbol has no Binance USDT perpetual market")

// universeSource is an optional Sources extension: the live Binance
// USDT-perpetual symbol set, used to short-circuit symbols that have
// no derivatives market before any kline fetch is attempted.
type universeSource interface {
	FuturesSymbols() (map[string]bool, error)
}

// Sources abstracts every external input of a computation so the engine
// is fully testable with fixtures. The production implementation reads
// Binance klines through the market package and mark/OI from the P6
// localdata snapshot tables.
type Sources interface {
	// Klines returns candles for [from, to] in ascending time order.
	Klines(symbol string, from, to time.Time) ([]market.Kline, error)
	// MarkOI returns the latest snapshot mark price and open-interest
	// notional (USD) for the symbol; ok=false without snapshot coverage.
	MarkOI(symbol string) (mark, oiNotional float64, ok bool)
	// OIHistory returns hourly open-interest points (USD notional) in
	// [from, to] for the ΔOI profile weighting; empty when uncovered.
	OIHistory(symbol string, from, to time.Time) []OIHourPoint
}

// Service computes and caches cost maps. Reads are served from cache;
// a stale or missing entry is computed on demand (one kline fetch). A
// background refresher keeps the watchlist warm: the watchlist is every
// symbol requested through Get/SummaryFor in the last hour — in
// practice exactly the symbols in active strategies, open positions and
// the terminal panel — so no separate symbol plumbing is needed.
type Service struct {
	cfg     Config
	sources Sources

	mu      sync.Mutex
	cache   map[string]*Payload
	cacheAt map[string]time.Time
	watch   map[string]time.Time // symbol → last request time
	locks   map[string]*sync.Mutex
}

// NewService builds a Service over the given sources.
func NewService(cfg Config, sources Sources) *Service {
	if cfg.BinCount <= 0 {
		cfg = DefaultConfig
	}
	return &Service{
		cfg:     cfg,
		sources: sources,
		cache:   make(map[string]*Payload),
		cacheAt: make(map[string]time.Time),
		watch:   make(map[string]time.Time),
		locks:   make(map[string]*sync.Mutex),
	}
}

// ── package-level default (wired in main, mirroring localdata) ──────

var defaultService *Service

// Init builds the default service over the main store and starts it as
// the package default. Call once from main.
func Init(st *store.Store) *Service {
	svc := NewService(DefaultConfig, NewStoreSources(st.MarketData()))
	defaultService = svc
	return svc
}

// Default returns the package default service (nil before Init).
func Default() *Service { return defaultService }

// SetDefault replaces the package default (tests, embedding).
func SetDefault(s *Service) { defaultService = s }

// ── reads ────────────────────────────────────────────────────────────

// Get returns the cost map for a symbol, computing it on a cache miss.
// The returned payload is a copy; callers may not mutate shared state.
func (s *Service) Get(ctx context.Context, symbol string) (*Payload, error) {
	symbol = market.Normalize(symbol)
	s.touch(symbol)
	if p, fresh := s.cached(symbol); fresh {
		cp := *p
		cp.Meta.Cached = true
		return &cp, nil
	}
	lock := s.symbolLock(symbol)
	lock.Lock()
	defer lock.Unlock()
	if p, fresh := s.cached(symbol); fresh {
		cp := *p
		cp.Meta.Cached = true
		return &cp, nil
	}
	p, err := s.compute(ctx, symbol)
	if err != nil {
		// Serve a stale copy rather than nothing when one exists.
		if old, ok := s.anyCached(symbol); ok {
			cp := *old
			cp.Meta.Cached = true
			return &cp, nil
		}
		return nil, err
	}
	s.mu.Lock()
	s.cache[symbol] = p
	s.cacheAt[symbol] = time.Now()
	s.mu.Unlock()
	cp := *p
	return &cp, nil
}

// SummaryFor returns the Tier-2 prompt digest for a symbol, or "" when
// no map is available. Used by the kernel; failures are silent by
// design (the digest is auxiliary context, never a decision input gate).
func (s *Service) SummaryFor(symbol string) string {
	if s == nil {
		return ""
	}
	p, err := s.Get(context.Background(), symbol)
	if err != nil {
		return ""
	}
	return SummaryText(p)
}

func (s *Service) touch(symbol string) {
	s.mu.Lock()
	s.watch[symbol] = time.Now()
	s.mu.Unlock()
}

func (s *Service) symbolLock(symbol string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[symbol]
	if !ok {
		l = &sync.Mutex{}
		s.locks[symbol] = l
	}
	return l
}

func (s *Service) cached(symbol string) (*Payload, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.cache[symbol]
	if !ok {
		return nil, false
	}
	return p, time.Since(s.cacheAt[symbol]) < s.cfg.CacheTTL
}

func (s *Service) anyCached(symbol string) (*Payload, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.cache[symbol]
	return p, ok
}

// ── background refresher ─────────────────────────────────────────────

// Run refreshes watchlist symbols on the configured cadence until ctx
// is cancelled. Symbols drop off the watchlist after one hour without
// a request.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("📴 cost map service stopped")
			return
		case <-ticker.C:
			s.refreshWatchlist(ctx)
		}
	}
}

func (s *Service) refreshWatchlist(ctx context.Context) {
	s.mu.Lock()
	cutoff := time.Now().Add(-time.Hour)
	symbols := make([]string, 0, len(s.watch))
	for sym, at := range s.watch {
		if at.Before(cutoff) {
			delete(s.watch, sym)
			continue
		}
		if _, fresh := s.cache[sym]; fresh && time.Since(s.cacheAt[sym]) < s.cfg.CacheTTL {
			continue
		}
		symbols = append(symbols, sym)
	}
	s.mu.Unlock()
	for _, sym := range symbols {
		if _, err := s.Get(ctx, sym); err != nil && !errors.Is(err, ErrNotSupported) {
			log.Printf("⚠️ cost map: refresh %s failed (serving last good map): %v", sym, err)
		}
	}
}

// ── computation ──────────────────────────────────────────────────────

func (s *Service) compute(ctx context.Context, symbol string) (*Payload, error) {
	// Symbols outside the Binance USDT-perpetual universe (tokenized
	// stocks, spot-only assets) have no cost map by definition. Check
	// the futures symbol set first when the source can provide it; a
	// failed set lookup falls through to the kline fetch, whose typed
	// invalid-symbol response maps to the same outcome.
	if us, ok := s.sources.(universeSource); ok {
		if set, err := us.FuturesSymbols(); err == nil && set != nil && !set[symbol] {
			return nil, ErrNotSupported
		}
	}

	now := time.Now().UTC()
	from := now.AddDate(0, 0, -s.cfg.LookbackDays)

	klines, err := s.sources.Klines(symbol, from, now)
	if err != nil {
		if errors.Is(err, market.ErrInvalidSymbol) {
			return nil, ErrNotSupported
		}
		return nil, err
	}
	if len(klines) == 0 {
		return nil, ErrNoData
	}

	mark, oiNotional, hasOI := s.sources.MarkOI(symbol)
	if mark <= 0 {
		mark = klines[len(klines)-1].Close
	}
	if mark <= 0 {
		return nil, ErrNoData
	}

	oiHist := s.sources.OIHistory(symbol, from, now)
	bins := BuildCostProfile(klines, mark, oiHist, now, s.cfg)
	var total float64
	for _, b := range bins {
		total += b.LongCost + b.ShortCost
	}
	if total <= 0 {
		return nil, ErrNoData
	}

	calibrated := Calibrate(bins, oiNotional, avgDailyQuoteVolume(klines, s.cfg.LookbackDays))
	EstimateLiquidations(bins, s.cfg)
	signals, keyLevels := DeriveSignals(bins, mark)

	_, step := binGrid(mark, s.cfg)
	p := &Payload{
		Symbol:    symbol,
		MarkPrice: mark,
		Estimate:  true,
		Meta: Meta{
			Model:              "vap-costmap",
			AssumptionsVersion: s.cfg.AssumptionsVersion,
			LookbackDays:       s.cfg.LookbackDays,
			Timeframe:          s.cfg.Timeframe,
			BinCount:           s.cfg.BinCount,
			BinStep:            step,
			RangePct:           s.cfg.RangePct,
			OICalibrated:       calibrated && hasOI,
			ComputedAt:         now,
		},
		Bins:      bins,
		Signals:   signals,
		KeyLevels: keyLevels,
	}
	if calibrated && hasOI {
		p.Meta.OIUsed = oiNotional
	}
	RoundPayload(p)
	return p, nil
}

// avgDailyQuoteVolume is the calibration fallback when no measured OI
// is available: the symbol's mean daily quote volume over the profile
// window (a churn-scale proxy for standing interest, flagged as such
// via Meta.OICalibrated=false).
func avgDailyQuoteVolume(klines []market.Kline, days int) float64 {
	if days <= 0 {
		days = 30
	}
	var sum float64
	for _, k := range klines {
		qv := k.QuoteVolume
		if qv <= 0 {
			qv = k.Volume * (k.High + k.Low + k.Close) / 3
		}
		sum += qv
	}
	return sum / float64(days)
}

// ── production sources (store snapshots + market klines) ────────────

// StoreSources implements Sources over the main store's snapshot tables
// and the market package's Binance kline range fetch.
type StoreSources struct {
	md *store.MarketDataStore

	universeMu  sync.Mutex
	universe    map[string]bool
	universeAt  time.Time
	universeTTL time.Duration
}

// NewStoreSources builds production sources over a MarketDataStore.
func NewStoreSources(md *store.MarketDataStore) *StoreSources {
	return &StoreSources{md: md, universeTTL: time.Hour}
}

// FuturesSymbols returns the live Binance USDT-perpetual symbol set
// (TRADING perpetuals quoted in USDT) from fapi exchangeInfo, cached
// for an hour: the authoritative "has a derivatives market" test used
// to short-circuit unsupported symbols.
func (s *StoreSources) FuturesSymbols() (map[string]bool, error) {
	s.universeMu.Lock()
	defer s.universeMu.Unlock()
	if s.universe != nil && time.Since(s.universeAt) < s.universeTTL {
		return s.universe, nil
	}
	info, err := market.NewAPIClient().GetExchangeInfo()
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(info.Symbols))
	for _, sym := range info.Symbols {
		if sym.Status == "TRADING" && sym.ContractType == "PERPETUAL" && sym.QuoteAsset == "USDT" {
			set[sym.Symbol] = true
		}
	}
	s.universe = set
	s.universeAt = time.Now()
	return set, nil
}

// Klines fetches hourly candles through the market package.
func (s *StoreSources) Klines(symbol string, from, to time.Time) ([]market.Kline, error) {
	return market.GetKlinesRange(symbol, "1h", from, to)
}

// MarkOI reads the freshest snapshot row for the symbol (within the
// last hour) for mark price and OI notional.
func (s *StoreSources) MarkOI(symbol string) (float64, float64, bool) {
	now := time.Now().UTC()
	rows, err := s.md.SnapshotSeries(market.Normalize(symbol), now.Add(-time.Hour), now)
	if err != nil || len(rows) == 0 {
		return 0, 0, false
	}
	last := rows[len(rows)-1]
	mark := last.MarkPrice
	if mark <= 0 {
		mark = last.LastPrice
	}
	var oi float64
	if last.OpenInterestVal != nil {
		oi = *last.OpenInterestVal
	}
	if mark <= 0 {
		return 0, 0, false
	}
	return mark, oi, true
}

// OIHistory aggregates snapshot rows into hourly OI points.
func (s *StoreSources) OIHistory(symbol string, from, to time.Time) []OIHourPoint {
	rows, err := s.md.SnapshotSeries(market.Normalize(symbol), from, to)
	if err != nil || len(rows) == 0 {
		return nil
	}
	type agg struct{ first, last float64 }
	hours := make(map[int64]*agg)
	var order []int64
	for _, r := range rows {
		var v float64
		switch {
		case r.OpenInterestVal != nil && *r.OpenInterestVal > 0:
			v = *r.OpenInterestVal
		case r.OpenInterest != nil && *r.OpenInterest > 0 && r.LastPrice > 0:
			v = *r.OpenInterest * r.LastPrice
		default:
			continue
		}
		h := r.CapturedAt.Truncate(time.Hour).Unix()
		a, ok := hours[h]
		if !ok {
			a = &agg{first: v, last: v}
			hours[h] = a
			order = append(order, h)
		}
		a.last = v
	}
	out := make([]OIHourPoint, 0, len(order))
	for _, h := range order {
		a := hours[h]
		out = append(out, OIHourPoint{
			HourStart: time.Unix(h, 0).UTC(),
			OIStart:   a.first,
			OIEnd:     a.last,
		})
	}
	return out
}

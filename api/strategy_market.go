package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"time"

	"nofx/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Strategy market (P24b restore) — SECURITY GATE.
//
// The historical public-strategy endpoint leaked the author's full config
// JSON whenever config_visible was true (including external_data_sources
// headers with user API keys). That endpoint was removed in P4b and must
// not come back in that shape.
//
// The restored market therefore serializes public views EXCLUSIVELY
// through PublicStrategyView, an explicit field allowlist built
// field-by-field from the stored strategy. The raw Config JSON is never
// copied into a response. The only config-derived data allowed out is
// PublicConfigSummary — structural, non-credential facts (strategy type,
// coin-source type, timeframe list, NAMES of enabled indicators, headline
// risk caps, grid symbol/level count) — and only in the detail view when
// the author set config_visible. Deliberately excluded everywhere:
//   - custom_prompt and prompt_sections (the author's prompt IP)
//   - external_data_sources (URLs + credential headers)
//   - any API keys / endpoints / secrets of any kind
//
// The full config crosses the trust boundary only when a logged-in user
// explicitly clones a public strategy: the clone becomes THEIR strategy
// (new owner), which is the same trust level as reading their own config.
//
// All market endpoints sit behind authMiddleware: "public" here means
// published to the market for other signed-in users, not anonymous access.

// PublicConfigSummary is the allowlisted structural digest of a strategy
// config for the market detail view.
type PublicConfigSummary struct {
	StrategyType       string   `json:"strategy_type"`
	Language           string   `json:"language,omitempty"`
	CoinSourceType     string   `json:"coin_source_type,omitempty"`
	Timeframes         []string `json:"timeframes,omitempty"`
	EnabledIndicators  []string `json:"enabled_indicators,omitempty"`
	MaxPositions       int      `json:"max_positions,omitempty"`
	BTCETHMaxLeverage  int      `json:"btc_eth_max_leverage,omitempty"`
	AltcoinMaxLeverage int      `json:"altcoin_max_leverage,omitempty"`
	MinConfidence      int      `json:"min_confidence,omitempty"`
	GridSymbol         string   `json:"grid_symbol,omitempty"`
	GridCount          int      `json:"grid_count,omitempty"`
}

// PublicStrategyView is the ONLY shape in which a published strategy may
// leave the server for non-owners.
type PublicStrategyView struct {
	ID            string               `json:"id"`
	Name          string               `json:"name"`
	Description   string               `json:"description"`
	Author        string               `json:"author"` // display name (email local part)
	StrategyType  string               `json:"strategy_type"`
	ConfigVisible bool                 `json:"config_visible"`
	UsedBy        int                  `json:"used_by"`
	CreatedAt     time.Time            `json:"created_at"`
	UpdatedAt     time.Time            `json:"updated_at"`
	ConfigSummary *PublicConfigSummary `json:"config_summary,omitempty"`
}

// authorDisplay derives a display name from an email address without
// exposing the full address.
func authorDisplay(email string) string {
	if i := strings.Index(email, "@"); i > 0 {
		return email[:i]
	}
	return email
}

// enabledIndicatorNames lists the json names of the enable_* switches that
// are on. Only bool fields are considered, so structured/nested config
// (external data sources, periods) can never leak through this path.
func enabledIndicatorNames(ind store.IndicatorConfig) []string {
	v := reflect.ValueOf(ind)
	t := v.Type()
	var names []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Type.Kind() != reflect.Bool || !v.Field(i).Bool() {
			continue
		}
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if strings.HasPrefix(tag, "enable_") {
			names = append(names, tag)
		}
	}
	return names
}

// summarizeConfig builds the allowlisted structural summary from a parsed
// config. It copies scalar facts only — never strings authored by the
// user (no prompt text, no source URLs, no headers).
func summarizeConfig(cfg *store.StrategyConfig) *PublicConfigSummary {
	if cfg == nil {
		return nil
	}
	summary := &PublicConfigSummary{
		StrategyType: cfg.StrategyType,
		Language:     cfg.Language,
	}
	if summary.StrategyType == "" {
		summary.StrategyType = "ai_trading"
	}
	if cfg.StrategyType == "grid_trading" {
		if cfg.GridConfig != nil {
			summary.GridSymbol = cfg.GridConfig.Symbol
			summary.GridCount = cfg.GridConfig.GridCount
		}
		return summary
	}
	summary.CoinSourceType = cfg.CoinSource.SourceType
	summary.Timeframes = append(summary.Timeframes, cfg.Indicators.Klines.SelectedTimeframes...)
	summary.EnabledIndicators = enabledIndicatorNames(cfg.Indicators)
	summary.MaxPositions = cfg.RiskControl.MaxPositions
	summary.BTCETHMaxLeverage = cfg.RiskControl.BTCETHMaxLeverage
	summary.AltcoinMaxLeverage = cfg.RiskControl.AltcoinMaxLeverage
	summary.MinConfidence = cfg.RiskControl.MinConfidence
	return summary
}

// toPublicStrategyView converts a stored strategy into its public shape.
// includeSummary must only be true for the detail view of a strategy whose
// author enabled config visibility.
func (s *Server) toPublicStrategyView(st *store.Strategy, usedBy int, includeSummary bool) PublicStrategyView {
	view := PublicStrategyView{
		ID:            st.ID,
		Name:          st.Name,
		Description:   st.Description,
		ConfigVisible: st.ConfigVisible,
		UsedBy:        usedBy,
		CreatedAt:     st.CreatedAt,
		UpdatedAt:     st.UpdatedAt,
		StrategyType:  "ai_trading",
	}
	if author, err := s.store.User().GetByID(st.UserID); err == nil && author != nil {
		view.Author = authorDisplay(author.Email)
	}
	cfg, err := st.ParseConfig()
	if err == nil && cfg != nil {
		if cfg.StrategyType != "" {
			view.StrategyType = cfg.StrategyType
		}
		if includeSummary && st.ConfigVisible {
			view.ConfigSummary = summarizeConfig(cfg)
		}
	}
	return view
}

// handleListPublicStrategies lists published strategies (market browse).
func (s *Server) handleListPublicStrategies(c *gin.Context) {
	strategies, err := s.store.Strategy().ListPublic()
	if err != nil {
		SafeInternalError(c, "Failed to list public strategies", err)
		return
	}
	ids := make([]string, 0, len(strategies))
	for _, st := range strategies {
		ids = append(ids, st.ID)
	}
	usage, err := s.store.Strategy().CountTradersByStrategy(ids)
	if err != nil {
		SafeInternalError(c, "Failed to count strategy usage", err)
		return
	}
	result := make([]PublicStrategyView, 0, len(strategies))
	for _, st := range strategies {
		result = append(result, s.toPublicStrategyView(st, usage[st.ID], false))
	}
	c.JSON(http.StatusOK, gin.H{"strategies": result})
}

// handleGetPublicStrategy returns one published strategy's detail view.
func (s *Server) handleGetPublicStrategy(c *gin.Context) {
	st, err := s.store.Strategy().GetPublicByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Strategy not found"})
		return
	}
	usage, err := s.store.Strategy().CountTradersByStrategy([]string{st.ID})
	if err != nil {
		SafeInternalError(c, "Failed to count strategy usage", err)
		return
	}
	c.JSON(http.StatusOK, s.toPublicStrategyView(st, usage[st.ID], true))
}

// handleClonePublicStrategy imports a published strategy into the
// caller's own strategy list. The clone is a fresh, private, inactive
// strategy owned by the caller; the full config is copied because the
// caller becomes its owner (same trust level as their own strategies).
func (s *Server) handleClonePublicStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	source, err := s.store.Strategy().GetPublicByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Strategy not found"})
		return
	}

	// Copy the config but reset its publish flags: a clone starts private.
	configJSON := source.Config
	var cfg store.StrategyConfig
	if err := json.Unmarshal([]byte(source.Config), &cfg); err == nil {
		cfg.PublishConfig = &store.PublishStrategyConfig{IsPublic: false, ConfigVisible: true}
		if b, err := json.Marshal(&cfg); err == nil {
			configJSON = string(b)
		}
	}

	clone := &store.Strategy{
		ID:            uuid.New().String(),
		UserID:        userID,
		Name:          source.Name + " (copy)",
		Description:   source.Description,
		IsActive:      false,
		IsDefault:     false,
		IsPublic:      false,
		ConfigVisible: true,
		Config:        configJSON,
	}
	if err := s.store.Strategy().Create(clone); err != nil {
		SafeInternalError(c, "Failed to clone strategy", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": clone.ID, "message": "Strategy cloned to your strategies"})
}

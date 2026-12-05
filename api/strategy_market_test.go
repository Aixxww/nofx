package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"nofx/store"

	"github.com/gin-gonic/gin"
)

// Canary strings planted in every credential/IP-bearing field of a
// strategy config. None of them may ever appear in a public market
// payload, regardless of the author's config_visible flag.
var marketCanaries = []string{
	"CANARY_CUSTOM_PROMPT_7f3a",
	"CANARY_SECTION_ROLE_1b2c",
	"CANARY_SECTION_FREQ_3d4e",
	"CANARY_SECTION_ENTRY_5f60",
	"CANARY_SECTION_DECISION_7182",
	"CANARY_DS_URL_HOST_93a4",
	"CANARY_DS_API_KEY_b5c6",
	"CANARY_DS_AUTH_d7e8",
}

func canaryConfigJSON(t *testing.T) string {
	t.Helper()
	cfg := store.StrategyConfig{
		StrategyType: "ai_trading",
		Language:     "en",
	}
	cfg.CoinSource.SourceType = "ai500"
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h"}
	cfg.Indicators.EnableEMA = true
	cfg.Indicators.EnableRSI = true
	cfg.Indicators.ExternalDataSources = []store.ExternalDataSource{
		{
			Name:   "private-feed",
			Type:   "api",
			URL:    "https://CANARY_DS_URL_HOST_93a4.example.com/feed?token=abc",
			Method: "GET",
			Headers: map[string]string{
				"X-Api-Key":     "CANARY_DS_API_KEY_b5c6",
				"Authorization": "Bearer CANARY_DS_AUTH_d7e8",
			},
		},
	}
	cfg.CustomPrompt = "trade aggressively CANARY_CUSTOM_PROMPT_7f3a"
	cfg.PromptSections = store.PromptSectionsConfig{
		RoleDefinition:   "role CANARY_SECTION_ROLE_1b2c",
		TradingFrequency: "freq CANARY_SECTION_FREQ_3d4e",
		EntryStandards:   "entry CANARY_SECTION_ENTRY_5f60",
		DecisionProcess:  "decision CANARY_SECTION_DECISION_7182",
	}
	cfg.RiskControl.MaxPositions = 4
	cfg.RiskControl.BTCETHMaxLeverage = 20
	cfg.RiskControl.AltcoinMaxLeverage = 10
	cfg.RiskControl.MinConfidence = 75
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal canary config: %v", err)
	}
	// Sanity: the stored config really does contain every canary.
	for _, canary := range marketCanaries {
		if !strings.Contains(string(raw), canary) {
			t.Fatalf("canary %s missing from the seeded config JSON", canary)
		}
	}
	return string(raw)
}

func assertNoCanaries(t *testing.T, label string, payload []byte) {
	t.Helper()
	for _, canary := range marketCanaries {
		if strings.Contains(string(payload), canary) {
			t.Errorf("%s leaked canary %s in payload: %s", label, canary, payload)
		}
	}
	// Structural tripwires: the public payload must not even carry the
	// field names that transport secrets or prompt IP.
	for _, field := range []string{"custom_prompt", "prompt_sections", "external_data_sources", "headers", "config\""} {
		if strings.Contains(string(payload), field) {
			t.Errorf("%s contains forbidden field marker %q: %s", label, field, payload)
		}
	}
}

func TestStrategyMarketWhitelistCanary(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "author-1", "strategy.author@example.com", "pw-author-123")

	configJSON := canaryConfigJSON(t)
	for _, visible := range []bool{true, false} {
		st := &store.Strategy{
			ID:            map[bool]string{true: "strat-visible", false: "strat-hidden"}[visible],
			UserID:        "author-1",
			Name:          "Canary Strategy",
			Description:   "public description",
			IsPublic:      true,
			ConfigVisible: visible,
			Config:        configJSON,
		}
		if err := s.store.Strategy().Create(st); err != nil {
			t.Fatalf("create strategy (visible=%v): %v", visible, err)
		}

		// List view (never carries a summary).
		listPayload, err := json.Marshal(s.toPublicStrategyView(st, 3, false))
		if err != nil {
			t.Fatalf("marshal list view: %v", err)
		}
		assertNoCanaries(t, "list view", listPayload)

		// Detail view (summary only when the author opted into visibility).
		detailPayload, err := json.Marshal(s.toPublicStrategyView(st, 3, true))
		if err != nil {
			t.Fatalf("marshal detail view: %v", err)
		}
		assertNoCanaries(t, "detail view", detailPayload)

		var view PublicStrategyView
		if err := json.Unmarshal(detailPayload, &view); err != nil {
			t.Fatalf("unmarshal detail view: %v", err)
		}
		if view.Author != "strategy.author" {
			t.Errorf("author display should be the email local part, got %q", view.Author)
		}
		if view.UsedBy != 3 {
			t.Errorf("used_by should pass through, got %d", view.UsedBy)
		}
		if visible {
			if view.ConfigSummary == nil {
				t.Fatal("config_visible=true detail must include the summary")
			}
			if view.ConfigSummary.CoinSourceType != "ai500" || view.ConfigSummary.MaxPositions != 4 {
				t.Errorf("summary scalars wrong: %+v", view.ConfigSummary)
			}
			joined := strings.Join(view.ConfigSummary.EnabledIndicators, ",")
			if !strings.Contains(joined, "enable_ema") || !strings.Contains(joined, "enable_rsi") {
				t.Errorf("summary should list enabled indicator names, got %v", view.ConfigSummary.EnabledIndicators)
			}
		} else if view.ConfigSummary != nil {
			t.Errorf("config_visible=false detail must not include a summary, got %+v", view.ConfigSummary)
		}
	}
}

// The list/detail handlers must only serve published strategies, and
// cloning must import the full config into a PRIVATE strategy owned by
// the cloner (the one place the full config crosses, by explicit choice).
func TestStrategyMarketHandlersAndClone(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "author-2", "author2@example.com", "pw-author-123")
	createP24bUser(t, s, "cloner-1", "cloner@example.com", "pw-cloner-123")
	configJSON := canaryConfigJSON(t)

	pub := &store.Strategy{ID: "strat-pub", UserID: "author-2", Name: "Pub", IsPublic: true, ConfigVisible: true, Config: configJSON}
	if err := s.store.Strategy().Create(pub); err != nil {
		t.Fatalf("create public strategy: %v", err)
	}
	priv := &store.Strategy{ID: "strat-priv", UserID: "author-2", Name: "Priv", IsPublic: false, Config: configJSON}
	if err := s.store.Strategy().Create(priv); err != nil {
		t.Fatalf("create private strategy: %v", err)
	}

	// List endpoint: only the public one, canary-free on the wire.
	code, resp := callP24bHandler(t, s.handleListPublicStrategies, nil, map[string]interface{}{"user_id": "cloner-1"}, nil)
	if code != http.StatusOK {
		t.Fatalf("list: got %d %v", code, resp)
	}
	listRaw, _ := json.Marshal(resp)
	assertNoCanaries(t, "list endpoint", listRaw)
	strategies, _ := resp["strategies"].([]interface{})
	if len(strategies) != 1 {
		t.Fatalf("list should contain exactly the 1 public strategy, got %d", len(strategies))
	}

	// Detail of a non-public strategy → 404.
	code, _ = callP24bHandler(t, s.handleGetPublicStrategy, nil, map[string]interface{}{"user_id": "cloner-1"}, gin.Params{{Key: "id", Value: "strat-priv"}})
	if code != http.StatusNotFound {
		t.Fatalf("detail of private strategy: got %d, want 404", code)
	}

	// Clone: full config imported, owned by the cloner, NOT public.
	code, resp = callP24bHandler(t, s.handleClonePublicStrategy, nil, map[string]interface{}{"user_id": "cloner-1"}, gin.Params{{Key: "id", Value: "strat-pub"}})
	if code != http.StatusOK {
		t.Fatalf("clone: got %d %v", code, resp)
	}
	cloneID, _ := resp["id"].(string)
	if cloneID == "" {
		t.Fatal("clone returned no id")
	}
	clone, err := s.store.Strategy().Get("cloner-1", cloneID)
	if err != nil {
		t.Fatalf("load clone: %v", err)
	}
	if clone.IsPublic {
		t.Error("clone must start private (is_public=false)")
	}
	if !strings.Contains(clone.Config, "CANARY_CUSTOM_PROMPT_7f3a") {
		t.Error("clone should carry the full config (the cloner is its owner now)")
	}
	cloneCfg, err := clone.ParseConfig()
	if err != nil {
		t.Fatalf("parse clone config: %v", err)
	}
	if cloneCfg.PublishConfig == nil || cloneCfg.PublishConfig.IsPublic {
		t.Error("clone config publish flags must be reset to private")
	}
}

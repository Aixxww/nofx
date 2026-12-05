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
		// P26 (M2b): the author label is a pseudonymous id-derived tag —
		// no part of the author's email may surface.
		if view.Author != "Trader #author-1" {
			t.Errorf("author display should be the id-derived label, got %q", view.Author)
		}
		if strings.Contains(view.Author, "@") || strings.Contains(view.Author, "strategy.author") {
			t.Errorf("author display leaks email material: %q", view.Author)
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

// assertNoCanaryValues checks only the canary VALUES (not the field-name
// tripwires of assertNoCanaries): a stored config row and the owner's own
// GET legitimately carry field names like "external_data_sources" — what
// must never cross is the secret material itself.
func assertNoCanaryValues(t *testing.T, label string, payload []byte) {
	t.Helper()
	for _, canary := range marketCanaries {
		if strings.Contains(string(payload), canary) {
			t.Errorf("%s leaked canary value %s: %s", label, canary, payload)
		}
	}
}

// credentialCanaries are the canaries planted in credential material
// (data-source endpoint + header values). They must never reach a clone,
// under either config_visible setting (P26, M2a).
var credentialCanaries = []string{
	"CANARY_DS_URL_HOST_93a4",
	"CANARY_DS_API_KEY_b5c6",
	"CANARY_DS_AUTH_d7e8",
}

func assertNoCredentialCanaries(t *testing.T, label string, payload []byte) {
	t.Helper()
	for _, canary := range credentialCanaries {
		if strings.Contains(string(payload), canary) {
			t.Errorf("%s leaked credential canary %s: %s", label, canary, payload)
		}
	}
}

// The list/detail handlers must only serve published strategies, and
// cloning must import a SANITIZED config into a PRIVATE strategy owned
// by the cloner: credentials never cross (P26, M2a), prompt IP crosses
// only when the author made the config visible, and the clone itself
// starts with config_visible=false.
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

	// Clone of the config_visible=true strategy: prompt IP may carry
	// (the author opted into visibility), credentials must NOT, and the
	// clone starts private with config_visible=false.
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
	if clone.ConfigVisible {
		t.Error("clone must start with config_visible=false (P26)")
	}
	assertNoCredentialCanaries(t, "stored clone row (visible source)", []byte(clone.Config))
	if !strings.Contains(clone.Config, "CANARY_CUSTOM_PROMPT_7f3a") {
		t.Error("config_visible=true clone should keep the author's prompt")
	}
	cloneCfg, err := clone.ParseConfig()
	if err != nil {
		t.Fatalf("parse clone config: %v", err)
	}
	if cloneCfg.PublishConfig == nil || cloneCfg.PublishConfig.IsPublic || cloneCfg.PublishConfig.ConfigVisible {
		t.Error("clone config publish flags must be reset to private + hidden")
	}
	if len(cloneCfg.Indicators.ExternalDataSources) != 1 {
		t.Fatalf("clone should keep the data-source skeleton, got %d sources", len(cloneCfg.Indicators.ExternalDataSources))
	}
	ds := cloneCfg.Indicators.ExternalDataSources[0]
	if ds.URL != "" || len(ds.Headers) != 0 {
		t.Errorf("clone data source must have endpoint + headers stripped, got url=%q headers=%v", ds.URL, ds.Headers)
	}
	if ds.Name != "private-feed" {
		t.Errorf("clone data source should keep its shape (name), got %q", ds.Name)
	}

	// The cloner's own-strategy GET — the read path the P25/agy review
	// showed leaking the author's secrets — must be credential-free too.
	code, resp = callP24bHandler(t, s.handleGetStrategy, nil, map[string]interface{}{"user_id": "cloner-1"}, gin.Params{{Key: "id", Value: cloneID}})
	if code != http.StatusOK {
		t.Fatalf("cloner GET clone: got %d %v", code, resp)
	}
	getRaw, _ := json.Marshal(resp)
	assertNoCredentialCanaries(t, "cloner own-GET of clone", getRaw)
}

// Cloning a public strategy whose author kept config_visible=false must
// strip the prompt IP as well: the stored clone (and anything the cloner
// can read back) contains NONE of the canaries (P26, M2a). A source with
// an unparseable config is refused, never copied raw.
func TestStrategyMarketCloneHiddenConfigAndCorruptSource(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "author-3", "author3@example.com", "pw-author-123")
	createP24bUser(t, s, "cloner-2", "cloner2@example.com", "pw-cloner-123")
	configJSON := canaryConfigJSON(t)

	hidden := &store.Strategy{ID: "strat-pub-hidden", UserID: "author-3", Name: "PubHidden", IsPublic: true, ConfigVisible: false, Config: configJSON}
	if err := s.store.Strategy().Create(hidden); err != nil {
		t.Fatalf("create hidden-config public strategy: %v", err)
	}
	corrupt := &store.Strategy{ID: "strat-pub-corrupt", UserID: "author-3", Name: "PubCorrupt", IsPublic: true, ConfigVisible: true, Config: "{not-a-config"}
	if err := s.store.Strategy().Create(corrupt); err != nil {
		t.Fatalf("create corrupt public strategy: %v", err)
	}

	code, resp := callP24bHandler(t, s.handleClonePublicStrategy, nil, map[string]interface{}{"user_id": "cloner-2"}, gin.Params{{Key: "id", Value: "strat-pub-hidden"}})
	if code != http.StatusOK {
		t.Fatalf("clone hidden-config: got %d %v", code, resp)
	}
	cloneID, _ := resp["id"].(string)
	clone, err := s.store.Strategy().Get("cloner-2", cloneID)
	if err != nil {
		t.Fatalf("load hidden-config clone: %v", err)
	}
	assertNoCanaryValues(t, "stored clone row (hidden source)", []byte(clone.Config))
	cloneCfg, err := clone.ParseConfig()
	if err != nil {
		t.Fatalf("parse hidden-config clone: %v", err)
	}
	if cloneCfg.CustomPrompt != "" {
		t.Errorf("hidden-config clone must not carry custom_prompt, got %q", cloneCfg.CustomPrompt)
	}
	// The tradable skeleton survives: coin source + risk caps intact.
	if cloneCfg.CoinSource.SourceType != "ai500" || cloneCfg.RiskControl.MaxPositions != 4 {
		t.Errorf("hidden-config clone lost its tradable skeleton: %+v", cloneCfg)
	}

	code, resp = callP24bHandler(t, s.handleGetStrategy, nil, map[string]interface{}{"user_id": "cloner-2"}, gin.Params{{Key: "id", Value: cloneID}})
	if code != http.StatusOK {
		t.Fatalf("cloner GET hidden-config clone: got %d %v", code, resp)
	}
	getRaw, _ := json.Marshal(resp)
	assertNoCanaryValues(t, "cloner own-GET of hidden-config clone", getRaw)

	// Corrupt source config → clone refused with an error, no row created.
	before, _ := s.store.Strategy().List("cloner-2")
	code, _ = callP24bHandler(t, s.handleClonePublicStrategy, nil, map[string]interface{}{"user_id": "cloner-2"}, gin.Params{{Key: "id", Value: "strat-pub-corrupt"}})
	if code != http.StatusBadRequest {
		t.Fatalf("clone corrupt source: got %d, want 400", code)
	}
	after, _ := s.store.Strategy().List("cloner-2")
	if len(after) != len(before) {
		t.Errorf("refused clone must not create a row: before=%d after=%d", len(before), len(after))
	}
}

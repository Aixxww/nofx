package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"nofx/store"

	"github.com/gin-gonic/gin"
)

// P32 regression tests for the strategy flag cluster (#3/#32/#33),
// the update-ordering fix (#4/#92) and the RR default (#5).

func p32MinimalConfig() map[string]interface{} {
	return map[string]interface{}{
		"strategy_type": "ai_trading",
		"language":      "en",
		"ai_config": map[string]interface{}{
			"coin_source": map[string]interface{}{"source_type": "ai500"},
			"risk_control": map[string]interface{}{
				"max_positions":         4,
				"min_risk_reward_ratio": 2.5,
				"btc_eth_max_leverage":  10,
				"altcoin_max_leverage":  5,
				"min_confidence":        70,
				"min_position_size":     20,
			},
		},
	}
}

func p32Create(t *testing.T, s *Server, userID string, body map[string]interface{}) (int, map[string]interface{}) {
	t.Helper()
	return callP24bHandler(t, s.handleCreateStrategy, body, map[string]interface{}{"user_id": userID}, nil)
}

func p32Load(t *testing.T, s *Server, userID, id string) *store.Strategy {
	t.Helper()
	st, err := s.store.Strategy().Get(userID, id)
	if err != nil {
		t.Fatalf("load strategy %s: %v", id, err)
	}
	return st
}

func p32StoredPublishConfig(t *testing.T, st *store.Strategy) *store.PublishStrategyConfig {
	t.Helper()
	var cfg store.StrategyConfig
	if err := json.Unmarshal([]byte(st.Config), &cfg); err != nil {
		t.Fatalf("unmarshal stored config: %v", err)
	}
	return cfg.PublishConfig
}

// #3: an explicit config_visible:false on create must be stored false
// (pre-P32 the stored value was overwritten from the embedded
// publish_config / defaults).
func TestP32CreateExplicitFlagsHonored(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-1", "p32-1@example.com", "pw-p32-123")

	code, resp := p32Create(t, s, "u-p32-1", map[string]interface{}{
		"name":           "Explicit Flags",
		"config":         p32MinimalConfig(),
		"is_public":      true,
		"config_visible": false,
	})
	if code != http.StatusOK {
		t.Fatalf("create: got %d %v", code, resp)
	}
	id, _ := resp["id"].(string)
	st := p32Load(t, s, "u-p32-1", id)
	if !st.IsPublic {
		t.Error("is_public=true must be stored true")
	}
	if st.ConfigVisible {
		t.Error("explicit config_visible=false must be stored false (#3)")
	}
	pc := p32StoredPublishConfig(t, st)
	if pc == nil || !pc.IsPublic || pc.ConfigVisible {
		t.Errorf("stored publish_config must mirror the columns {true,false}, got %+v", pc)
	}
}

// #33: creating from file-borne data (an exported public strategy's
// config, whose publish_config says public+visible) must NOT silently
// produce a public+visible row — no explicit top-level fields means
// the row starts private and hidden.
func TestP32CreateFromExportEnvelopeStaysPrivateHidden(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-2", "p32-2@example.com", "pw-p32-123")

	cfg := p32MinimalConfig()
	cfg["publish_config"] = map[string]interface{}{
		"is_public":      true,
		"config_visible": true,
	}
	code, resp := p32Create(t, s, "u-p32-2", map[string]interface{}{
		"name":   "Imported Public Strategy",
		"config": cfg,
	})
	if code != http.StatusOK {
		t.Fatalf("create: got %d %v", code, resp)
	}
	id, _ := resp["id"].(string)
	st := p32Load(t, s, "u-p32-2", id)
	if st.IsPublic {
		t.Error("imported row must start private (#33)")
	}
	if st.ConfigVisible {
		t.Error("imported row must start hidden (#33)")
	}
	pc := p32StoredPublishConfig(t, st)
	if pc == nil || pc.IsPublic || pc.ConfigVisible {
		t.Errorf("stored publish_config must be rewritten to {false,false}, got %+v", pc)
	}
}

// Plain create with no publish data anywhere keeps the legacy default
// (private, config_visible=true — inert while private).
func TestP32CreatePlainDefaults(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-3", "p32-3@example.com", "pw-p32-123")

	code, resp := p32Create(t, s, "u-p32-3", map[string]interface{}{
		"name":   "Plain",
		"config": p32MinimalConfig(),
	})
	if code != http.StatusOK {
		t.Fatalf("create: got %d %v", code, resp)
	}
	st := p32Load(t, s, "u-p32-3", resp["id"].(string))
	if st.IsPublic {
		t.Error("plain create must be private")
	}
	if !st.ConfigVisible {
		t.Error("plain create keeps the legacy config_visible=true default")
	}
}

// Canary (task-specified): a strategy created hidden via the create
// endpoint serves NO config summary in the market detail view, and a
// clone of it carries no credential material.
func TestP32CreateHiddenThenCloneSanitized(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "author-p32", "author-p32@example.com", "pw-author-123")
	createP24bUser(t, s, "cloner-p32", "cloner-p32@example.com", "pw-cloner-123")

	code, resp := p32Create(t, s, "author-p32", map[string]interface{}{
		"name":           "Hidden Canary",
		"config":         json.RawMessage(canaryConfigJSON(t)),
		"is_public":      true,
		"config_visible": false,
	})
	if code != http.StatusOK {
		t.Fatalf("create: got %d %v", code, resp)
	}
	id, _ := resp["id"].(string)
	st := p32Load(t, s, "author-p32", id)
	if st.ConfigVisible {
		t.Fatal("created strategy must be hidden")
	}

	// Market detail: public but hidden → no summary, no canaries.
	code, detail := callP24bHandler(t, s.handleGetPublicStrategy, nil,
		map[string]interface{}{"user_id": "cloner-p32"}, gin.Params{{Key: "id", Value: id}})
	if code != http.StatusOK {
		t.Fatalf("market detail: got %d %v", code, detail)
	}
	raw, _ := json.Marshal(detail)
	assertNoCanaries(t, "hidden market detail", raw)
	if strings.Contains(string(raw), "config_summary") && !strings.Contains(string(raw), "\"config_summary\":null") {
		t.Errorf("hidden strategy must not serve a config summary: %s", raw)
	}

	// Clone: sanitized config, private + hidden.
	code, cloneResp := callP24bHandler(t, s.handleClonePublicStrategy, nil,
		map[string]interface{}{"user_id": "cloner-p32"}, gin.Params{{Key: "id", Value: id}})
	if code != http.StatusOK {
		t.Fatalf("clone: got %d %v", code, cloneResp)
	}
	clone := p32Load(t, s, "cloner-p32", cloneResp["id"].(string))
	assertNoCredentialCanaries(t, "clone of hidden strategy", []byte(clone.Config))
	if clone.IsPublic || clone.ConfigVisible {
		t.Errorf("clone must start private+hidden, got public=%v visible=%v", clone.IsPublic, clone.ConfigVisible)
	}
}

// #32: a name-only PATCH must not change visibility, and a config
// patch carrying a FOREIGN publish_config must not move the flags
// either (only top-level fields do).
func TestP32UpdatePreservesVisibility(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-4", "p32-4@example.com", "pw-p32-123")

	seed := &store.Strategy{
		ID: "strat-p32-vis", UserID: "u-p32-4", Name: "Visible",
		IsPublic: true, ConfigVisible: true,
		Config: mustJSON(t, p32ConfigWithPublish(true, true)),
	}
	if err := s.store.Strategy().Create(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ctx := map[string]interface{}{"user_id": "u-p32-4"}
	params := gin.Params{{Key: "id", Value: "strat-p32-vis"}}

	// Name-only patch.
	code, resp := callP24bHandler(t, s.handleUpdateStrategy,
		map[string]interface{}{"name": "Renamed"}, ctx, params)
	if code != http.StatusOK {
		t.Fatalf("name-only update: got %d %v", code, resp)
	}
	st := p32Load(t, s, "u-p32-4", "strat-p32-vis")
	if st.Name != "Renamed" || !st.IsPublic || !st.ConfigVisible {
		t.Errorf("name-only patch drifted: name=%q public=%v visible=%v", st.Name, st.IsPublic, st.ConfigVisible)
	}

	// Config patch with a foreign publish_config {false,false}.
	code, resp = callP24bHandler(t, s.handleUpdateStrategy,
		map[string]interface{}{"config": p32ConfigWithPublish(false, false)}, ctx, params)
	if code != http.StatusOK {
		t.Fatalf("config patch: got %d %v", code, resp)
	}
	st = p32Load(t, s, "u-p32-4", "strat-p32-vis")
	if !st.IsPublic || !st.ConfigVisible {
		t.Errorf("foreign publish_config in a patch must not unpublish/hide: public=%v visible=%v", st.IsPublic, st.ConfigVisible)
	}
	if pc := p32StoredPublishConfig(t, st); pc == nil || !pc.IsPublic || !pc.ConfigVisible {
		t.Errorf("stored publish_config must be rewritten to the resolved flags, got %+v", pc)
	}

	// Explicit top-level unpublish works.
	code, _ = callP24bHandler(t, s.handleUpdateStrategy,
		map[string]interface{}{"is_public": false}, ctx, params)
	if code != http.StatusOK {
		t.Fatalf("explicit unpublish: got %d", code)
	}
	st = p32Load(t, s, "u-p32-4", "strat-p32-vis")
	if st.IsPublic {
		t.Error("explicit is_public=false must unpublish")
	}
}

func p32ConfigWithPublish(pub, vis bool) map[string]interface{} {
	cfg := p32MinimalConfig()
	cfg["publish_config"] = map[string]interface{}{
		"is_public":      pub,
		"config_visible": vis,
	}
	return cfg
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// #4/#92: the token-overflow check runs BEFORE persisting on both
// update and create; a rejected save leaves the stored row untouched.
func TestP32TokenOverflowRejectedBeforePersist(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-5", "p32-5@example.com", "pw-p32-123")

	giant := strings.Repeat("x", 4_400_000) // >1M estimated tokens: exceeds every known limit
	overflowCfg := map[string]interface{}{
		"strategy_type": "ai_trading",
		"language":      "en",
		"ai_config":     map[string]interface{}{"custom_prompt": giant},
	}

	// Create: rejected, and no row exists afterwards.
	code, resp := p32Create(t, s, "u-p32-5", map[string]interface{}{
		"name": "Too Big", "config": overflowCfg,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("overflow create: got %d %v", code, resp)
	}
	list, err := s.store.Strategy().List("u-p32-5")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("rejected create must not persist a row, found %d", len(list))
	}

	// Update: seed a valid strategy, then try to overwrite it with
	// the overflowing config; the stored config must be byte-identical.
	seed := &store.Strategy{
		ID: "strat-p32-overflow", UserID: "u-p32-5", Name: "Small",
		Config: mustJSON(t, p32MinimalConfig()),
	}
	if err := s.store.Strategy().Create(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	before := p32Load(t, s, "u-p32-5", "strat-p32-overflow").Config
	code, resp = callP24bHandler(t, s.handleUpdateStrategy,
		map[string]interface{}{"config": overflowCfg},
		map[string]interface{}{"user_id": "u-p32-5"},
		gin.Params{{Key: "id", Value: "strat-p32-overflow"}})
	if code != http.StatusBadRequest {
		t.Fatalf("overflow update: got %d %v", code, resp)
	}
	after := p32Load(t, s, "u-p32-5", "strat-p32-overflow").Config
	if after != before {
		t.Error("rejected update must leave the stored config untouched (#4)")
	}
}

// #5: creating without min_risk_reward_ratio defaults it to the
// schema default (3.0) and warns; an explicit 0 is preserved.
func TestP32CreateRRDefaulting(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-p32-6", "p32-6@example.com", "pw-p32-123")

	noRR := p32MinimalConfig()
	delete(noRR["ai_config"].(map[string]interface{})["risk_control"].(map[string]interface{}), "min_risk_reward_ratio")
	code, resp := p32Create(t, s, "u-p32-6", map[string]interface{}{
		"name": "No RR", "config": noRR,
	})
	if code != http.StatusOK {
		t.Fatalf("create: got %d %v", code, resp)
	}
	if _, warned := resp["warnings"]; !warned {
		t.Error("defaulting the RR ratio must surface a warning (#5)")
	}
	st := p32Load(t, s, "u-p32-6", resp["id"].(string))
	if got := rawStoredRR(t, st.Config); got != store.DefaultMinRiskRewardRatio {
		t.Errorf("absent RR must be stored as the default %.1f, got %v", store.DefaultMinRiskRewardRatio, got)
	}

	zeroRR := p32MinimalConfig()
	zeroRR["ai_config"].(map[string]interface{})["risk_control"].(map[string]interface{})["min_risk_reward_ratio"] = 0
	code, resp = p32Create(t, s, "u-p32-6", map[string]interface{}{
		"name": "Zero RR", "config": zeroRR,
	})
	if code != http.StatusOK {
		t.Fatalf("create zero RR: got %d %v", code, resp)
	}
	st = p32Load(t, s, "u-p32-6", resp["id"].(string))
	if got := rawStoredRR(t, st.Config); got != 0 {
		t.Errorf("explicit RR 0 must stay 0 (gate off by user choice), got %v", got)
	}
}

// rawStoredRR reads min_risk_reward_ratio straight from the stored
// JSON (ParseConfig would mask a missing handler-side default by
// applying its own).
func rawStoredRR(t *testing.T, configJSON string) float64 {
	t.Helper()
	var root map[string]interface{}
	if err := json.Unmarshal([]byte(configJSON), &root); err != nil {
		t.Fatalf("unmarshal stored config: %v", err)
	}
	ai, _ := root["ai_config"].(map[string]interface{})
	rc, _ := ai["risk_control"].(map[string]interface{})
	v, ok := rc["min_risk_reward_ratio"].(float64)
	if !ok {
		t.Fatalf("stored config lacks a numeric min_risk_reward_ratio: %s", configJSON)
	}
	return v
}

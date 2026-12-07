package kernel

import (
	"testing"

	"nofx/store"
)

// P42.2: primary-timeframe resolution is shared by fetch, prompt and the
// guard checks. Before the fix the three sites diverged on an empty
// primary_timeframe (fetch: first selected; checks: "3m"; prompt: raw
// empty string), which could fail-close every guarded open for
// API-created strategies.
func TestResolvePrimaryTimeframe(t *testing.T) {
	cases := []struct {
		name string
		cfg  store.KlineConfig
		want string
	}{
		{"primary set wins", store.KlineConfig{PrimaryTimeframe: "15m", SelectedTimeframes: []string{"1h"}}, "15m"},
		{"empty primary falls back to first selected", store.KlineConfig{SelectedTimeframes: []string{"1h", "4h"}}, "1h"},
		{"both empty defaults to 3m", store.KlineConfig{}, "3m"},
		{"blank entries are skipped", store.KlineConfig{PrimaryTimeframe: " ", SelectedTimeframes: []string{"", "5m"}}, "5m"},
	}
	for _, tc := range cases {
		if got := resolvePrimaryTimeframe(tc.cfg); got != tc.want {
			t.Errorf("%s: resolvePrimaryTimeframe = %q, want %q", tc.name, got, tc.want)
		}
	}
}

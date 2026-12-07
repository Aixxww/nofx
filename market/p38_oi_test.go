package market

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// P38: OI change percentages come from the real hourly history —
// the fabricated "Average" (Latest * 0.999) is gone.

func TestP38OIChangesFromHistory(t *testing.T) {
	// Five hourly points ending +10% on the last step.
	c1, c4 := oiChangesFromHistory([]float64{100, 100, 100, 100, 110})
	if c1 == nil || *c1 != 10 {
		t.Fatalf("last-step change: got %v, want 10", c1)
	}
	if c4 == nil || *c4 != 10 {
		t.Fatalf("window change: got %v, want 10", c4)
	}

	// Flat last step, +25% across the full window.
	c1, c4 = oiChangesFromHistory([]float64{80, 90, 95, 100, 100})
	if c1 == nil || *c1 != 0 {
		t.Fatalf("last-step change: got %v, want 0", c1)
	}
	if c4 == nil || *c4 != 25 {
		t.Fatalf("window change: got %v, want 25", c4)
	}

	// Two points support the 1h change only.
	c1, c4 = oiChangesFromHistory([]float64{100, 110})
	if c1 == nil || *c1 != 10 {
		t.Fatalf("two-point 1h change: got %v, want 10", c1)
	}
	if c4 != nil {
		t.Fatalf("two points must not fabricate a 4h change, got %v", *c4)
	}

	// Too few points: everything stays unknown.
	for _, pts := range [][]float64{nil, {}, {100}} {
		c1, c4 = oiChangesFromHistory(pts)
		if c1 != nil || c4 != nil {
			t.Fatalf("points %v: changes must be nil, got %v / %v", pts, c1, c4)
		}
	}

	// A zero base for the window leaves the 4h change unknown while
	// the last step still computes.
	c1, c4 = oiChangesFromHistory([]float64{0, 100, 100, 100, 110})
	if c1 == nil || *c1 != 10 {
		t.Fatalf("last-step change with zero window base: got %v, want 10", c1)
	}
	if c4 != nil {
		t.Fatalf("zero window base must not fabricate a 4h change, got %v", *c4)
	}
}

func TestP38FetchOpenInterestDataPopulatesChanges(t *testing.T) {
	client := &http.Client{Transport: oiRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/fapi/v1/openInterest":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"openInterest":"125"}`)), Header: make(http.Header)}, nil
		case "/futures/data/openInterestHist":
			body := `[{"sumOpenInterest":"100"},{"sumOpenInterest":"100"},{"sumOpenInterest":"100"},{"sumOpenInterest":"100"},{"sumOpenInterest":"125"}]`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})}
	got, err := fetchOpenInterestData(client, "P38OIUSDT")
	if err != nil || got == nil {
		t.Fatalf("fetch failed: %+v, %v", got, err)
	}
	if got.Latest != 125 {
		t.Fatalf("latest: got %v, want 125", got.Latest)
	}
	if got.ChangePct1h == nil || *got.ChangePct1h != 25 {
		t.Fatalf("1h change: got %v, want 25", got.ChangePct1h)
	}
	if got.ChangePct4h == nil || *got.ChangePct4h != 25 {
		t.Fatalf("4h change: got %v, want 25", got.ChangePct4h)
	}
}

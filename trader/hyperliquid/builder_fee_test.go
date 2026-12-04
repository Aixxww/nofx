package hyperliquid

import "testing"

// Cleaned build: orders must carry no builder attribution / builder fee.
func TestDefaultBuilderIsNil(t *testing.T) {
	if defaultBuilder != nil {
		t.Fatalf("defaultBuilder = %+v, want nil (no builder fee charged)", defaultBuilder)
	}
}

package store

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Two custom connections must coexist: saving the second slot must not
// overwrite the first (the old provider-keyed save collapsed them).
func TestAIModelStoreMultipleCustomSlots(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	models := NewAIModelStore(db)
	if err := models.initTables(); err != nil {
		t.Fatalf("init ai_models: %v", err)
	}

	if err := models.UpdateWithProvider("u1", "custom_aaa", "custom", "bypassed", true, "key-a", "https://api.bypassed.sh/v1", "m-a", false); err != nil {
		t.Fatalf("save slot a: %v", err)
	}
	if err := models.UpdateWithProvider("u1", "custom_bbb", "custom", "AMD", true, "key-b", "https://developer.amd.com.cn/radeon/api/v1", "m-b", false); err != nil {
		t.Fatalf("save slot b: %v", err)
	}

	rows, err := models.List("u1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 custom slots, got %d", len(rows))
	}
	byName := map[string]*AIModel{}
	for _, r := range rows {
		byName[r.Name] = r
		if r.Provider != "custom" {
			t.Fatalf("row %s provider = %q, want custom", r.ID, r.Provider)
		}
	}
	if got := byName["bypassed"]; got == nil || got.CustomAPIURL != "https://api.bypassed.sh/v1" || string(got.APIKey) != "key-a" {
		t.Fatalf("slot a corrupted: %+v", got)
	}
	if got := byName["AMD"]; got == nil || got.CustomModelName != "m-b" || string(got.APIKey) != "key-b" {
		t.Fatalf("slot b wrong: %+v", got)
	}

	// Editing slot b by its full id must leave slot a untouched.
	if err := models.UpdateWithProvider("u1", byName["AMD"].ID, "custom", "AMD", true, "key-b2", "https://developer.amd.com.cn/radeon/api/v1", "m-b", false); err != nil {
		t.Fatalf("edit slot b: %v", err)
	}
	rows, _ = models.List("u1")
	for _, r := range rows {
		if r.Name == "bypassed" && string(r.APIKey) != "key-a" {
			t.Fatalf("slot a key changed by slot b edit: %q", string(r.APIKey))
		}
	}
}

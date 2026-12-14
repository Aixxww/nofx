package config

import (
	"testing"

	"github.com/joho/godotenv"
)

func TestMustInitAndDataKeyRejectEnvExamplePlaceholders(t *testing.T) {
	envMap, err := godotenv.Read("../.env.example")
	if err != nil {
		t.Fatalf("read ../.env.example: %v", err)
	}

	// Verify duplicate DB_TYPE=postgres block is commented out so godotenv and
	// Docker Compose both resolve DB_TYPE to sqlite by default.
	if got := envMap["DB_TYPE"]; got != "sqlite" {
		t.Fatalf(".env.example DB_TYPE = %q, want \"sqlite\"", got)
	}

	exampleJWT := envMap["JWT_SECRET"]
	if exampleJWT == "" {
		t.Fatalf("expected JWT_SECRET placeholder in .env.example")
	}

	rejectedSecrets := []struct {
		name  string
		value string
	}{
		{"env_example_41b_placeholder", exampleJWT},
		{"historical_default", insecureDefaultJWTSecret},
		{"your_jwt_secret_substring", "prefix-your-jwt-secret-0123456789abcdef"},
		{"change_this_substring", "0123456789abcdef-change-this-0123456789"},
		{"change_in_production_substring", "0123456789-change-in-production-0123456"},
		{"example_substring_case_insensitive", "0123456789abcdef-EXAMPLE-0123456789abcdef"},
		{"short_secret", "too-short-secret"},
	}

	for _, tc := range rejectedSecrets {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JWT_SECRET", tc.value)
			if err := initConfig(); err == nil {
				t.Fatalf("expected initConfig() to reject %q", tc.value)
			}
			panicked := false
			func() {
				defer func() {
					if r := recover(); r != nil {
						panicked = true
					}
				}()
				MustInit()
			}()
			if !panicked {
				t.Fatalf("expected MustInit() to panic on %q", tc.value)
			}
		})
	}

	// Valid >=32-byte non-placeholder secret must succeed.
	t.Setenv("JWT_SECRET", "9f4b2c7d8e1a3b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a")
	if err := initConfig(); err != nil {
		t.Fatalf("expected valid 48-byte JWT_SECRET to pass, got: %v", err)
	}
	if BuildCommit == "" {
		t.Fatalf("expected non-empty default BuildCommit")
	}
}

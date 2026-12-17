package config

import (
	"testing"
)

func TestFromEnvBuildsPostgresURLFromPGVars(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("PGUSER", "genesix")
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGPORT", "5432")
	t.Setenv("PGDATABASE", "nexa")
	t.Setenv("PGPASSWORD", "p@ss:word/1")
	t.Setenv("PORT", "3000")

	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "postgres://genesix:p%40ss%3Aword%2F1@127.0.0.1:5432/nexa?sslmode=disable"
	if cfg.DatabaseURL != want {
		t.Fatalf("got %q, want %q", cfg.DatabaseURL, want)
	}
}

func TestFromEnvRequiresPGDatabaseWhenNoDatabaseURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("PGUSER", "genesix")
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")

	if _, err := FromEnv(); err == nil {
		t.Fatal("expected error when PGDATABASE is empty")
	}
}

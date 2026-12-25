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

func TestFromEnvParsesICEAndTURNSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u:p@127.0.0.1:5432/nexa?sslmode=disable")
	t.Setenv("STUN_URLS", "stun:stun1.example.com:3478, stun:stun2.example.com:3478")
	t.Setenv("TURN_URLS", "turn:turn.example.com:3478?transport=udp, turns:turn.example.com:5349?transport=tcp")
	t.Setenv("TURN_SHARED_SECRET", "topsecret")
	t.Setenv("TURN_TTL_SECONDS", "999999")
	t.Setenv("TRUST_PROXY", "true")

	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.STUNURLs) != 2 || len(cfg.TURNURLs) != 2 {
		t.Fatalf("unexpected urls: stun=%v turn=%v", cfg.STUNURLs, cfg.TURNURLs)
	}
	if cfg.TURNSharedSecret != "topsecret" || cfg.TURNTTLSeconds != maxTURNTTLSeconds {
		t.Fatalf("unexpected turn settings: secret=%q ttl=%d", cfg.TURNSharedSecret, cfg.TURNTTLSeconds)
	}
	if !cfg.TrustProxy {
		t.Fatal("expected TrustProxy=true")
	}
}

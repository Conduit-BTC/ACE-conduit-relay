package config

import (
	"slices"
	"testing"
)

func TestRelayHTTPBaseURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"wss://relay.conduit.market", "https://relay.conduit.market"},
		{"wss://relay.conduit.market/", "https://relay.conduit.market"},
		{"wss://relay.conduit.market/ws/v1", "https://relay.conduit.market"},
		{"ws://localhost:3334/relay", "http://localhost:3334"},
		{"https://relay.conduit.market:8443/path", "https://relay.conduit.market:8443"},
		{"http://127.0.0.1:3334/", "http://127.0.0.1:3334"},
	}
	for _, tc := range cases {
		if got := RelayHTTPBaseURL(tc.in); got != tc.want {
			t.Errorf("RelayHTTPBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoadEnvOverridesAndNIP42Modes(t *testing.T) {
	t.Setenv("RELAY_BIND_ADDR", "127.0.0.1")
	t.Setenv("RELAY_PORT", "4444")
	t.Setenv("NIP42_AUTH_ENABLED", "true")
	t.Setenv("NIP42_AUTH_MODE", "writes")
	t.Setenv("BRAINSTORM_TRUSTED_SIGNER_PUBKEYS", "AABB, ccdd , ")
	t.Setenv("CONDUIT_APP_API_KEYS", "key-one, key-two")
	t.Setenv("BLOCKED_KEYWORDS", "Foo,BAR")
	t.Setenv("CONTEXTVM_ANNOUNCE_RELAYS", "none")

	cfg := Load()
	if cfg.BindAddress != "127.0.0.1" || cfg.Port != "4444" {
		t.Fatalf("unexpected listen address %s:%s", cfg.BindAddress, cfg.Port)
	}
	if !cfg.NIP42AuthEnabled || cfg.NIP42AuthMode != "writes" {
		t.Fatalf("expected NIP-42 enabled/writes, got enabled=%v mode=%q", cfg.NIP42AuthEnabled, cfg.NIP42AuthMode)
	}
	if !slices.Equal(cfg.BrainstormTrustedSigners, []string{"aabb", "ccdd"}) {
		t.Fatalf("expected lowercased trusted signers, got %v", cfg.BrainstormTrustedSigners)
	}
	if _, ok := cfg.ConduitAppAPIKeys["key-one"]; !ok {
		t.Fatalf("expected key-one in ConduitAppAPIKeys")
	}
	if _, ok := cfg.ConduitAppAPIKeys["key-two"]; !ok {
		t.Fatalf("expected key-two in ConduitAppAPIKeys")
	}
	if !slices.Equal(cfg.BlockedKeywords, []string{"foo", "bar"}) {
		t.Fatalf("expected lowercased blocked keywords, got %v", cfg.BlockedKeywords)
	}
	if cfg.ContextVMAnnounceRelays != nil {
		t.Fatalf("expected nil ContextVMAnnounceRelays for 'none', got %v", cfg.ContextVMAnnounceRelays)
	}

	// Legacy NIP42_GIFTWRAP_MODE=off disables NIP-42 when NIP42_AUTH_MODE is unset
	t.Setenv("NIP42_AUTH_MODE", "")
	t.Setenv("NIP42_GIFTWRAP_MODE", "off")
	legacyCfg := Load()
	if legacyCfg.NIP42AuthEnabled || legacyCfg.NIP42AuthMode != "off" {
		t.Fatalf("expected legacy NIP42_GIFTWRAP_MODE=off to disable NIP-42, got enabled=%v mode=%q", legacyCfg.NIP42AuthEnabled, legacyCfg.NIP42AuthMode)
	}

	// Explicit NIP42_AUTH_ENABLED=false forces mode to "off" even if mode was "all"
	t.Setenv("NIP42_AUTH_ENABLED", "false")
	t.Setenv("NIP42_AUTH_MODE", "all")
	disabledCfg := Load()
	if disabledCfg.NIP42AuthEnabled || disabledCfg.NIP42AuthMode != "off" {
		t.Fatalf("expected NIP42_AUTH_ENABLED=false to force mode=off, got enabled=%v mode=%q", disabledCfg.NIP42AuthEnabled, disabledCfg.NIP42AuthMode)
	}
}

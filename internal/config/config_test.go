package config

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// Every Load needs the relay-check address rule; the tests below that are about
// it set their own.
func TestMain(m *testing.M) {
	os.Setenv("SAFEFETCH_DENIED_ADDRS", "none")
	os.Exit(m.Run())
}

// Relay addresses come from anybody's relay list. Without our own public
// addresses denied, a check could reach us from inside; a missing setting must
// stop the start, not pass quietly.
func TestLoad_CheckLimitsRequired(t *testing.T) {
	t.Setenv("PREFS_RELAY_URL", "wss://relay.example")
	t.Setenv("SAFEFETCH_DENIED_ADDRS", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "SAFEFETCH_DENIED_ADDRS") {
		t.Fatalf("Load() error = %v, want one naming SAFEFETCH_DENIED_ADDRS", err)
	}
}

func TestLoad_CheckLimits(t *testing.T) {
	t.Setenv("PREFS_RELAY_URL", "wss://relay.example")
	t.Setenv("SAFEFETCH_DENIED_ADDRS", "203.0.113.7, 198.51.100.0/24")
	t.Setenv("SAFEFETCH_ALLOWED_HOSTS", "relay.example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !slices.Equal(cfg.CheckLimits.DeniedAddrs, []string{"203.0.113.7", "198.51.100.0/24"}) {
		t.Errorf("DeniedAddrs = %v", cfg.CheckLimits.DeniedAddrs)
	}
	if !slices.Equal(cfg.CheckLimits.AllowedHosts, []string{"relay.example.com"}) {
		t.Errorf("AllowedHosts = %v", cfg.CheckLimits.AllowedHosts)
	}
}

func TestLoad_CheckLimitsUnreadable(t *testing.T) {
	t.Setenv("PREFS_RELAY_URL", "wss://relay.example")
	t.Setenv("SAFEFETCH_DENIED_ADDRS", "not-an-address")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an address rule it cannot read")
	}
}

func TestLoad_Defaults(t *testing.T) {
	// Clear any existing env vars
	envVars := []string{
		"DISCOVERY_PORT", "LOG_LEVEL", "CACHE_URL", "SEED_RELAYS",
		"RELAY_CHECK_INTERVAL", "NIP11_TIMEOUT", "PUBLISH_ENABLED",
	}
	for _, v := range envVars {
		os.Unsetenv(v)
	}
	t.Setenv("PREFS_RELAY_URL", "wss://relay.example")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}

	// Check defaults
	if cfg.Port != 8080 {
		t.Errorf("Port = %d, want 8080", cfg.Port)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("LogLevel = %s, want info", cfg.LogLevel)
	}
	if cfg.CacheURL != "redis://localhost:6379" {
		t.Errorf("CacheURL = %s, want redis://localhost:6379", cfg.CacheURL)
	}
	if cfg.RelayCheckInterval != 300 {
		t.Errorf("RelayCheckInterval = %d, want 300", cfg.RelayCheckInterval)
	}
	if cfg.PublishEnabled != false {
		t.Errorf("PublishEnabled = %v, want false", cfg.PublishEnabled)
	}
	if cfg.NIP65CrawlEnabled != true {
		t.Errorf("NIP65CrawlEnabled = %v, want true", cfg.NIP65CrawlEnabled)
	}
}

func TestLoad_FromEnv(t *testing.T) {
	// Set custom values
	os.Setenv("DISCOVERY_PORT", "9090")
	os.Setenv("LOG_LEVEL", "debug")
	os.Setenv("CACHE_URL", "redis://custom:6380")
	os.Setenv("SEED_RELAYS", "wss://relay1.example,wss://relay2.example")
	os.Setenv("PUBLISH_ENABLED", "true")
	t.Setenv("PREFS_RELAY_URL", "wss://prefs.example")
	t.Setenv("PUBLISH_RELAYS", "wss://pub1.example,wss://pub2.example")
	defer func() {
		os.Unsetenv("DISCOVERY_PORT")
		os.Unsetenv("LOG_LEVEL")
		os.Unsetenv("CACHE_URL")
		os.Unsetenv("SEED_RELAYS")
		os.Unsetenv("PUBLISH_ENABLED")
	}()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}

	if cfg.Port != 9090 {
		t.Errorf("Port = %d, want 9090", cfg.Port)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %s, want debug", cfg.LogLevel)
	}
	if cfg.CacheURL != "redis://custom:6380" {
		t.Errorf("CacheURL = %s, want redis://custom:6380", cfg.CacheURL)
	}
	if len(cfg.SeedRelays) != 2 {
		t.Errorf("len(SeedRelays) = %d, want 2", len(cfg.SeedRelays))
	}
	if cfg.SeedRelays[0] != "wss://relay1.example" {
		t.Errorf("SeedRelays[0] = %s, want wss://relay1.example", cfg.SeedRelays[0])
	}
	if cfg.PublishEnabled != true {
		t.Errorf("PublishEnabled = %v, want true", cfg.PublishEnabled)
	}
}

func TestGetEnvInt_InvalidValue(t *testing.T) {
	os.Setenv("TEST_INT", "notanumber")
	defer os.Unsetenv("TEST_INT")

	result := getEnvInt("TEST_INT", 42)
	if result != 42 {
		t.Errorf("getEnvInt() = %d, want 42 (default)", result)
	}
}

func TestGetEnvBool_Variants(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"1", true},
		{"yes", true},
		{"YES", true},
		{"on", true},
		{"ON", true},
		{"false", false},
		{"FALSE", false},
		{"0", false},
		{"no", false},
		{"off", false},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			os.Setenv("TEST_BOOL", tt.value)
			defer os.Unsetenv("TEST_BOOL")

			result := getEnvBool("TEST_BOOL", !tt.expected)
			if result != tt.expected {
				t.Errorf("getEnvBool(%q) = %v, want %v", tt.value, result, tt.expected)
			}
		})
	}
}

func TestGetEnvBool_InvalidValue(t *testing.T) {
	os.Setenv("TEST_BOOL", "maybe")
	defer os.Unsetenv("TEST_BOOL")

	result := getEnvBool("TEST_BOOL", true)
	if result != true {
		t.Errorf("getEnvBool() = %v, want true (default)", result)
	}
}

func TestGetEnvSlice_Empty(t *testing.T) {
	os.Unsetenv("TEST_SLICE")

	result := getEnvSlice("TEST_SLICE", []string{"default1", "default2"})
	if len(result) != 2 {
		t.Errorf("len(result) = %d, want 2", len(result))
	}
	if result[0] != "default1" {
		t.Errorf("result[0] = %s, want default1", result[0])
	}
}

func TestGetEnvSlice_SingleValue(t *testing.T) {
	os.Setenv("TEST_SLICE", "single")
	defer os.Unsetenv("TEST_SLICE")

	result := getEnvSlice("TEST_SLICE", []string{})
	if len(result) != 1 {
		t.Errorf("len(result) = %d, want 1", len(result))
	}
	if result[0] != "single" {
		t.Errorf("result[0] = %s, want single", result[0])
	}
}

func TestLoad_RequiresPrefsRelayURL(t *testing.T) {
	t.Setenv("PREFS_RELAY_URL", "")
	t.Setenv("PUBLISH_ENABLED", "false")
	t.Setenv("NIP66_PUBLISH_ENABLED", "false")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "PREFS_RELAY_URL") {
		t.Fatalf("Load() error = %v, want one naming PREFS_RELAY_URL", err)
	}
}

func TestLoad_RequiresPublishRelaysWhenPublishing(t *testing.T) {
	for _, flag := range []string{"PUBLISH_ENABLED", "NIP66_PUBLISH_ENABLED"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv("PREFS_RELAY_URL", "wss://prefs.example")
			t.Setenv("PUBLISH_RELAYS", "")
			t.Setenv("PUBLISH_ENABLED", "false")
			t.Setenv("NIP66_PUBLISH_ENABLED", "false")
			t.Setenv(flag, "true")

			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "PUBLISH_RELAYS") {
				t.Fatalf("Load() error = %v, want one naming PUBLISH_RELAYS", err)
			}
		})
	}
}

func TestLoad_PublishRelaysOptionalWhenNotPublishing(t *testing.T) {
	t.Setenv("PREFS_RELAY_URL", "wss://prefs.example")
	t.Setenv("PUBLISH_RELAYS", "")
	t.Setenv("PUBLISH_ENABLED", "false")
	t.Setenv("NIP66_PUBLISH_ENABLED", "false")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if len(cfg.PublishRelays) != 0 {
		t.Errorf("PublishRelays = %v, want empty", cfg.PublishRelays)
	}
}

// relay.nostr.band is dead (2026-10-18: 3 of 3 connects timed out after 8s).
// A dead default seed relay slows every crawler pass, and under discovery !28
// it would keep every user without a contact list from being cached.
func TestDefaultSeedRelaysHaveNoDeadRelay(t *testing.T) {
	t.Setenv("SEED_RELAYS", "")
	os.Unsetenv("SEED_RELAYS") // t.Setenv restores it afterwards
	t.Setenv("PREFS_RELAY_URL", "wss://relay.example")
	t.Setenv("PUBLISH_ENABLED", "false")
	t.Setenv("NIP66_PUBLISH_ENABLED", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SeedRelays) == 0 {
		t.Fatal("expected default seed relays")
	}
	for _, r := range cfg.SeedRelays {
		if r == "wss://relay.nostr.band" {
			t.Fatalf("default SEED_RELAYS still lists the dead %s: %v", r, cfg.SeedRelays)
		}
	}
}

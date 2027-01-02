// Package config handles configuration loading for coldforge-discovery.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"git.aegis-hq.xyz/coldforge/cloistr-common/safefetch"
)

// Config holds all configuration for the discovery service.
type Config struct {
	// Server settings
	Port     int
	LogLevel string

	// Cache settings (Dragonfly/Redis)
	CacheURL string

	// Relay monitoring settings
	SeedRelays         []string // Initial relays to monitor
	RelayCheckInterval int      // Seconds between relay health checks
	NIP11Timeout       int      // Seconds to wait for NIP-11 response

	// PrefsRelayURL is the relay queried for a user's relay preferences
	// (kind:30078 d=cloistr-relays, then kind:10002). A self-hosted instance
	// points this at its own relay; it was hardcoded to ours until 2026-07-29.
	PrefsRelayURL string

	// Inventory settings
	InventoryTTL int // Hours before inventory expires

	// Activity settings
	ActivityTTL int // Minutes before activity expires

	// Publishing settings
	PublishEnabled         bool     // Enable publishing kind 30072 events
	PublishRelays          []string // Relays to publish discovery events to
	PublishInterval        int      // Minutes between publish cycles
	PublishRefreshInterval int      // Minutes between full republishes (0 = every cycle)
	PrivateKey             string   // hex or nsec private key for signing events
	BunkerURL              string   // NIP-46 bunker URL for signing (alternative to PrivateKey)

	// NIP-66 Monitor Publishing settings
	NIP66PublishEnabled  bool // Enable publishing NIP-66 monitor events (kinds 10166, 30166)
	NIP66PublishInterval int  // Seconds between kind 30166 publications (also used in frequency tag)

	// Discovery source settings
	HostedRelayListURL      string   // URL to fetch relay list from (JSON or newline-separated)
	HostedRelayListInterval int      // Minutes between fetches (0 = fetch once on startup)
	NIP65CrawlEnabled       bool     // Enable NIP-65 crawling (kind 10002 user relay lists)
	NIP65CrawlInterval      int      // Minutes between crawl cycles
	NIP66Enabled            bool     // Enable NIP-66 consumption (kind 30166 relay monitors)
	PeerDiscoveryEnabled    bool     // Enable peer discovery (kind 30069 from trusted peers)
	TrustedDiscoveryPeers   []string // Pubkeys of trusted discovery services

	// Admin interface settings
	AdminEnabled  bool   // Enable admin interface
	AdminAPIKey   string // API key for admin auth (if set, takes precedence)
	AdminUsername string // Basic auth username (fallback if no API key)
	AdminPassword string // Basic auth password

	// DNS/Network optimization settings
	TorProxyURL        string // SOCKS5 proxy URL for Tor (e.g., socks5://localhost:9050)
	DNSCacheSuccessTTL int    // Hours to cache successful DNS lookups (default: 1)
	DNSCacheFailureTTL int    // Hours to cache NXDOMAIN results (default: 24)
	DNSCacheTimeoutTTL int    // Minutes to cache timeout results (default: 30)
	StaggeredChecks    bool   // Enable staggered health checks (default: true)
	ChecksPerSecond    int    // Max relay checks per second when staggered (default: 3)

	// CheckLimits are the deployment's own address rules for relay checks, from
	// SAFEFETCH_DENIED_ADDRS (required: our own public addresses, or "none"),
	// SAFEFETCH_ALLOWED_HOSTS and SAFEFETCH_ALLOWED_ADDRS. Relay addresses come
	// from anybody's relay list, so a check may only reach the public internet.
	CheckLimits safefetch.Config
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	cfg := &Config{
		// Server settings
		Port:     getEnvInt("DISCOVERY_PORT", 8080),
		LogLevel: getEnv("LOG_LEVEL", "info"),

		// Cache settings
		CacheURL: getEnv("CACHE_URL", "redis://localhost:6379"),

		// Relay monitoring settings
		SeedRelays:         getEnvSlice("SEED_RELAYS", []string{"wss://relay.damus.io", "wss://nos.lol", "wss://relay.primal.net"}),
		RelayCheckInterval: getEnvInt("RELAY_CHECK_INTERVAL", 300),
		NIP11Timeout:       getEnvInt("NIP11_TIMEOUT", 10),
		PrefsRelayURL:      getEnv("PREFS_RELAY_URL", ""), // required, see validate

		// Inventory/Activity settings
		InventoryTTL: getEnvInt("INVENTORY_TTL", 12),
		ActivityTTL:  getEnvInt("ACTIVITY_TTL", 15),

		// Publishing settings
		PublishEnabled:         getEnvBool("PUBLISH_ENABLED", false),
		PublishRelays:          getEnvSlice("PUBLISH_RELAYS", nil), // required when publishing, see validate
		PublishInterval:        getEnvInt("PUBLISH_INTERVAL", 10),
		PublishRefreshInterval: getEnvInt("PUBLISH_REFRESH_INTERVAL", 60),
		PrivateKey:             getEnv("NOSTR_PRIVATE_KEY", ""),
		BunkerURL:              getEnv("BUNKER_URL", ""),

		// NIP-66 Monitor Publishing settings
		NIP66PublishEnabled:  getEnvBool("NIP66_PUBLISH_ENABLED", false),
		NIP66PublishInterval: getEnvInt("NIP66_PUBLISH_INTERVAL", 3600), // 1 hour default

		// Discovery source settings
		HostedRelayListURL:      getEnv("HOSTED_RELAY_LIST_URL", ""),
		HostedRelayListInterval: getEnvInt("HOSTED_RELAY_LIST_INTERVAL", 60),
		NIP65CrawlEnabled:       getEnvBool("NIP65_CRAWL_ENABLED", true),
		NIP65CrawlInterval:      getEnvInt("NIP65_CRAWL_INTERVAL", 30),
		NIP66Enabled:            getEnvBool("NIP66_ENABLED", true),
		PeerDiscoveryEnabled:    getEnvBool("PEER_DISCOVERY_ENABLED", true),
		TrustedDiscoveryPeers:   getEnvSlice("TRUSTED_DISCOVERY_PEERS", []string{}),

		// Admin interface settings
		AdminEnabled:  getEnvBool("ADMIN_ENABLED", true),
		AdminAPIKey:   getEnv("ADMIN_API_KEY", ""),
		AdminUsername: getEnv("ADMIN_USERNAME", "admin"),
		AdminPassword: getEnv("ADMIN_PASSWORD", ""),

		// DNS/Network optimization settings
		TorProxyURL:        getEnv("TOR_PROXY_URL", ""),
		DNSCacheSuccessTTL: getEnvInt("DNS_CACHE_SUCCESS_TTL", 1),
		DNSCacheFailureTTL: getEnvInt("DNS_CACHE_FAILURE_TTL", 24),
		DNSCacheTimeoutTTL: getEnvInt("DNS_CACHE_TIMEOUT_TTL", 30),
		StaggeredChecks:    getEnvBool("STAGGERED_CHECKS", true),
		ChecksPerSecond:    getEnvInt("CHECKS_PER_SECOND", 3),
	}

	limits, err := safefetch.WithEnv(safefetch.Config{})
	if err != nil {
		return nil, err
	}
	if _, err := safefetch.New(limits); err != nil {
		return nil, err
	}
	cfg.CheckLimits = limits

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// validate rejects missing relay settings. They have no defaults on purpose:
// a default would be the production relay, so a staging or local deployment
// that forgot the variable would silently read from or publish to production.
func (c *Config) validate() error {
	if c.PrefsRelayURL == "" {
		return fmt.Errorf("PREFS_RELAY_URL is not set: it names the relay used to fetch user relay preferences and has no default")
	}
	if (c.PublishEnabled || c.NIP66PublishEnabled) && len(c.PublishRelays) == 0 {
		return fmt.Errorf("PUBLISH_RELAYS is not set: it is required when PUBLISH_ENABLED or NIP66_PUBLISH_ENABLED is true and has no default")
	}
	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if i, err := strconv.Atoi(value); err == nil {
			return i
		}
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		switch strings.ToLower(value) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	}
	return defaultValue
}

func getEnvSlice(key string, defaultValue []string) []string {
	if value := os.Getenv(key); value != "" {
		return strings.Split(value, ",")
	}
	return defaultValue
}

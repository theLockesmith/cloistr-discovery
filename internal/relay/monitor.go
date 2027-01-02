// Package relay handles relay monitoring and health checking.
// Implements Kind 30072 (Relay Directory Entry) from NDP.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-common/safefetch"
	"github.com/oschwald/geoip2-golang"
	"golang.org/x/net/proxy"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/metrics"
)

const (
	// maxConcurrentHealthChecks limits parallel health checks to avoid overwhelming the network.
	maxConcurrentHealthChecks = 10

	// discoveryInputBufferSize is the buffer size for the discovery input channel.
	discoveryInputBufferSize = 1000

	// degradedLatencyThreshold is the latency above which a relay is marked as degraded.
	degradedLatencyThreshold = 5 * time.Second
)

// NIP11Info represents the NIP-11 relay information document.
type NIP11Info struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Pubkey        string `json:"pubkey"`
	Contact       string `json:"contact"`
	SupportedNIPs []int  `json:"supported_nips"`
	Software      string `json:"software"`
	Version       string `json:"version"`
	Limitation    struct {
		AuthRequired     bool `json:"auth_required"`
		PaymentRequired  bool `json:"payment_required"`
		RestrictedWrites bool `json:"restricted_writes"`
	} `json:"limitation"`

	// Extended fields for relay-based segregation (may be absent from most relays)
	ContentPolicy    string   `json:"content_policy,omitempty"`    // anything, sfw, nsfw-allowed, nsfw-only
	Moderation       string   `json:"moderation,omitempty"`        // unmoderated, light, active, strict
	ModerationPolicy string   `json:"moderation_policy,omitempty"` // URL to relay rules
	Community        string   `json:"community,omitempty"`         // community name
	Languages        []string `json:"languages,omitempty"`         // ISO 639-1 codes
}

// Monitor continuously checks relay health and updates the cache.
type Monitor struct {
	cfg    *config.Config
	cache  *cache.Client
	client *http.Client

	// Tor client for .onion addresses
	torClient *http.Client

	// URL filter for pre-check validation
	urlFilter *URLFilter

	// DNS cache for reducing DNS load
	dnsCache *DNSCache

	// GeoIP database for country code lookup
	geoipDB *geoip2.Reader

	mu          sync.RWMutex
	knownRelays map[string]bool
	lastCheck   time.Time

	// Channel for receiving discovered relays from discovery sources
	discoveryInput chan string
}

// NewMonitor creates a new relay monitor.
func NewMonitor(cfg *config.Config, cacheClient *cache.Client) *Monitor {
	torEnabled := cfg.TorProxyURL != ""

	// Initialize DNS cache with configurable TTLs
	dnsCacheCfg := DNSCacheConfig{
		SuccessTTL:   time.Duration(cfg.DNSCacheSuccessTTL) * time.Hour,
		NXDomainTTL:  time.Duration(cfg.DNSCacheFailureTTL) * time.Hour,
		TimeoutTTL:   time.Duration(cfg.DNSCacheTimeoutTTL) * time.Minute,
		ErrorTTL:     15 * time.Minute,
		MaxBackoffMs: 300000, // 5 minutes max backoff
	}

	m := &Monitor{
		cfg:            cfg,
		cache:          cacheClient,
		knownRelays:    make(map[string]bool),
		discoveryInput: make(chan string, discoveryInputBufferSize),
		urlFilter:      NewURLFilter(torEnabled),
		dnsCache:       NewDNSCache(dnsCacheCfg),
		client:         checkClient(cfg),
	}

	// Setup Tor client if configured
	if torEnabled {
		torClient, err := createTorClient(cfg.TorProxyURL, time.Duration(cfg.NIP11Timeout)*time.Second)
		if err != nil {
			slog.Error("failed to create Tor client", "error", err)
		} else {
			m.torClient = torClient
			slog.Info("Tor proxy enabled for .onion relays", "proxy", cfg.TorProxyURL)
		}
	}

	// Load GeoIP database for country code lookup
	geoipDB, err := geoip2.Open("data/GeoLite2-Country.mmdb")
	if err != nil {
		slog.Warn("failed to load GeoIP database, country codes will not be populated", "error", err)
	} else {
		m.geoipDB = geoipDB
		slog.Info("GeoIP database loaded for country code lookups")
	}

	return m
}

// NIP-11 answers larger than this are not read.
const maxNIP11Bytes = 1 << 20

// checkClient is the HTTP client for relay checks. A relay address comes from
// anybody's relay list, so the check reaches public addresses only (judged on
// the address really opened, after DNS and on every redirect), plus the
// deployment's own exceptions in cfg.CheckLimits. Relays run on any port and
// some on plain ws://, so those two rules are lifted.
func checkClient(cfg *config.Config) *http.Client {
	limits := cfg.CheckLimits
	limits.AnyPort = true
	limits.AllowHTTP = true
	limits.Timeout = time.Duration(cfg.NIP11Timeout) * time.Second
	limits.MaxBytes = maxNIP11Bytes
	limits.MaxRedirects = 3
	fetch, err := safefetch.New(limits)
	if err != nil {
		// config.Load has read these rules already; a Config built by hand
		// with unreadable ones gets the strictest rules, not none.
		slog.Error("relay-check limits unreadable, using the strictest", "error", err)
		fetch, _ = safefetch.New(safefetch.Config{AnyPort: true, AllowHTTP: true, Timeout: limits.Timeout, MaxBytes: maxNIP11Bytes})
	}
	return fetch.HTTPClient()
}

// refuseIfNotAllowed takes an address out of the directory when its check was
// refused by the limits: it leads inside, or was sent there. Such an address is
// not offline, it is not a relay we may check.
func (m *Monitor) refuseIfNotAllowed(ctx context.Context, url string, err error) bool {
	if !errors.Is(err, safefetch.ErrNotAllowed) {
		return false
	}
	metrics.NIP11FetchErrorsTotal.WithLabelValues("not_allowed").Inc()
	if rerr := m.cache.RefuseRelay(ctx, url); rerr != nil {
		slog.Error("failed to refuse relay address", "url", url, "error", rerr)
	}
	m.RemoveRelay(url)
	slog.Info("refused relay address outside the limits", "url", url)
	return true
}

// checkAndStore checks one relay of a round and stores the result. It returns
// nil when the address was refused and is out of the directory.
func (m *Monitor) checkAndStore(ctx context.Context, url string, useTor bool) *cache.RelayEntry {
	entry, err := m.checkRelayWithDNSCache(ctx, url, useTor)
	if m.refuseIfNotAllowed(ctx, url, err) {
		return nil
	}

	// Record health check and calculate uptime
	m.recordHealthCheckAndCalculateUptime(ctx, entry)
	m.touchLastCheck()

	if m.refuseIfMadeUp(ctx, entry) {
		return nil
	}

	if err := m.cache.SetRelayEntry(ctx, entry, cache.RelayEntryTTL); err != nil {
		if !errors.Is(err, cache.ErrPathVariantCapReached) {
			slog.Error("failed to cache relay entry", "url", url, "error", err)
		}
	}
	return entry
}

// createTorClient creates an HTTP client that routes through a Tor SOCKS5 proxy.
func createTorClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid Tor proxy URL: %w", err)
	}

	var auth *proxy.Auth
	if parsed.User != nil {
		password, _ := parsed.User.Password()
		auth = &proxy.Auth{
			User:     parsed.User.Username(),
			Password: password,
		}
	}

	dialer, err := proxy.SOCKS5("tcp", parsed.Host, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("failed to create SOCKS5 dialer: %w", err)
	}

	transport := &http.Transport{
		Dial: dialer.Dial,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}

// Close closes the GeoIP database and releases resources.
func (m *Monitor) Close() error {
	if m.geoipDB != nil {
		return m.geoipDB.Close()
	}
	return nil
}

// DiscoveryChannel returns the channel for discovery sources to send relay URLs.
func (m *Monitor) DiscoveryChannel() chan<- string {
	return m.discoveryInput
}

// Start begins the relay monitoring loop.
func (m *Monitor) Start(ctx context.Context) {
	// Seed initial relays
	for _, relay := range m.cfg.SeedRelays {
		m.AddRelay(relay)
	}

	// Add whitelisted relays
	whitelist, err := m.cache.GetWhitelist(ctx)
	if err == nil {
		for _, relay := range whitelist {
			m.AddRelay(relay)
		}
	}

	// Load previously discovered relays from cache so they survive restarts
	seen, err := m.cache.GetSeenRelays(ctx)
	if err == nil && len(seen) > 0 {
		for _, relay := range seen {
			m.AddRelay(relay)
		}
		slog.Info("loaded previously discovered relays", "count", len(seen))
	}

	ticker := time.NewTicker(time.Duration(m.cfg.RelayCheckInterval) * time.Second)
	defer ticker.Stop()

	// Run initial check
	m.checkAllRelays(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("relay monitor stopping")
			return
		case <-ticker.C:
			m.checkAllRelays(ctx)
		case url := <-m.discoveryInput:
			m.handleDiscoveredRelay(ctx, url)
		}
	}
}

// handleDiscoveredRelay processes a relay URL from discovery sources.
func (m *Monitor) handleDiscoveredRelay(ctx context.Context, url string) {
	url = normalizeURL(url)
	if url == "" {
		return
	}

	// Check if blacklisted
	isBlacklisted, err := m.cache.IsBlacklisted(ctx, url)
	if err != nil {
		slog.Error("failed to check blacklist", "url", url, "error", err)
		return
	}
	if isBlacklisted {
		slog.Debug("relay is blacklisted, not adding", "url", url)
		return
	}

	// Check if already known
	m.mu.RLock()
	known := m.knownRelays[url]
	m.mu.RUnlock()

	if known {
		return
	}

	// Add to monitoring
	m.AddRelay(url)
	slog.Debug("added discovered relay to monitoring", "url", url)

	// Optionally do an immediate health check
	go func() {
		entry, err := m.checkRelay(ctx, url)
		if m.refuseIfNotAllowed(ctx, url, err) {
			return
		}
		if err != nil {
			slog.Debug("initial check for discovered relay failed", "url", url, "error", err)
			entry = &cache.RelayEntry{
				URL:         url,
				Health:      "offline",
				LastChecked: time.Now(),
			}
		}

		if m.refuseIfMadeUp(ctx, entry) {
			return
		}

		// Record health check and calculate uptime
		m.recordHealthCheckAndCalculateUptime(ctx, entry)

		if err := m.cache.SetRelayEntry(ctx, entry, cache.RelayEntryTTL); err != nil {
			if !errors.Is(err, cache.ErrPathVariantCapReached) {
				slog.Error("failed to cache relay entry", "url", url, "error", err)
			}
		}
	}()
}

// AddRelay adds a relay to the monitoring list.
func (m *Monitor) AddRelay(url string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.knownRelays[normalizeURL(url)] = true
}

// RemoveRelay removes a relay from the monitoring list.
func (m *Monitor) RemoveRelay(url string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.knownRelays, normalizeURL(url))
}

// GetRelays returns all known relay URLs.
func (m *Monitor) GetRelays() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	relays := make([]string, 0, len(m.knownRelays))
	for url := range m.knownRelays {
		relays = append(relays, url)
	}
	return relays
}

// RelayCount returns the number of known relays.
func (m *Monitor) RelayCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.knownRelays)
}

// LastCheck returns the time of the last health check cycle.
func (m *Monitor) LastCheck() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastCheck
}

// touchLastCheck records progress within an in-flight sweep so the health
// endpoint sees a live heartbeat instead of only advancing once per full
// checkAllRelays cycle (which can take well beyond the liveness grace period
// when the monitored relay count is large).
func (m *Monitor) touchLastCheck() {
	m.mu.Lock()
	m.lastCheck = time.Now()
	m.mu.Unlock()
}

// networkStats holds aggregate statistics for the relay network
type networkStats struct {
	online   int64
	degraded int64
	offline  int64

	// Aggregate counts
	nipCounts           map[int]int
	countryCounts       map[string]int
	contentPolicyCounts map[string]int
	moderationCounts    map[string]int
	softwareCounts      map[string]int
	paymentRequired     int
	paymentFree         int
	authRequired        int
	authOpen            int

	// Latencies for online relays
	latencies []int
}

func newNetworkStats() *networkStats {
	return &networkStats{
		nipCounts:           make(map[int]int),
		countryCounts:       make(map[string]int),
		contentPolicyCounts: make(map[string]int),
		moderationCounts:    make(map[string]int),
		softwareCounts:      make(map[string]int),
		latencies:           make([]int, 0),
	}
}

func (m *Monitor) checkAllRelays(ctx context.Context) {
	start := time.Now()
	m.touchLastCheck()
	relays := m.GetRelays()
	slog.Info("checking relays", "count", len(relays))

	// Cleanup expired DNS cache entries periodically
	m.dnsCache.Cleanup(ctx)

	// Update monitored relays gauge
	metrics.RelaysMonitored.Set(float64(len(relays)))

	// Filter relays and separate by check type
	var validRelays []string
	var torRelays []string
	skippedFilter := 0
	skippedDNS := 0

	for _, relayURL := range relays {
		// Apply URL filter
		filterResult := m.urlFilter.Filter(relayURL)
		if !filterResult.Valid {
			slog.Debug("relay filtered out", "url", relayURL, "reason", filterResult.Reason)
			skippedFilter++
			continue
		}

		// Check DNS cache for the hostname
		hostname := extractHostname(relayURL)
		if skip, resultType, reason := m.dnsCache.ShouldSkip(hostname); skip {
			slog.Debug("relay skipped (DNS cache)", "url", relayURL, "type", resultType, "reason", reason)
			skippedDNS++
			continue
		}

		if filterResult.RequiresTor {
			torRelays = append(torRelays, relayURL)
		} else {
			validRelays = append(validRelays, relayURL)
		}
	}

	slog.Info("relay filtering complete",
		"total", len(relays),
		"valid", len(validRelays),
		"tor", len(torRelays),
		"filtered", skippedFilter,
		"dns_cached", skippedDNS,
	)

	stats := newNetworkStats()
	var mu sync.Mutex

	// Calculate stagger delay
	var staggerDelay time.Duration
	if m.cfg.StaggeredChecks && m.cfg.ChecksPerSecond > 0 {
		staggerDelay = time.Second / time.Duration(m.cfg.ChecksPerSecond)
	}

	var wg sync.WaitGroup
	semaphore := make(chan struct{}, maxConcurrentHealthChecks)

	// Process regular relays
	for i, relayURL := range validRelays {
		// Apply stagger delay
		if staggerDelay > 0 && i > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(staggerDelay):
			}
		}

		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			entry := m.checkAndStore(ctx, url, false)
			if entry == nil {
				return
			}

			// Collect stats under lock
			mu.Lock()
			m.collectEntryStats(stats, entry)
			mu.Unlock()
		}(relayURL)
	}

	// Process Tor relays (if Tor client available)
	if m.torClient != nil {
		for i, relayURL := range torRelays {
			// Apply stagger delay
			if staggerDelay > 0 && i > 0 {
				select {
				case <-ctx.Done():
					break
				case <-time.After(staggerDelay):
				}
			}

			wg.Add(1)
			go func(url string) {
				defer wg.Done()
				semaphore <- struct{}{}
				defer func() { <-semaphore }()

				entry := m.checkAndStore(ctx, url, true)
				if entry == nil {
					return
				}

				// Collect stats under lock
				mu.Lock()
				m.collectEntryStats(stats, entry)
				mu.Unlock()
			}(relayURL)
		}
	}

	wg.Wait()

	// Update all metrics
	m.updateNetworkMetrics(stats)

	// Record cycle duration
	metrics.HealthCheckCycleDurationSeconds.Observe(time.Since(start).Seconds())

	// Update stats in cache
	m.cache.SetStat(ctx, "relays:total", int64(len(relays)))
	m.cache.SetStat(ctx, "relays:online", stats.online)
	m.cache.SetStat(ctx, "relays:degraded", stats.degraded)
	m.cache.SetStat(ctx, "relays:offline", stats.offline)

	// Update last check time
	m.touchLastCheck()

	slog.Info("relay check complete",
		"total", len(relays),
		"online", stats.online,
		"degraded", stats.degraded,
		"offline", stats.offline,
	)
}

// collectEntryStats aggregates stats from a single relay entry (called under lock)
func (m *Monitor) collectEntryStats(stats *networkStats, entry *cache.RelayEntry) {
	// Health status
	switch entry.Health {
	case "online":
		stats.online++
		metrics.HealthChecksTotal.WithLabelValues("online").Inc()
	case "degraded":
		stats.degraded++
		metrics.HealthChecksTotal.WithLabelValues("degraded").Inc()
	default:
		stats.offline++
		metrics.HealthChecksTotal.WithLabelValues("offline").Inc()
	}

	// Only collect detailed stats for online/degraded relays
	if entry.Health == "offline" {
		return
	}

	// NIP support
	for _, nip := range entry.SupportedNIPs {
		stats.nipCounts[nip]++
	}

	// Country
	if entry.CountryCode != "" {
		stats.countryCounts[entry.CountryCode]++
	}

	// Content policy
	if entry.ContentPolicy != "" {
		stats.contentPolicyCounts[entry.ContentPolicy]++
	}

	// Moderation level
	if entry.Moderation != "" {
		stats.moderationCounts[entry.Moderation]++
	}

	// Software
	if entry.Software != "" {
		stats.softwareCounts[entry.Software]++
	}

	// Payment
	if entry.PaymentRequired {
		stats.paymentRequired++
	} else {
		stats.paymentFree++
	}

	// Auth
	if entry.AuthRequired {
		stats.authRequired++
	} else {
		stats.authOpen++
	}

	// Latency (only for responding relays)
	if entry.LatencyMs > 0 {
		stats.latencies = append(stats.latencies, entry.LatencyMs)
	}
}

// updateNetworkMetrics updates all Prometheus metrics from collected stats
func (m *Monitor) updateNetworkMetrics(stats *networkStats) {
	// Health metrics
	metrics.RelaysByHealth.WithLabelValues("online").Set(float64(stats.online))
	metrics.RelaysByHealth.WithLabelValues("degraded").Set(float64(stats.degraded))
	metrics.RelaysByHealth.WithLabelValues("offline").Set(float64(stats.offline))

	// NIP support - reset and set new values
	metrics.RelaysByNIP.Reset()
	for nip, count := range stats.nipCounts {
		metrics.RelaysByNIP.WithLabelValues(strconv.Itoa(nip)).Set(float64(count))
	}

	// Country distribution
	metrics.RelaysByCountry.Reset()
	for country, count := range stats.countryCounts {
		metrics.RelaysByCountry.WithLabelValues(country).Set(float64(count))
	}

	// Content policy distribution
	metrics.RelaysByContentPolicy.Reset()
	for policy, count := range stats.contentPolicyCounts {
		metrics.RelaysByContentPolicy.WithLabelValues(policy).Set(float64(count))
	}

	// Moderation level distribution
	metrics.RelaysByModeration.Reset()
	for level, count := range stats.moderationCounts {
		metrics.RelaysByModeration.WithLabelValues(level).Set(float64(count))
	}

	// Software distribution
	metrics.RelaysBySoftware.Reset()
	for software, count := range stats.softwareCounts {
		metrics.RelaysBySoftware.WithLabelValues(software).Set(float64(count))
	}

	// Payment requirement
	metrics.RelaysByPayment.WithLabelValues("true").Set(float64(stats.paymentRequired))
	metrics.RelaysByPayment.WithLabelValues("false").Set(float64(stats.paymentFree))

	// Auth requirement
	metrics.RelaysByAuth.WithLabelValues("true").Set(float64(stats.authRequired))
	metrics.RelaysByAuth.WithLabelValues("false").Set(float64(stats.authOpen))

	// Latency distribution
	for _, latency := range stats.latencies {
		metrics.RelayLatencyMilliseconds.Observe(float64(latency))
		metrics.RelayLatencySummary.Observe(float64(latency))
	}
}

// extractHostname extracts the hostname from a relay URL.
func extractHostname(relayURL string) string {
	parsed, err := url.Parse(relayURL)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// checkRelayWithDNSCache wraps checkRelay with DNS caching logic.
func (m *Monitor) checkRelayWithDNSCache(ctx context.Context, relayURL string, useTor bool) (*cache.RelayEntry, error) {
	hostname := extractHostname(relayURL)

	entry, err := m.checkRelayInternal(ctx, relayURL, useTor)
	if errors.Is(err, safefetch.ErrNotAllowed) {
		return nil, err // the caller refuses the address
	}
	if err != nil {
		// Categorize error and cache appropriately
		errStr := err.Error()
		if strings.Contains(errStr, "no such host") {
			m.dnsCache.SetNXDomain(hostname, errStr)
			slog.Debug("cached NXDOMAIN", "hostname", hostname)
		} else if strings.Contains(errStr, "timeout") || strings.Contains(errStr, "deadline") {
			m.dnsCache.SetTimeout(hostname, errStr)
			slog.Debug("cached timeout", "hostname", hostname)
		} else if strings.Contains(errStr, "connection refused") ||
			strings.Contains(errStr, "network is unreachable") {
			m.dnsCache.SetError(hostname, errStr)
			slog.Debug("cached error", "hostname", hostname)
		}

		slog.Warn("relay check failed", "url", relayURL, "error", err)
		// Return offline entry
		return &cache.RelayEntry{
			URL:         relayURL,
			Health:      "offline",
			LastChecked: time.Now(),
		}, err
	}

	// Success - cache the DNS success
	m.dnsCache.SetSuccess(hostname)
	return entry, nil
}

// checkRelayInternal performs the actual relay check with optional Tor routing.
func (m *Monitor) checkRelayInternal(ctx context.Context, relayURL string, useTor bool) (*cache.RelayEntry, error) {
	client := m.client
	if useTor && m.torClient != nil {
		client = m.torClient
	}
	return m.checkRelayWithClient(ctx, relayURL, client)
}

// checkRelayWithClient performs a relay health check using the specified HTTP client.
func (m *Monitor) checkRelayWithClient(ctx context.Context, relayURL string, client *http.Client) (*cache.RelayEntry, error) {
	// Convert wss:// to https:// for NIP-11
	httpURL := wsToHTTP(relayURL)

	start := time.Now()
	defer func() {
		metrics.HealthCheckDurationSeconds.Observe(time.Since(start).Seconds())
	}()

	req, err := http.NewRequestWithContext(ctx, "GET", httpURL, nil)
	if err != nil {
		metrics.NIP11FetchErrorsTotal.WithLabelValues("request_create").Inc()
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "application/nostr+json")

	resp, err := client.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "deadline") {
			metrics.NIP11FetchErrorsTotal.WithLabelValues("timeout").Inc()
		} else {
			metrics.NIP11FetchErrorsTotal.WithLabelValues("connection").Inc()
		}
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	latency := time.Since(start)

	if resp.StatusCode != http.StatusOK {
		metrics.NIP11FetchErrorsTotal.WithLabelValues("http_error").Inc()
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body) // at most maxNIP11Bytes, or an error
	if err != nil {
		metrics.NIP11FetchErrorsTotal.WithLabelValues("read_body").Inc()
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var info NIP11Info
	if err := json.Unmarshal(body, &info); err != nil {
		metrics.NIP11FetchErrorsTotal.WithLabelValues("parse").Inc()
		return nil, fmt.Errorf("failed to parse NIP-11: %w", err)
	}

	// Determine health based on latency
	health := "online"
	if latency > degradedLatencyThreshold {
		health = "degraded"
	}

	entry := &cache.RelayEntry{
		URL:              relayURL,
		Name:             info.Name,
		Description:      info.Description,
		Pubkey:           info.Pubkey,
		SupportedNIPs:    info.SupportedNIPs,
		Software:         info.Software,
		Version:          info.Version,
		Health:           health,
		LatencyMs:        int(latency.Milliseconds()),
		LastChecked:      time.Now(),
		PaymentRequired:  info.Limitation.PaymentRequired,
		AuthRequired:     info.Limitation.AuthRequired,
		RestrictedWrites: info.Limitation.RestrictedWrites,
		ContentPolicy:    info.ContentPolicy,
		Moderation:       info.Moderation,
		ModerationPolicy: info.ModerationPolicy,
		Community:        info.Community,
		Languages:        info.Languages,
	}

	// Add country code via GeoIP lookup
	if m.geoipDB != nil {
		// Extract hostname from URL
		parsed, err := url.Parse(relayURL)
		if err == nil && parsed.Host != "" {
			hostname := parsed.Hostname()
			// Perform DNS lookup to get IP
			if ips, err := net.LookupHost(hostname); err == nil && len(ips) > 0 {
				// Use first IP address
				if ip := net.ParseIP(ips[0]); ip != nil {
					if record, err := m.geoipDB.Country(ip); err == nil && record.Country.IsoCode != "" {
						entry.CountryCode = record.Country.IsoCode
					}
				}
			}
		}
	}

	return entry, nil
}

// recordHealthCheckAndCalculateUptime records the health check result and calculates uptime.
// This should be called after checking a relay and before caching the entry.
func (m *Monitor) recordHealthCheckAndCalculateUptime(ctx context.Context, entry *cache.RelayEntry) {
	if entry == nil {
		return
	}

	// Record health check (online and degraded count as success, offline is failure)
	success := entry.Health == "online" || entry.Health == "degraded"
	if err := m.cache.RecordHealthCheck(ctx, entry.URL, success, entry.LastChecked); err != nil {
		slog.Warn("failed to record health check", "url", entry.URL, "error", err)
	}

	// Calculate uptime from last 24 hours of checks
	uptime, err := m.cache.GetUptimePercent(ctx, entry.URL, 24*time.Hour)
	if err != nil {
		slog.Warn("failed to get uptime percent", "url", entry.URL, "error", err)
	} else if uptime != nil {
		entry.UptimePercent = uptime
	}
}

// checkRelay is the legacy check method (kept for compatibility).
// It delegates to the new checkRelayWithClient method.
func (m *Monitor) checkRelay(ctx context.Context, relayURL string) (*cache.RelayEntry, error) {
	return m.checkRelayWithClient(ctx, relayURL, m.client)
}

// normalizeURL ensures consistent URL format.
func normalizeURL(url string) string {
	url = strings.TrimSpace(url)
	url = strings.TrimSuffix(url, "/")
	return url
}

// wsToHTTP converts a WebSocket URL to HTTP for NIP-11 requests.
func wsToHTTP(url string) string {
	if strings.HasPrefix(url, "wss://") {
		return "https://" + strings.TrimPrefix(url, "wss://")
	}
	if strings.HasPrefix(url, "ws://") {
		return "http://" + strings.TrimPrefix(url, "ws://")
	}
	return url
}

// refuseIfMadeUp refuses a path address that is the host's plain relay under
// a made-up name: it answered, and its NIP-11 (name, description, pubkey,
// software) is the plain address's. Live 2026-12-31 generated relay lists
// named such paths (wss://relay.cloistr.xyz/yonder); servers that answer on
// any path passed the health check, and we listed and republished them.
// The plain address is queued whenever a path address is discovered; until
// it has been checked, nothing is refused.
func (m *Monitor) refuseIfMadeUp(ctx context.Context, entry *cache.RelayEntry) bool {
	if entry == nil || entry.Health == "offline" || (entry.Name == "" && entry.Description == "") {
		return false
	}
	plainURL := cache.PlainAddress(entry.URL)
	if plainURL == "" {
		return false
	}
	plain, err := m.cache.GetRelayEntry(ctx, plainURL)
	if err != nil || plain == nil {
		return false
	}
	same := func(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }
	if !same(entry.Name, plain.Name) || !same(entry.Description, plain.Description) ||
		entry.Pubkey != plain.Pubkey || entry.Software != plain.Software {
		return false
	}
	if err := m.cache.RefuseRelay(ctx, entry.URL); err != nil {
		slog.Error("failed to refuse made-up relay address", "url", entry.URL, "error", err)
		return false
	}
	m.RemoveRelay(entry.URL)
	slog.Info("refused made-up relay address", "url", entry.URL, "plain", plainURL)
	return true
}

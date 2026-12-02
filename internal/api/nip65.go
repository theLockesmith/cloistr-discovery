// Package api provides HTTP handlers for the discovery service.
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/metrics"
)

const (
	// nip65FetchTimeout is the maximum time to wait for NIP-65 event fetch.
	nip65FetchTimeout = 10 * time.Second

	// nip65MaxRelaysToQuery is the number of seed relays to query in parallel.
	nip65MaxRelaysToQuery = 3
)

// ErrNoEventsFound indicates no NIP-65 events were found for the pubkey.
var ErrNoEventsFound = errors.New("no NIP-65 events found")

// UserRelayResponse is the response for user relay list queries.
type UserRelayResponse struct {
	Pubkey      string           `json:"pubkey"`
	Relays      []UserRelayEntry `json:"relays"`
	Total       int              `json:"total"`
	FetchedAt   time.Time        `json:"fetched_at"`
	CacheHit    bool             `json:"cache_hit"`
	FetchErrors []string         `json:"fetch_errors,omitempty"`
}

// UserRelayEntry represents a single relay from the user's NIP-65 list.
type UserRelayEntry struct {
	URL       string           `json:"url"`
	Read      bool             `json:"read"`
	Write     bool             `json:"write"`
	Monitored bool             `json:"monitored"`
	Health    *RelayHealthInfo `json:"health,omitempty"`
}

// RelayHealthInfo contains health information from our relay monitoring.
type RelayHealthInfo struct {
	Status        string    `json:"status"`
	LatencyMs     int       `json:"latency_ms"`
	LastChecked   time.Time `json:"last_checked"`
	SupportedNIPs []int     `json:"supported_nips,omitempty"`
	Name          string    `json:"name,omitempty"`
}

// UserRelaysHandler handles GET /api/v1/users/{pubkey}/relays
// Fetches a user's NIP-65 relay list and enriches with monitored relay health data.
func (s *Server) UserRelaysHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() {
		metrics.NIP65UserLookupDurationSeconds.Observe(time.Since(start).Seconds())
	}()

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse pubkey from path: /api/v1/users/{pubkey}/relays
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/users/")
	path = strings.TrimSuffix(path, "/relays")
	pubkey := path

	// Validate pubkey
	if err := validatePubkey(pubkey); err != nil {
		metrics.NIP65UserLookupErrors.WithLabelValues("invalid_pubkey").Inc()
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Hex is case-insensitive; one user must be one cache key and one
	// in-flight fetch.
	pubkey = strings.ToLower(pubkey)

	ctx := r.Context()

	// Check cache first
	cached, err := s.cache.GetUserNIP65(ctx, pubkey)
	if err != nil {
		slog.Error("failed to get cached NIP-65 data", "pubkey", pubkey, "error", err)
	}

	var entries []UserRelayEntry
	var fetchedAt time.Time
	var cacheHit bool
	var fetchErrors []string

	if cached != nil {
		// Cache hit
		cacheHit = true
		fetchedAt = cached.FetchedAt
		entries = make([]UserRelayEntry, len(cached.Relays))
		for i, r := range cached.Relays {
			entries[i] = UserRelayEntry{
				URL:   r.URL,
				Read:  r.Read,
				Write: r.Write,
			}
		}
		metrics.NIP65UserLookupTotal.WithLabelValues("true").Inc()
	} else {
		// Cache miss. The crawler only stores recently published lists, so
		// fetch from the popular relays, guarded (see fetchOnMiss).
		metrics.NIP65UserLookupTotal.WithLabelValues("false").Inc()
		if absent, _ := s.cache.IsUserNIP65Absent(ctx, pubkey); absent {
			metrics.NIP65UserLookupErrors.WithLabelValues("not_found").Inc()
			http.Error(w, "no relay list found for pubkey", http.StatusNotFound)
			return
		}
		res, err := s.fetchOnMiss(ctx, pubkey)
		switch {
		case errors.Is(err, errMissFetchBusy):
			metrics.NIP65UserLookupErrors.WithLabelValues("miss_busy").Inc()
			w.Header().Set("Retry-After", "5")
			http.Error(w, "busy fetching relay lists, retry shortly", http.StatusServiceUnavailable)
			return
		case errors.Is(err, errMissFetchRateLimited):
			metrics.NIP65UserLookupErrors.WithLabelValues("miss_rate_limited").Inc()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many relay list lookups, retry shortly", http.StatusServiceUnavailable)
			return
		case err != nil:
			// The caller gave up; nobody reads this.
			http.Error(w, "request cancelled", http.StatusServiceUnavailable)
			return
		case res.event != nil:
			fetchedAt = time.Now()
			entries = parseNIP65Tags(res.event.Tags)
			fetchErrors = res.failed
		case len(res.failed) > 0:
			// A relay that did not answer may hold the list.
			metrics.NIP65UserLookupErrors.WithLabelValues("miss_unanswered").Inc()
			w.Header().Set("Retry-After", "30")
			http.Error(w, "relays did not answer; relay list unknown", http.StatusServiceUnavailable)
			return
		default:
			metrics.NIP65UserLookupErrors.WithLabelValues("not_found").Inc()
			http.Error(w, "no relay list found for pubkey", http.StatusNotFound)
			return
		}
	}

	// Enrich with health data from monitored relays
	entries = s.enrichWithHealth(ctx, entries)

	resp := UserRelayResponse{
		Pubkey:      pubkey,
		Relays:      entries,
		Total:       len(entries),
		FetchedAt:   fetchedAt,
		CacheHit:    cacheHit,
		FetchErrors: fetchErrors,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}

// validatePubkey validates a Nostr public key (64 hex characters).
func validatePubkey(pubkey string) error {
	if pubkey == "" {
		return fmt.Errorf("pubkey is required")
	}
	if len(pubkey) != 64 {
		return fmt.Errorf("pubkey must be 64 hex characters")
	}
	if _, err := hex.DecodeString(pubkey); err != nil {
		return fmt.Errorf("pubkey must be valid hex")
	}
	return nil
}

// fetchUserNIP65 fetches Kind 10002 events for a pubkey from seed relays.
// Returns relay entries with read/write markers and a list of relay URLs that failed.
func (s *Server) fetchUserNIP65(ctx context.Context, pubkey string) ([]UserRelayEntry, []string, error) {
	event, failed, err := s.fetchUserNIP65Event(ctx, pubkey)
	if err != nil {
		return nil, failed, err
	}
	return parseNIP65Tags(event.Tags), failed, nil
}

// fetchUserNIP65Event asks the popular relays for the user's kind 10002 and
// returns the newest one found, plus the relays that did not answer.
func (s *Server) fetchUserNIP65Event(ctx context.Context, pubkey string) (*nostr.Event, []string, error) {
	relaysToQuery := s.nip65QueryRelays()

	// Create timeout context
	fetchCtx, cancel := context.WithTimeout(ctx, nip65FetchTimeout)
	defer cancel()

	// Fetch in parallel
	var wg sync.WaitGroup
	results := make(chan *nostr.Event, len(relaysToQuery))
	errorsCh := make(chan string, len(relaysToQuery))

	for _, relayURL := range relaysToQuery {
		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			event, err := fetchNIP65FromRelay(fetchCtx, url, pubkey)
			if err != nil {
				slog.Debug("failed to fetch NIP-65 from relay", "relay", url, "pubkey", pubkey, "error", err)
				errorsCh <- url
				return
			}
			if event != nil {
				results <- event
			}
		}(relayURL)
	}

	// Wait and close channels
	go func() {
		wg.Wait()
		close(results)
		close(errorsCh)
	}()

	// Collect results, take newest event by created_at
	var newestEvent *nostr.Event
	var fetchErrors []string

	for event := range results {
		if newestEvent == nil || event.CreatedAt > newestEvent.CreatedAt {
			newestEvent = event
		}
	}
	for url := range errorsCh {
		fetchErrors = append(fetchErrors, url)
	}

	if newestEvent == nil {
		return nil, fetchErrors, ErrNoEventsFound
	}

	return newestEvent, fetchErrors, nil
}

// nip65QueryRelays is the seed relays fetchUserNIP65 asks: the first
// nip65MaxRelaysToQuery of them.
func (s *Server) nip65QueryRelays() []string {
	relays := s.cfg.SeedRelays
	if len(relays) > nip65MaxRelaysToQuery {
		relays = relays[:nip65MaxRelaysToQuery]
	}
	return relays
}

// fetchNIP65FromRelay fetches the NIP-65 event for a pubkey from a single relay.
func fetchNIP65FromRelay(ctx context.Context, relayURL, pubkey string) (*nostr.Event, error) {
	relay, err := nostr.RelayConnect(ctx, relayURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer relay.Close()

	// Subscribe to kind 10002 events from this pubkey
	sub, err := relay.Subscribe(ctx, []nostr.Filter{
		{
			Kinds:   []int{10002},
			Authors: []string{pubkey},
			Limit:   1,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("subscribe: %w", err)
	}
	defer sub.Unsub()

	return awaitStoredEvent(ctx, sub)
}

// parseNIP65Tags extracts relay URLs and read/write markers from NIP-65 event tags.
func parseNIP65Tags(tags nostr.Tags) []UserRelayEntry {
	var entries []UserRelayEntry

	for _, tag := range tags {
		// NIP-65 uses "r" tags: ["r", "wss://relay.example.com", "read"|"write"]
		// Third element is optional; if missing, relay is used for both read and write
		if len(tag) >= 2 && tag[0] == "r" {
			url := tag[1]
			if url == "" {
				continue
			}

			entry := UserRelayEntry{
				URL:   url,
				Read:  true,
				Write: true,
			}

			if len(tag) >= 3 {
				marker := tag[2]
				if marker == "read" {
					entry.Write = false
				} else if marker == "write" {
					entry.Read = false
				}
			}

			entries = append(entries, entry)
		}
	}

	return entries
}

// enrichWithHealth adds health information from monitored relays.
func (s *Server) enrichWithHealth(ctx context.Context, entries []UserRelayEntry) []UserRelayEntry {
	if len(entries) == 0 {
		return entries
	}

	// Collect all relay URLs
	urls := make([]string, len(entries))
	for i, e := range entries {
		urls[i] = e.URL
	}

	// Batch fetch from cache
	relayEntries, err := s.cache.GetRelayEntriesBatch(ctx, urls)
	if err != nil {
		slog.Error("failed to batch fetch relay entries for enrichment", "error", err)
		return entries
	}

	// Enrich with health data
	for i, relayEntry := range relayEntries {
		if relayEntry != nil {
			entries[i].Monitored = true
			entries[i].Health = &RelayHealthInfo{
				Status:        relayEntry.Health,
				LatencyMs:     relayEntry.LatencyMs,
				LastChecked:   relayEntry.LastChecked,
				SupportedNIPs: relayEntry.SupportedNIPs,
				Name:          relayEntry.Name,
			}
		}
	}

	return entries
}

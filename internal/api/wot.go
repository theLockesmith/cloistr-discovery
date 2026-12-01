// Package api provides HTTP handlers for the discovery service.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/cache"
)

const (
	// wotBudget bounds all WoT work for one recommendation request: the
	// contact list fetch plus the follows' relay lists. Past it, the request
	// answers with whatever arrived (2026-10-16: unbounded, it took ~25s and
	// the edge answered 502 for users with large follow lists).
	wotBudget = 8 * time.Second

	// wotFetchTimeout is the timeout for fetching WoT data.
	wotFetchTimeout = 15 * time.Second

	// wotMaxFollowsToProcess limits follows processed to avoid excessive fetches.
	wotMaxFollowsToProcess = 100

	// wotMaxConcurrentFetches limits parallel relay connections.
	wotMaxConcurrentFetches = 10
)

// errContactsUnanswered means no contact list was found and at least one
// queried relay did not answer, so whether the user follows anyone is
// unknown (not "follows nobody").
var errContactsUnanswered = errors.New("contact list not found and a relay did not answer")

// WoTScores contains the computed Web of Trust relay scores for a user.
type WoTScores struct {
	RelayScores  map[string]int // relay URL -> number of follows using it
	FollowsCount int            // Total follows analyzed
	Partial      bool           // wotBudget ran out before all follow data arrived
}

// GetWoTRelayScores computes relay scores based on user's follows' relay lists.
// Uses cached data when available, fetches and computes when needed.
func (s *Server) GetWoTRelayScores(ctx context.Context, pubkey string) (*WoTScores, error) {
	// Check cache first
	cached, err := s.cache.GetWoTRelayScores(ctx, pubkey)
	if err != nil {
		slog.Error("failed to get cached WoT scores", "pubkey", pubkey, "error", err)
	}
	if cached != nil {
		return &WoTScores{
			RelayScores:  cached.RelayScores,
			FollowsCount: cached.FollowsCount,
		}, nil
	}

	// Cache miss - compute WoT scores, all of it inside one time budget.
	budgetCtx, cancel := context.WithTimeout(ctx, wotBudget)
	defer cancel()
	scores, err := s.computeWoTScores(budgetCtx, pubkey)
	if err != nil {
		return nil, err
	}
	if scores.Partial {
		// Not cached: a later request may get the full picture.
		return scores, nil
	}

	// Cache the result
	cacheEntry := &cache.WoTRelayScoresEntry{
		Pubkey:       pubkey,
		RelayScores:  scores.RelayScores,
		FollowsCount: scores.FollowsCount,
		ComputedAt:   time.Now(),
	}
	if err := s.cache.SetWoTRelayScores(ctx, cacheEntry); err != nil {
		slog.Error("failed to cache WoT scores", "pubkey", pubkey, "error", err)
	}

	return scores, nil
}

// computeWoTScores fetches follows and their relay lists to compute relay scores.
func (s *Server) computeWoTScores(ctx context.Context, pubkey string) (*WoTScores, error) {
	// Step 1: Get user's follows (NIP-02 contact list)
	follows, err := s.getFollows(ctx, pubkey)
	if errors.Is(err, errContactsUnanswered) {
		return &WoTScores{RelayScores: map[string]int{}, Partial: true}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get follows: %w", err)
	}
	if ctx.Err() != nil {
		return &WoTScores{RelayScores: map[string]int{}, Partial: true}, nil
	}

	if len(follows) == 0 {
		return &WoTScores{
			RelayScores:  make(map[string]int),
			FollowsCount: 0,
		}, nil
	}

	// Limit follows to process
	if len(follows) > wotMaxFollowsToProcess {
		follows = follows[:wotMaxFollowsToProcess]
	}

	// Step 2: Fetch NIP-65 relay lists for each follow
	relayScores := make(map[string]int)
	var mu sync.Mutex

	// Use semaphore for concurrency control
	sem := make(chan struct{}, wotMaxConcurrentFetches)
	var wg sync.WaitGroup

	fetchCtx, cancel := context.WithTimeout(ctx, wotFetchTimeout)
	defer cancel()
	// Follows whose relay list was counted; anything short of all of them
	// means the budget ran out.
	fetched := 0

	for _, followPubkey := range follows {
		wg.Add(1)
		go func(pk string) {
			defer wg.Done()

			// Acquire semaphore
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-fetchCtx.Done():
				return
			}

			// Get relay list for this follow
			relays, err := s.getFollowRelays(fetchCtx, pk)
			if err != nil {
				slog.Debug("failed to get relays for follow", "pubkey", pk, "error", err)
				return
			}

			// Count relay usage
			mu.Lock()
			fetched++
			for _, relayURL := range relays {
				relayScores[relayURL]++
			}
			mu.Unlock()
		}(followPubkey)
	}

	wg.Wait()

	return &WoTScores{
		RelayScores:  relayScores,
		FollowsCount: len(follows),
		Partial:      fetchCtx.Err() != nil && fetched < len(follows),
	}, nil
}

// getFollows retrieves a user's NIP-02 contact list (follows).
func (s *Server) getFollows(ctx context.Context, pubkey string) ([]string, error) {
	// Check cache first
	cached, err := s.cache.GetUserContacts(ctx, pubkey)
	if err != nil {
		slog.Error("failed to get cached contacts", "pubkey", pubkey, "error", err)
	}
	if cached != nil {
		return cached.Follows, nil
	}

	// Fetch from relays
	follows, err := s.fetchContactList(ctx, pubkey)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		// Cut short, so "no follows" is not known: do not cache it.
		return follows, nil
	}

	// Cache the result
	cacheEntry := &cache.UserContactsEntry{
		Pubkey:    pubkey,
		Follows:   follows,
		FetchedAt: time.Now(),
	}
	if err := s.cache.SetUserContacts(ctx, cacheEntry); err != nil {
		slog.Error("failed to cache contacts", "pubkey", pubkey, "error", err)
	}

	return follows, nil
}

// fetchContactList fetches NIP-02 (Kind 3) contact list from relays.
func (s *Server) fetchContactList(ctx context.Context, pubkey string) ([]string, error) {
	relaysToQuery := s.cfg.SeedRelays
	if len(relaysToQuery) > nip65MaxRelaysToQuery {
		relaysToQuery = relaysToQuery[:nip65MaxRelaysToQuery]
	}

	fetchCtx, cancel := context.WithTimeout(ctx, nip65FetchTimeout)
	defer cancel()

	var wg sync.WaitGroup
	results := make(chan *nostr.Event, len(relaysToQuery))
	var answered atomic.Int32

	for _, relayURL := range relaysToQuery {
		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			event, err := fetchContactsFromRelay(fetchCtx, url, pubkey)
			if err != nil {
				slog.Debug("failed to fetch contacts from relay", "relay", url, "pubkey", pubkey, "error", err)
				return
			}
			answered.Add(1)
			if event != nil {
				results <- event
			}
		}(relayURL)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	// Take newest event
	var newestEvent *nostr.Event
	for event := range results {
		if newestEvent == nil || event.CreatedAt > newestEvent.CreatedAt {
			newestEvent = event
		}
	}

	if newestEvent == nil {
		// "Follows nobody" is only known when every queried relay answered:
		// a silent relay may be the one that holds the contact list.
		if int(answered.Load()) < len(relaysToQuery) {
			return nil, errContactsUnanswered
		}
		return nil, nil // every relay answered and none has a contact list
	}

	return parseContactTags(newestEvent.Tags), nil
}

// fetchContactsFromRelay fetches Kind 3 contact list from a single relay.
func fetchContactsFromRelay(ctx context.Context, relayURL, pubkey string) (*nostr.Event, error) {
	relay, err := nostr.RelayConnect(ctx, relayURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer relay.Close()

	sub, err := relay.Subscribe(ctx, []nostr.Filter{
		{
			Kinds:   []int{3}, // NIP-02 contact list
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

// awaitStoredEvent waits for a relay's answer to a Limit:1 REQ. It returns
// the event if one arrives, nil with no error when the relay answered EOSE
// without one, and an error when the relay did not answer: silence and a
// dropped connection are not "the user has none".
func awaitStoredEvent(ctx context.Context, sub *nostr.Subscription) (*nostr.Event, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case event, ok := <-sub.Events:
		// Events closes when ctx ends or the connection drops, and select may
		// pick that over ctx.Done: a closed stream is not an answer.
		if !ok || event == nil {
			return nil, errors.New("subscription closed before an answer")
		}
		return event, nil
	case <-sub.EndOfStoredEvents:
		return nil, nil // answered: none here
	case <-time.After(5 * time.Second):
		return nil, errors.New("no answer in 5s")
	}
}

// parseContactTags extracts followed pubkeys from NIP-02 event tags.
func parseContactTags(tags nostr.Tags) []string {
	var follows []string
	seen := make(map[string]bool)

	for _, tag := range tags {
		// NIP-02 uses "p" tags: ["p", "pubkey", "relay_url", "petname"]
		if len(tag) >= 2 && tag[0] == "p" {
			pk := tag[1]
			if pk == "" || len(pk) != 64 {
				continue
			}
			if seen[pk] {
				continue
			}
			seen[pk] = true
			follows = append(follows, pk)
		}
	}

	return follows
}

// getFollowRelays gets the relay list for a followed user.
// Uses cached NIP-65 data or fetches if needed.
func (s *Server) getFollowRelays(ctx context.Context, pubkey string) ([]string, error) {
	// Check NIP-65 cache first
	cached, err := s.cache.GetUserNIP65(ctx, pubkey)
	if err != nil {
		slog.Debug("failed to get cached NIP-65 for follow", "pubkey", pubkey, "error", err)
	}
	if cached != nil {
		relays := make([]string, 0, len(cached.Relays))
		for _, r := range cached.Relays {
			if r.Write { // Count write relays as "where they post"
				relays = append(relays, r.URL)
			}
		}
		return relays, nil
	}

	// Fetch NIP-65 for this follow
	event, _, err := s.fetchUserNIP65Event(ctx, pubkey)
	if err != nil {
		return nil, err
	}
	entries := parseNIP65Tags(event.Tags)

	// Store it with its created_at, so it cannot replace a newer list the
	// crawler stored meanwhile.
	if len(entries) > 0 {
		cacheEntry := &cache.UserNIP65Entry{
			Pubkey:         pubkey,
			FetchedAt:      time.Now(),
			EventCreatedAt: int64(event.CreatedAt),
			Relays:         make([]cache.UserRelayData, len(entries)),
		}
		for i, e := range entries {
			cacheEntry.Relays[i] = cache.UserRelayData{
				URL:   e.URL,
				Read:  e.Read,
				Write: e.Write,
			}
		}
		if err := s.cache.SetUserNIP65(ctx, cacheEntry); err != nil {
			slog.Debug("failed to cache NIP-65 for follow", "pubkey", pubkey, "error", err)
		}
	}

	// Return write relays
	relays := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Write {
			relays = append(relays, e.URL)
		}
	}
	return relays, nil
}

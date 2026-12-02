package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"golang.org/x/time/rate"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/cache"
)

// /users/{pubkey}/relays is public, so a cache miss must not let callers make
// us hammer outside relays (nos.lol already rate-limits us). Misses are
// guarded three ways: one fetch per pubkey at a time, shared by every caller
// (missFetcher); at most maxConcurrentMissFetches fetches at once overall,
// beyond which callers get 503 rather than queue; a global token bucket on
// starting a fetch, so callers looping new pubkeys (which EOSE fast and so
// never hit the concurrency cap) get 503 too; and only the first
// nip65MaxRelaysToQuery seed relays are asked (nip65QueryRelays).

// maxConcurrentMissFetches caps how many /users/{pubkey}/relays cache misses
// may be fetching from outside relays at once, across all pubkeys.
var maxConcurrentMissFetches = 8

// missFetchRate and missFetchBurst size the token bucket every new
// miss-fetch must draw from (see missFetcher.limiter). Read when the bucket
// is first used.
var (
	missFetchRate  = 2.0 // fetch starts per second, sustained
	missFetchBurst = 8
)

// userRelaysMissTimeout bounds a miss-fetch so the endpoint answers inside
// collab-common's 5s give-up, like /relay-prefs.
const userRelaysMissTimeout = 4 * time.Second

// errMissFetchBusy means the miss-fetch cap is reached.
var errMissFetchBusy = errors.New("too many relay list fetches in flight")

// errMissFetchRateLimited means the miss-fetch token bucket is empty.
var errMissFetchRateLimited = errors.New("too many relay list fetches started recently")

type missResult struct {
	event  *nostr.Event
	failed []string // relays that did not answer
}

type missCall struct {
	done chan struct{}
	res  missResult
}

// missFetcher tracks in-flight miss-fetches. The zero value is ready to use.
type missFetcher struct {
	mu     sync.Mutex
	calls  map[string]*missCall
	active int
	// limiter is the token bucket for starting a fetch; joining one in
	// flight takes no token. Created on first use.
	limiter *rate.Limiter
}

// fetchOnMiss fetches pubkey's relay list from the popular relays, sharing
// one fetch among concurrent callers, and stores what it learns: a list
// newest-wins for UserNIP65TTL, or "no list" briefly when every relay asked
// answered and none had one. A fetch in which some relay did not answer is
// never stored as "no list". The fetch runs detached from the caller, so one
// caller giving up does not fail the others.
func (s *Server) fetchOnMiss(ctx context.Context, pubkey string) (missResult, error) {
	f := &s.missFetch
	f.mu.Lock()
	c, ok := f.calls[pubkey]
	if !ok {
		if f.active >= maxConcurrentMissFetches {
			f.mu.Unlock()
			return missResult{}, errMissFetchBusy
		}
		if f.limiter == nil {
			f.limiter = rate.NewLimiter(rate.Limit(missFetchRate), missFetchBurst)
		}
		if !f.limiter.Allow() {
			f.mu.Unlock()
			return missResult{}, errMissFetchRateLimited
		}
		if f.calls == nil {
			f.calls = make(map[string]*missCall)
		}
		f.active++
		c = &missCall{done: make(chan struct{})}
		f.calls[pubkey] = c
		go s.runMissFetch(pubkey, c)
	}
	f.mu.Unlock()

	select {
	case <-c.done:
		return c.res, nil
	case <-ctx.Done():
		return missResult{}, ctx.Err()
	}
}

func (s *Server) runMissFetch(pubkey string, c *missCall) {
	defer func() {
		f := &s.missFetch
		f.mu.Lock()
		delete(f.calls, pubkey)
		f.active--
		// Close before unlocking, so no new caller can start a second fetch
		// for this pubkey while this one's waiters are still being released.
		close(c.done)
		f.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), userRelaysMissTimeout)
	defer cancel()
	event, failed, err := s.fetchUserNIP65Event(ctx, pubkey)
	c.res = missResult{event: event, failed: failed}

	storeCtx, storeCancel := context.WithTimeout(context.Background(), time.Second)
	defer storeCancel()
	switch {
	case event != nil:
		entry := &cache.UserNIP65Entry{
			Pubkey:         pubkey,
			FetchedAt:      time.Now(),
			EventCreatedAt: int64(event.CreatedAt),
		}
		for _, e := range parseNIP65Tags(event.Tags) {
			entry.Relays = append(entry.Relays, cache.UserRelayData{URL: e.URL, Read: e.Read, Write: e.Write})
		}
		if err := s.cache.SetUserNIP65(storeCtx, entry); err != nil {
			slog.Debug("failed to store fetched NIP-65 list", "pubkey", pubkey, "error", err)
		}
	case len(failed) == 0 && errors.Is(err, ErrNoEventsFound):
		if err := s.cache.SetUserNIP65Absent(storeCtx, pubkey); err != nil {
			slog.Debug("failed to store NIP-65 absence", "pubkey", pubkey, "error", err)
		}
	}
}

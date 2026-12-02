package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

// countingRelay is eventRelay that counts the REQs it receives and waits
// delay before answering each one.
func countingRelay(t *testing.T, delay time.Duration, reqs *atomic.Int32, events ...nostr.Event) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var req []json.RawMessage
			if json.Unmarshal(msg, &req) != nil || len(req) < 3 || string(req[0]) != `"REQ"` {
				continue
			}
			reqs.Add(1)
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			var f nostr.Filter
			json.Unmarshal(req[2], &f)
			for _, ev := range events {
				if f.Matches(&ev) {
					b, _ := json.Marshal(ev)
					c.Write(r.Context(), websocket.MessageText, []byte(`["EVENT",`+string(req[1])+`,`+string(b)+`]`))
				}
			}
			c.Write(r.Context(), websocket.MessageText, []byte(`["EOSE",`+string(req[1])+`]`))
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func getUserRelays(server *Server, pubkey string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	server.UserRelaysHandler(w, httptest.NewRequest(http.MethodGet, "/api/v1/users/"+pubkey+"/relays", nil))
	return w
}

const missPK = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

// Production 2026-12-01: 25 of 25 pubkeys with a kind 10002 on nos.lol got
// 404, because a cache miss never fetched.
func TestUserRelays_MissFetchesAndStoresTheList(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	ev := signedRelayList(t, "wss://mine.example", "wss://also-mine.example")
	server.cfg.SeedRelays = []string{eoseOnlyRelay(t), eventRelay(t, ev)}

	w := getUserRelays(server, ev.PubKey)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d (%s); want 200 with the fetched list", w.Code, strings.TrimSpace(w.Body.String()))
	}
	var resp UserRelayResponse
	json.NewDecoder(w.Body).Decode(&resp)
	if resp.Total != 2 || resp.CacheHit {
		t.Errorf("total %d cache_hit %v; want 2 relays, not from cache", resp.Total, resp.CacheHit)
	}
	stored, _ := server.cache.GetUserNIP65(context.Background(), ev.PubKey)
	if stored == nil || stored.EventCreatedAt != int64(ev.CreatedAt) || len(stored.Relays) != 2 {
		t.Fatalf("stored %+v; want the list with its created_at", stored)
	}
	if ttl := mr.TTL("user:nip65:" + ev.PubKey); ttl < 23*time.Hour {
		t.Errorf("stored for %v; want the 24h TTL", ttl)
	}
}

// Guard 1: concurrent misses for one pubkey share one fetch.
func TestUserRelays_ConcurrentMissesShareOneFetch(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	ev := signedRelayList(t, "wss://mine.example")
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 300*time.Millisecond, &reqs, ev)}

	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = getUserRelays(server, ev.PubKey).Code }(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("caller %d got %d; want 200", i, c)
		}
	}
	if n := reqs.Load(); n != 1 {
		t.Errorf("the relay got %d REQs for 10 concurrent callers; want 1", n)
	}
}

// Guard 2: past the global cap on concurrent miss-fetches, answer 503 with
// Retry-After at once rather than queue.
func TestUserRelays_OverTheMissFetchCapIs503Immediately(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 2*time.Second, &reqs)}
	old := maxConcurrentMissFetches
	maxConcurrentMissFetches = 1
	t.Cleanup(func() { maxConcurrentMissFetches = old })

	go getUserRelays(server, missPK) // holds the only slot for ~2s
	deadline := time.Now().Add(time.Second)
	for reqs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	w := getUserRelays(server, "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d Retry-After %q; want 503 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Errorf("the refused caller waited %v; it must not queue", took)
	}
}

// Guard 3a: every relay answered and none had a list: 404, remembered
// briefly, so a repeat does not ask the relays again.
func TestUserRelays_NoListAnywhereIsCachedBriefly(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 0, &reqs), eoseOnlyRelay(t)}

	if c := getUserRelays(server, missPK).Code; c != http.StatusNotFound {
		t.Fatalf("status %d; want 404", c)
	}
	if c := getUserRelays(server, missPK).Code; c != http.StatusNotFound {
		t.Fatalf("repeat status %d; want 404", c)
	}
	if n := reqs.Load(); n != 1 {
		t.Errorf("the relay got %d REQs for two lookups; want 1 (the second from the negative cache)", n)
	}
	if ttl := mr.TTL("user:nip65:none:" + missPK); ttl <= 0 || ttl > 10*time.Minute {
		t.Errorf("negative cache TTL %v; want >0 and at most 10m", ttl)
	}
}

// Guard 3b: a relay that failed may hold the list: 503, nothing cached.
func TestUserRelays_SomeRelayFailedIsNotCached(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	server.cfg.SeedRelays = []string{eoseOnlyRelay(t), unreachableRelayURL(t)}

	if c := getUserRelays(server, missPK).Code; c != http.StatusServiceUnavailable {
		t.Fatalf("status %d; want 503 when a relay did not answer", c)
	}
	if mr.Exists("user:nip65:none:"+missPK) || mr.Exists("user:nip65:"+missPK) {
		t.Error("a partly unanswered fetch was cached")
	}
}

// Guard 4: a miss asks a few relays, not every relay configured.
func TestUserRelays_MissAsksAtMostAFewRelays(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = nil
	for i := 0; i < 6; i++ {
		server.cfg.SeedRelays = append(server.cfg.SeedRelays, countingRelay(t, 0, &reqs))
	}

	getUserRelays(server, missPK)
	if n := reqs.Load(); n == 0 || n > 3 {
		t.Errorf("a miss sent %d REQs across 6 configured relays; want 1 to 3", n)
	}
}

// The whole miss path answers inside the client's 5s, like /relay-prefs.
func TestUserRelays_MissAnswersInsideFiveSeconds(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	server.cfg.SeedRelays = []string{mutedRelay(t)}

	start := time.Now()
	c := getUserRelays(server, missPK).Code
	if took := time.Since(start); took > 4500*time.Millisecond {
		t.Errorf("took %v; want at most ~4s", took)
	}
	if c != http.StatusServiceUnavailable {
		t.Errorf("status %d; want 503 when the only relay is silent", c)
	}
}

// Review: validatePubkey accepts uppercase hex, which made a second map key
// and cache key for the same user, bypassing the dedupe and the absent mark.
func TestUserRelays_UppercasePubkeyIsTheSameUser(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 0, &reqs)}

	getUserRelays(server, missPK)
	if c := getUserRelays(server, strings.ToUpper(missPK)).Code; c != http.StatusNotFound {
		t.Fatalf("uppercase status %d; want 404 from the absent mark", c)
	}
	if n := reqs.Load(); n != 1 {
		t.Errorf("the relay got %d REQs for one user asked twice in two cases; want 1", n)
	}
}

// Guard 5: the concurrency cap does not limit RATE. Random valid pubkeys EOSE
// fast, so one caller looping them could start tens of miss-fetches (3 new
// websockets each) a second. Starting a miss-fetch takes a token from a
// global bucket; past the burst, answer 503 with Retry-After and send no REQ.
func TestUserRelays_MissFetchStartsAreRateLimited(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 0, &reqs)}
	oldRate, oldBurst := missFetchRate, missFetchBurst
	missFetchRate, missFetchBurst = 0.001, 3 // effectively no refill during the test
	t.Cleanup(func() { missFetchRate, missFetchBurst = oldRate, oldBurst })

	const n = 10
	var ok, limited int
	for i := 0; i < n; i++ {
		pk := strings.Repeat("0", 62) + fmt.Sprintf("%02x", i)
		w := getUserRelays(server, pk)
		switch {
		case w.Code == http.StatusNotFound:
			ok++
		case w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "":
			limited++
		default:
			t.Fatalf("miss %d: status %d Retry-After %q", i, w.Code, w.Header().Get("Retry-After"))
		}
	}
	if ok != 3 || limited != n-3 {
		t.Errorf("%d fetched, %d refused; want 3 fetched (the burst), %d refused", ok, limited, n-3)
	}
	if got := reqs.Load(); got != 3 {
		t.Errorf("the relay got %d REQs; want 3, none for refused misses", got)
	}
}

// A caller joining a fetch already in flight starts nothing, so it takes no token.
func TestUserRelays_JoiningAFetchTakesNoToken(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	var reqs atomic.Int32
	server.cfg.SeedRelays = []string{countingRelay(t, 300*time.Millisecond, &reqs)}
	oldRate, oldBurst := missFetchRate, missFetchBurst
	missFetchRate, missFetchBurst = 0.001, 1
	t.Cleanup(func() { missFetchRate, missFetchBurst = oldRate, oldBurst })

	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = getUserRelays(server, missPK).Code }(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusNotFound {
			t.Errorf("caller %d got %d; want 404 from the one shared fetch", i, c)
		}
	}
}

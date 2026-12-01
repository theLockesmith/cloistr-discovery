package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/cache"
)

// signedRelayList returns a kind 10002 event signed by a fresh key.
func signedRelayList(t *testing.T, relays ...string) nostr.Event {
	t.Helper()
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	ev := nostr.Event{PubKey: pk, CreatedAt: nostr.Now(), Kind: 10002}
	for _, r := range relays {
		ev.Tags = append(ev.Tags, nostr.Tag{"r", r})
	}
	if err := ev.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return ev
}

// eventRelay answers every REQ with the stored events whose kind and author
// match its first filter, then EOSE.
func eventRelay(t *testing.T, events ...nostr.Event) string {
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

func getPrefs(t *testing.T, server *Server, pubkey string) (int, RelayPrefsResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	server.RelayPrefsHandler(w, httptest.NewRequest(http.MethodGet, "/api/v1/relay-prefs/"+pubkey, nil))
	var resp RelayPrefsResponse
	if w.Code == http.StatusOK {
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, resp
}

// Production 2026-12-01: 25 of 25 pubkeys with a kind 10002 on nos.lol got
// source "default" with no relays, because only relay.cloistr.xyz was asked.
func TestRelayPrefs_FallsBackToPopularRelaysForNIP65(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	ev := signedRelayList(t, "wss://mine.example", "wss://also-mine.example")
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cfg.SeedRelays = []string{eoseOnlyRelay(t), eventRelay(t, ev)}

	code, resp := getPrefs(t, server, ev.PubKey)
	if code != http.StatusOK || resp.Source != "nip65" || len(resp.Relays) != 2 {
		t.Fatalf("status %d source %q relays %v; want 200 nip65 with 2 relays", code, resp.Source, resp.Relays)
	}
}

// A relay list the crawler already stored answers without asking anyone.
func TestRelayPrefs_UsesCrawledNIP65(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	const pubkey = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cache.SetUserNIP65(context.Background(), &cache.UserNIP65Entry{
		Pubkey: pubkey, FetchedAt: time.Now(),
		Relays: []cache.UserRelayData{{URL: "wss://crawled.example", Read: true, Write: true}},
	})

	code, resp := getPrefs(t, server, pubkey)
	if code != http.StatusOK || resp.Source != "nip65" || len(resp.Relays) != 1 || resp.Relays[0].URL != "wss://crawled.example" {
		t.Fatalf("status %d source %q relays %v; want the crawled list", code, resp.Source, resp.Relays)
	}
}

// When every relay answered with nothing, "default" is an answer, but a
// provisional one: it must not be cached for as long as a real list.
func TestRelayPrefs_EmptyDefaultIsCachedBriefly(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	const pubkey = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cfg.SeedRelays = []string{eoseOnlyRelay(t)}

	code, resp := getPrefs(t, server, pubkey)
	if code != http.StatusOK || resp.Source != "default" {
		t.Fatalf("status %d source %q; want 200 default", code, resp.Source)
	}
	if ttl := mr.TTL("relayprefs:" + pubkey); ttl <= 0 || ttl > time.Minute {
		t.Errorf("default cached for %v; want at most a minute", ttl)
	}
}

// If the prefs relay has nothing and none of the popular relays answer,
// whether the user has a list is unknown: 503, nothing cached.
func TestRelayPrefs_NoPopularRelayAnsweredIsUnavailable(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	const pubkey = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cfg.SeedRelays = []string{unreachableRelayURL(t), droppingRelay(t)}

	code, _ := getPrefs(t, server, pubkey)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status %d; want 503 when no popular relay answered", code)
	}
	if cached, _ := server.cache.GetRelayPrefs(context.Background(), pubkey); cached != nil {
		t.Errorf("an unanswered fallback was cached with source %q", cached.Source)
	}
}

// collab-common gives up on /relay-prefs after 5s. The whole lookup, prefs
// relay and popular-relay fallback together, must finish inside that, with
// an answer or a 503, or the client never sees it.
func TestRelayPrefs_AnswersInsideTheClientsFiveSeconds(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	const pubkey = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cfg.SeedRelays = []string{mutedRelay(t)}

	start := time.Now()
	code, _ := getPrefs(t, server, pubkey)
	if took := time.Since(start); took > 4500*time.Millisecond {
		t.Fatalf("took %v (status %d); want an answer within ~4s", took.Round(100*time.Millisecond), code)
	}
	if code != http.StatusServiceUnavailable {
		t.Errorf("status %d; want 503 when the only popular relay never answered", code)
	}
}

// Production 2026-12-01: 8 of 25 pubkeys whose only list was on nos.lol got
// 200 "default" with no relays (and it was cached), while nos.lol was
// failing and the other popular relays answered with nothing. A relay that
// did not answer may hold the list, so "no list" is not known: 503.
func TestRelayPrefs_SomePopularRelayFailedIsUnavailable(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	const pubkey = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	server.cfg.PrefsRelayURL = eoseOnlyRelay(t)
	server.cfg.SeedRelays = []string{eoseOnlyRelay(t), unreachableRelayURL(t)}

	code, resp := getPrefs(t, server, pubkey)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status %d source %q; want 503 when a popular relay did not answer", code, resp.Source)
	}
	if cached, _ := server.cache.GetRelayPrefs(context.Background(), pubkey); cached != nil {
		t.Errorf("a partly unanswered fallback was cached with source %q", cached.Source)
	}
}

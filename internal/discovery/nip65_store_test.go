package discovery

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/config"
)

const listOwner = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

func relayList(createdAt nostr.Timestamp, tags ...nostr.Tag) *nostr.Event {
	return &nostr.Event{Kind: 10002, PubKey: listOwner, CreatedAt: createdAt, Tags: tags}
}

func newStoringCrawler(t *testing.T) (*NIP65Crawler, *cache.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := cache.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return NewNIP65Crawler(&config.Config{NIP65CrawlInterval: 30}, c, make(chan DiscoveredRelay, 100)), c, mr
}

// Production 2026-12-01: /api/v1/users/{pk}/relays answered 404 for 25 of 25
// pubkeys whose kind 10002 was on nos.lol, a seed relay the crawler reads.
// The crawler took relay URLs out of each list and dropped who it belonged to.
func TestNIP65Crawler_StoresTheUsersList(t *testing.T) {
	n, c, mr := newStoringCrawler(t)
	ctx := context.Background()

	n.processNIP65Event(ctx, relayList(1000,
		nostr.Tag{"r", "wss://both.example"},
		nostr.Tag{"r", "wss://read.example", "read"},
		nostr.Tag{"r", "wss://write.example", "write"},
	))

	got, err := c.GetUserNIP65(ctx, listOwner)
	if err != nil || got == nil {
		t.Fatalf("crawled list not stored: %v", err)
	}
	want := []cache.UserRelayData{
		{URL: "wss://both.example", Read: true, Write: true},
		{URL: "wss://read.example", Read: true},
		{URL: "wss://write.example", Write: true},
	}
	if len(got.Relays) != len(want) {
		t.Fatalf("relays %v, want %v", got.Relays, want)
	}
	for i := range want {
		if got.Relays[i] != want[i] {
			t.Errorf("relay %d = %+v, want %+v", i, got.Relays[i], want[i])
		}
	}

	// It must survive until the next crawl, not expire 25 minutes before it.
	mr.FastForward(time.Duration(n.cfg.NIP65CrawlInterval+1) * time.Minute)
	if got, _ := c.GetUserNIP65(ctx, listOwner); got == nil {
		t.Errorf("crawled list expired before the next crawl")
	}
}

// Seed relays hand back old and new versions of the same list in any order;
// an older one must not replace a newer one.
func TestNIP65Crawler_KeepsTheNewestList(t *testing.T) {
	n, c, _ := newStoringCrawler(t)
	ctx := context.Background()

	n.processNIP65Event(ctx, relayList(2000, nostr.Tag{"r", "wss://new.example"}))
	n.processNIP65Event(ctx, relayList(1000, nostr.Tag{"r", "wss://old.example"}))

	got, _ := c.GetUserNIP65(ctx, listOwner)
	if got == nil || len(got.Relays) != 1 || got.Relays[0].URL != "wss://new.example" {
		t.Fatalf("stored %+v, want only the newer list", got)
	}
}

// The crawl reads several seed relays at once, so two versions of one list
// can be stored concurrently; the newer must still win.
func TestNIP65Crawler_KeepsTheNewestListUnderConcurrentCrawl(t *testing.T) {
	for round := 0; round < 30; round++ {
		n, c, _ := newStoringCrawler(t)
		ctx := context.Background()
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(createdAt nostr.Timestamp) {
				defer wg.Done()
				n.processNIP65Event(ctx, relayList(createdAt, nostr.Tag{"r", fmt.Sprintf("wss://v%d.example", createdAt)}))
			}(nostr.Timestamp(1000 + i))
		}
		wg.Wait()
		got, _ := c.GetUserNIP65(ctx, listOwner)
		if got == nil || got.EventCreatedAt != 1007 {
			t.Fatalf("round %d: stored %+v, want the newest (created_at 1007)", round, got)
		}
	}
}

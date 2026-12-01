package cache

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// Production 2026-11-24: ?nips=50 returned 240 relays, 29 of which did not
// list NIP 50 (19 with no NIPs at all, because their NIP-11 fetch had
// failed). SetRelayEntry only ever added a relay to an index, so a relay that
// stopped advertising something stayed listed under it.
func TestSetRelayEntry_DropsRelayFromIndexesItLeft(t *testing.T) {
	c, _ := setupTestCache(t)
	ctx := context.Background()
	const url = "wss://relay.example.com"

	before := &RelayEntry{
		URL: url, Health: "online", SupportedNIPs: []int{1, 42, 50},
		CountryCode: "US", Moderation: "light", ContentPolicy: "sfw",
		Languages: []string{"en", "de"}, Community: "bitcoin",
	}
	if err := c.SetRelayEntry(ctx, before, time.Hour); err != nil {
		t.Fatal(err)
	}

	// Next check: NIP 50 and German gone, moved country, other fields cleared.
	after := &RelayEntry{
		URL: url, Health: "online", SupportedNIPs: []int{1, 42},
		CountryCode: "DE", Languages: []string{"en"},
	}
	if err := c.SetRelayEntry(ctx, after, time.Hour); err != nil {
		t.Fatal(err)
	}

	listed := func(name string, get func() ([]string, error), want bool) {
		t.Helper()
		urls, err := get()
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(urls, url); got != want {
			t.Errorf("%s: listed=%v, want %v", name, got, want)
		}
	}
	listed("nip 1", func() ([]string, error) { return c.GetRelaysByNIP(ctx, 1) }, true)
	listed("nip 42", func() ([]string, error) { return c.GetRelaysByNIP(ctx, 42) }, true)
	listed("nip 50", func() ([]string, error) { return c.GetRelaysByNIP(ctx, 50) }, false)
	listed("location DE", func() ([]string, error) { return c.GetRelaysByLocation(ctx, "DE") }, true)
	listed("location US", func() ([]string, error) { return c.GetRelaysByLocation(ctx, "US") }, false)
	listed("language en", func() ([]string, error) { return c.GetRelaysByLanguage(ctx, "en") }, true)
	listed("language de", func() ([]string, error) { return c.GetRelaysByLanguage(ctx, "de") }, false)
	listed("moderation light", func() ([]string, error) { return c.GetRelaysByModeration(ctx, "light") }, false)
	listed("content policy sfw", func() ([]string, error) { return c.GetRelaysByContentPolicy(ctx, "sfw") }, false)
	listed("community bitcoin", func() ([]string, error) { return c.GetRelaysByCommunity(ctx, "bitcoin") }, false)
}

// A failed NIP-11 fetch saves the relay with no NIPs; it must then be in no
// NIP index at all, not in every index it was ever in.
func TestSetRelayEntry_NoNIPsLeavesEveryNIPIndex(t *testing.T) {
	c, _ := setupTestCache(t)
	ctx := context.Background()
	const url = "wss://flaky.example.com"

	c.SetRelayEntry(ctx, &RelayEntry{URL: url, Health: "online", SupportedNIPs: []int{42, 77}}, time.Hour)
	c.SetRelayEntry(ctx, &RelayEntry{URL: url, Health: "offline"}, time.Hour)

	for _, nip := range []int{42, 77} {
		urls, _ := c.GetRelaysByNIP(ctx, nip)
		if slices.Contains(urls, url) {
			t.Errorf("nip %d still lists %s after it was saved with no NIPs", nip, url)
		}
	}
}

// The fix above stops new drift, but production already holds members whose
// current entry no longer belongs in the set: removing against the previous
// entry cannot find them, because that entry has already lost the NIP.
func TestPruneStaleIndexes(t *testing.T) {
	c, _ := setupTestCache(t)
	ctx := context.Background()

	c.SetRelayEntry(ctx, &RelayEntry{URL: "wss://good.example", Health: "online", SupportedNIPs: []int{50}, CountryCode: "US"}, time.Hour)
	c.SetRelayEntry(ctx, &RelayEntry{URL: "wss://stale.example", Health: "offline"}, time.Hour)
	// The state production is in: stale.example still listed from long ago,
	// and gone.example listed although its entry has expired.
	c.rdb.SAdd(ctx, "relays:by:nip:50", "wss://stale.example", "wss://gone.example")
	c.rdb.SAdd(ctx, "relays:by:location:US", "wss://stale.example")

	removed, err := c.PruneStaleIndexes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 3 {
		t.Errorf("removed %d, want 3", removed)
	}
	nip50, _ := c.GetRelaysByNIP(ctx, 50)
	if !slices.Equal(nip50, []string{"wss://good.example"}) {
		t.Errorf("nip 50 = %v, want only good.example", nip50)
	}
	us, _ := c.GetRelaysByLocation(ctx, "US")
	if !slices.Equal(us, []string{"wss://good.example"}) {
		t.Errorf("location US = %v, want only good.example", us)
	}
}

// The monitor and the NIP-66 listener can save the same relay at once. Each
// save must move the relay between indexes as one step, or one writer's
// removal lands after the other's add and the index disagrees with the entry.
func TestSetRelayEntry_ConcurrentWritersLeaveIndexesMatchingEntry(t *testing.T) {
	c, _ := setupTestCache(t)
	ctx := context.Background()
	const url = "wss://contended.example"
	nipSets := [][]int{{1, 42, 50}, nil, {1, 77}, {50, 59}}

	for round := 0; round < 20; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(nips []int) {
				defer wg.Done()
				c.SetRelayEntry(ctx, &RelayEntry{URL: url, Health: "online", SupportedNIPs: nips}, time.Hour)
			}(nipSets[(round+i)%len(nipSets)])
		}
		wg.Wait()

		stored, err := c.GetRelayEntry(ctx, url)
		if err != nil || stored == nil {
			t.Fatalf("round %d: entry missing: %v", round, err)
		}
		for _, nip := range []int{1, 42, 50, 59, 77} {
			urls, _ := c.GetRelaysByNIP(ctx, nip)
			if listed, has := slices.Contains(urls, url), slices.Contains(stored.SupportedNIPs, nip); listed != has {
				t.Fatalf("round %d: nip %d listed=%v but stored entry has it=%v (entry NIPs %v)", round, nip, listed, has, stored.SupportedNIPs)
			}
		}
	}
}

// A relay whose entry could not be read is not a relay whose entry is gone;
// the prune must leave it listed.
func TestPruneStaleIndexes_KeepsMembersItCouldNotRead(t *testing.T) {
	c, mr := setupTestCache(t)
	ctx := context.Background()

	c.SetRelayEntry(ctx, &RelayEntry{URL: "wss://ok.example", Health: "online", SupportedNIPs: []int{50}}, time.Hour)
	// relay:{url} holding the wrong type makes GET fail with WRONGTYPE, which
	// is a read error, not a missing key.
	mr.SetAdd("relay:wss://unreadable.example", "x")
	mr.SetAdd("relays:by:nip:50", "wss://unreadable.example")

	removed, err := c.PruneStaleIndexes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Errorf("removed %d, want 0", removed)
	}
	if urls, _ := c.GetRelaysByNIP(ctx, 50); !slices.Contains(urls, "wss://unreadable.example") {
		t.Errorf("unreadable relay was pruned from nip 50: %v", urls)
	}
}

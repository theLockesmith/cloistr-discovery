package api

import (
	"context"
	"testing"
)

// The WoT path must store the list with its created_at, so newest-wins can
// compare it with a list the crawler stores (cloistr-pr review of !33).
func TestGetFollowRelays_StoresTheListWithItsCreatedAt(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	ev := signedRelayList(t, "wss://follow.example")
	server.cfg.SeedRelays = []string{eventRelay(t, ev)}

	if _, err := server.getFollowRelays(context.Background(), ev.PubKey); err != nil {
		t.Fatal(err)
	}
	got, _ := server.cache.GetUserNIP65(context.Background(), ev.PubKey)
	if got == nil || got.EventCreatedAt != int64(ev.CreatedAt) {
		t.Fatalf("stored entry %+v; want EventCreatedAt %d", got, ev.CreatedAt)
	}
}

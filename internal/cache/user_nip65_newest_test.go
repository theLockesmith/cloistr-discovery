package cache

import (
	"context"
	"testing"
	"time"
)

func nip65Entry(pubkey, relay string, createdAt int64) *UserNIP65Entry {
	return &UserNIP65Entry{
		Pubkey: pubkey, FetchedAt: time.Now(), EventCreatedAt: createdAt,
		Relays: []UserRelayData{{URL: relay, Read: true, Write: true}},
	}
}

const newestPK = "1111111111111111111111111111111111111111111111111111111111111111"

// cloistr-pr review of !33: the WoT path stored lists with SetUserNIP65,
// undated and for 5 minutes, over whatever the crawler had stored.
func TestSetUserNIP65_UndatedListDoesNotReplaceANewerOne(t *testing.T) {
	client, mr := setupTestCache(t)
	defer client.Close()
	ctx := context.Background()

	if err := client.SetUserNIP65(ctx, nip65Entry(newestPK, "wss://crawled.example", 2000)); err != nil {
		t.Fatal(err)
	}
	if err := client.SetUserNIP65(ctx, nip65Entry(newestPK, "wss://undated.example", 0)); err != nil {
		t.Fatal(err)
	}

	got, _ := client.GetUserNIP65(ctx, newestPK)
	if got == nil || got.Relays[0].URL != "wss://crawled.example" {
		t.Fatalf("stored list = %+v; the dated list must survive an undated store", got)
	}
	if ttl := mr.TTL("user:nip65:" + newestPK); ttl < 23*time.Hour {
		t.Errorf("TTL = %v after the skipped store; it must keep the list's 24h", ttl)
	}
}

func TestSetUserNIP65_OlderListDoesNotReplaceANewerOne(t *testing.T) {
	client, _ := setupTestCache(t)
	defer client.Close()
	ctx := context.Background()

	client.SetUserNIP65(ctx, nip65Entry(newestPK, "wss://newer.example", 2000))
	client.SetUserNIP65(ctx, nip65Entry(newestPK, "wss://older.example", 1000))

	if got, _ := client.GetUserNIP65(ctx, newestPK); got == nil || got.Relays[0].URL != "wss://newer.example" {
		t.Fatalf("stored list = %+v; want the newer one", got)
	}
	client.SetUserNIP65(ctx, nip65Entry(newestPK, "wss://newest.example", 3000))
	if got, _ := client.GetUserNIP65(ctx, newestPK); got == nil || got.Relays[0].URL != "wss://newest.example" {
		t.Fatalf("stored list = %+v; a newer list must replace it", got)
	}
}

func TestSetUserNIP65_KeepsTheListForADay(t *testing.T) {
	client, mr := setupTestCache(t)
	defer client.Close()

	client.SetUserNIP65(context.Background(), nip65Entry(newestPK, "wss://a.example", 0))
	if ttl := mr.TTL("user:nip65:" + newestPK); ttl < 23*time.Hour {
		t.Errorf("TTL = %v; want the 24h a crawled list gets", ttl)
	}
}

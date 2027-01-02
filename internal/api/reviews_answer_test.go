package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

const reviewedRelay = "wss://reviewed.example"

func signedReview(t *testing.T, rating int) nostr.Event {
	t.Helper()
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	ev := nostr.Event{
		PubKey: pk, CreatedAt: nostr.Now(), Kind: kindAppData,
		Tags:    nostr.Tags{{"d", "relay-review:" + reviewedRelay}},
		Content: `{"rating":` + strconv.Itoa(rating) + `}`,
	}
	if err := ev.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return ev
}

// reviewRelay sends the given events for every REQ, then ends the read the
// way named: "eose" (finished), "drop" (connection cut), "closed" (refused),
// or anything else (never says it is done).
func reviewRelay(t *testing.T, ending string, events ...nostr.Event) string {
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
			for _, ev := range events {
				b, _ := json.Marshal(ev)
				c.Write(r.Context(), websocket.MessageText, []byte(`["EVENT",`+string(req[1])+`,`+string(b)+`]`))
			}
			switch ending {
			case "eose":
				c.Write(r.Context(), websocket.MessageText, []byte(`["EOSE",`+string(req[1])+`]`))
			case "closed":
				c.Write(r.Context(), websocket.MessageText, []byte(`["CLOSED",`+string(req[1])+`,"restricted: not allowed"]`))
			case "drop":
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func getReviews(t *testing.T, server *Server) (int, RelayReviewsResponse, time.Duration) {
	t.Helper()
	w := httptest.NewRecorder()
	start := time.Now()
	server.RelayReviewsHandler(w, httptest.NewRequest(http.MethodGet, "/api/v1/relay/reviews?url="+reviewedRelay, nil))
	took := time.Since(start)
	var resp RelayReviewsResponse
	if w.Code == http.StatusOK {
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, resp, took
}

// A relay that said it was done (EOSE) has given its whole answer: reply at
// once instead of waiting out a fixed 5 seconds.
func TestRelayReviews_FinishedReadAnswersAtOnce(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	server.cfg.SeedRelays = []string{reviewRelay(t, "eose", signedReview(t, 4))}

	code, resp, took := getReviews(t, server)
	if code != http.StatusOK || resp.TotalReviews != 1 || resp.Incomplete {
		t.Fatalf("status %d, %d reviews, incomplete %v; want 200 with 1 complete", code, resp.TotalReviews, resp.Incomplete)
	}
	if took > 2*time.Second {
		t.Errorf("took %v; a finished read should answer at once", took)
	}
}

// When the only relay cuts the read or refuses it, what arrived before is not
// the whole list: say the reviews could not be read, and cache nothing.
func TestRelayReviews_FailedReadIsAnError(t *testing.T) {
	for _, ending := range []string{"drop", "closed"} {
		t.Run(ending, func(t *testing.T) {
			server, mr := setupTestServer(t)
			defer mr.Close()
			server.cfg.SeedRelays = []string{reviewRelay(t, ending, signedReview(t, 2))}

			code, resp, _ := getReviews(t, server)
			if code != http.StatusServiceUnavailable {
				t.Fatalf("status %d with %d reviews; want 503", code, resp.TotalReviews)
			}
			if cached, _ := server.cache.GetRelayReviews(context.Background(), reviewedRelay); cached != nil {
				t.Errorf("a failed read was cached with %d reviews", cached.TotalReviews)
			}
		})
	}
}

// When one relay finished and another failed, the reviews found are shown,
// marked incomplete, and not cached as the relay's full record.
func TestRelayReviews_SomeRelaysFailedIsIncomplete(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	server.cfg.SeedRelays = []string{
		reviewRelay(t, "eose", signedReview(t, 5)),
		reviewRelay(t, "drop", signedReview(t, 1)),
	}

	code, resp, _ := getReviews(t, server)
	if code != http.StatusOK || resp.TotalReviews != 1 || !resp.Incomplete {
		t.Fatalf("status %d, %d reviews, incomplete %v; want 200, 1 review, incomplete", code, resp.TotalReviews, resp.Incomplete)
	}
	if cached, _ := server.cache.GetRelayReviews(context.Background(), reviewedRelay); cached != nil {
		t.Errorf("an incomplete list was cached with %d reviews", cached.TotalReviews)
	}
}

// Every relay finished with no reviews: that is a real "none", not an error.
func TestRelayReviews_AllFinishedWithNoneIsEmpty(t *testing.T) {
	server, mr := setupTestServer(t)
	defer mr.Close()
	server.cfg.SeedRelays = []string{reviewRelay(t, "eose")}

	code, resp, _ := getReviews(t, server)
	if code != http.StatusOK || resp.TotalReviews != 0 || resp.Incomplete {
		t.Fatalf("status %d, %d reviews, incomplete %v; want 200, none, complete", code, resp.TotalReviews, resp.Incomplete)
	}
}

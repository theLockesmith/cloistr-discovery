package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-common/safefetch"
	"git.aegis-hq.xyz/coldforge/cloistr-discovery/internal/config"
)

// A relay address comes from anybody's relay list. Its check may reach the
// public internet only: not an address inside, not by a name that leads inside,
// not by a redirect. Such an address never enters the directory.

func nip11Server(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/nostr+json")
		_ = json.NewEncoder(w).Encode(NIP11Info{Name: "Inside", Description: "Not for the outside."})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func wsOf(ts *httptest.Server) string { return "ws://" + strings.TrimPrefix(ts.URL, "http://") }

func limitsMonitor(t *testing.T, limits safefetch.Config) *Monitor {
	t.Helper()
	m, _, _ := setupTestMonitor(t, &config.Config{RelayCheckInterval: 300, NIP11Timeout: 5, CheckLimits: limits})
	return m
}

func TestCheckRefusesInsideAddress(t *testing.T) {
	ts := nip11Server(t)
	m := limitsMonitor(t, safefetch.Config{})
	entry, err := m.checkRelay(context.Background(), wsOf(ts))
	if !errors.Is(err, safefetch.ErrNotAllowed) {
		t.Fatalf("checkRelay(inside) = %+v, %v; want safefetch.ErrNotAllowed", entry, err)
	}
}

func TestCheckRefusesRedirectInside(t *testing.T) {
	inside := nip11Server(t)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL, http.StatusFound)
	}))
	t.Cleanup(front.Close)
	// The first address is allowed by name, as our own relay is; where it
	// sends the check is judged again.
	m := limitsMonitor(t, safefetch.Config{AllowedHosts: []string{strings.TrimPrefix(front.URL, "http://")}})
	entry, err := m.checkRelay(context.Background(), wsOf(front))
	if !errors.Is(err, safefetch.ErrNotAllowed) {
		t.Fatalf("checkRelay(redirect inside) = %+v, %v; want safefetch.ErrNotAllowed", entry, err)
	}
}

func TestCheckAllowedHostIsChecked(t *testing.T) {
	ts := nip11Server(t)
	m := limitsMonitor(t, safefetch.Config{AllowedHosts: []string{strings.TrimPrefix(ts.URL, "http://")}})
	entry, err := m.checkRelay(context.Background(), wsOf(ts))
	if err != nil || entry == nil || entry.Name != "Inside" {
		t.Fatalf("checkRelay(allowed host) = %+v, %v; want the relay's NIP-11", entry, err)
	}
}

func TestCheckRefusesOversizedAnswer(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/nostr+json")
		_, _ = w.Write([]byte(`{"name":"` + strings.Repeat("x", 2<<20) + `"}`))
	}))
	t.Cleanup(ts.Close)
	m := limitsMonitor(t, safefetch.Config{AllowedHosts: []string{strings.TrimPrefix(ts.URL, "http://")}})
	if entry, err := m.checkRelay(context.Background(), wsOf(ts)); err == nil {
		t.Fatalf("checkRelay(2 MiB answer) = %d-byte name, nil; want an error", len(entry.Name))
	}
}

func TestDiscoveredInsideAddressNeverEntersDirectory(t *testing.T) {
	ts := nip11Server(t)
	m, _, c := setupTestMonitor(t, &config.Config{RelayCheckInterval: 300, NIP11Timeout: 5})
	ctx := context.Background()
	url := wsOf(ts)

	m.handleDiscoveredRelay(ctx, url)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		refused, _ := c.IsRefused(ctx, url)
		stored, _ := c.GetRelayEntry(ctx, url)
		if refused || stored != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	refused, _ := c.IsRefused(ctx, url)
	stored, _ := c.GetRelayEntry(ctx, url)
	if stored != nil || !refused {
		t.Fatalf("inside address: stored %+v, refused %v; want not stored and refused", stored, refused)
	}
	for _, u := range m.GetRelays() {
		if u == url {
			t.Fatal("inside address is still on the check list")
		}
	}
}

func TestRoundRefusesInsideAddress(t *testing.T) {
	ts := nip11Server(t)
	m, _, c := setupTestMonitor(t, &config.Config{RelayCheckInterval: 300, NIP11Timeout: 5})
	ctx := context.Background()
	url := wsOf(ts)
	m.AddRelay(url)

	if entry := m.checkAndStore(ctx, url, false); entry != nil {
		t.Fatalf("checkAndStore(inside) = %+v; want nil", entry)
	}
	refused, _ := c.IsRefused(ctx, url)
	stored, _ := c.GetRelayEntry(ctx, url)
	if stored != nil || !refused || m.RelayCount() != 0 {
		t.Fatalf("stored %v, refused %v, still checked %d; want out of the directory", stored != nil, refused, m.RelayCount())
	}
}

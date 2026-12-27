package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/AndiOliverIon/meerkat-agent/internal/collect"
	agentconfig "github.com/AndiOliverIon/meerkat-agent/internal/config"
)

// fakeBackend keeps one refresh credential, under the same rules as the backend.
type fakeBackend struct {
	mu           sync.Mutex
	current      string
	loseReplies  int  // renewals that are carried out but answered with an error
	refuse       bool // renewals are refused
	rejectAccess bool // every access token is rejected
	renewals     int
	uploads      int
	now          func() time.Time
}

func (b *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.URL.Path {
	case "/v1/agent/relay-refresh/bootstrap", "/v1/agent/relay-refresh":
		var request struct {
			RefreshToken     string `json:"refreshToken"`
			NextRefreshToken string `json:"nextRefreshToken"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		b.renewals++
		next, allowed := request.NextRefreshToken, b.current == request.RefreshToken || b.current == request.NextRefreshToken
		if r.URL.Path == "/v1/agent/relay-refresh/bootstrap" {
			next, allowed = request.RefreshToken, b.current == "" || b.current == request.RefreshToken
		}
		if b.refuse || !allowed || next == "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		b.current = next
		if b.loseReplies > 0 {
			b.loseReplies--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"relayToken":            "renewed-token",
			"relayTokenExpiresAt":   b.now().Add(30 * 24 * time.Hour),
			"refreshTokenExpiresAt": b.now().Add(180 * 24 * time.Hour),
		})
	case "/v1/agent/settings":
		if b.rejectAccess {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]string{SnapshotIntervalKey: "21600"}})
	case "/v1/servers/server-1/snapshot":
		b.uploads++
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusTeapot)
	}
}

// runSimulated runs the relay on a simulated clock, which moves only while the
// relay waits, and ends the run when stop says so. It returns every wait.
func runSimulated(t *testing.T, backend *fakeBackend, cfg agentconfig.RelayConfig, dir string, stop func(elapsed time.Duration) bool) ([]time.Duration, error) {
	t.Helper()
	start := time.Now().UTC()
	current := start
	backend.now = func() time.Time { return current }
	server := httptest.NewServer(backend)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var waits []time.Duration
	err := Runner{
		BackendURL:                 server.URL,
		ServerID:                   "server-1",
		UserProfileID:              "profile-1",
		RelayToken:                 cfg.RelayToken,
		RelayTokenExpiresAt:        cfg.RelayTokenExpiresAt,
		RelayRefreshToken:          cfg.RelayRefreshToken,
		RelayRefreshTokenExpiresAt: cfg.RelayRefreshTokenExpiresAt,
		RelayNextRefreshToken:      cfg.RelayNextRefreshToken,
		Fingerprint:                "AA:BB",
		ConfigDir:                  dir,
		Collector:                  collect.New(dir),
		Client:                     server.Client(),
		Now:                        func() time.Time { return current },
		Sleep: func(ctx context.Context, delay time.Duration) bool {
			waits = append(waits, delay)
			current = current.Add(delay)
			if stop(current.Sub(start)) {
				cancel()
			}
			return ctx.Err() == nil
		},
	}.Run(ctx)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("the relay did not stop within 20 seconds")
	}
	return waits, err
}

func TestRelayRenewalSurvivesLostRepliesAndRestarts(t *testing.T) {
	for _, test := range []struct {
		name    string
		refresh string
	}{
		{name: "first setup", refresh: ""},
		{name: "rotation", refresh: "stored-refresh-token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			backend := &fakeBackend{current: test.refresh, loseReplies: 6}
			cfg := agentconfig.RelayConfig{
				RelayToken:          "relay-token",
				RelayTokenExpiresAt: ptrTime(time.Now().Add(6 * 24 * time.Hour)),
				RelayRefreshToken:   test.refresh,
			}
			if test.refresh != "" {
				cfg.RelayRefreshTokenExpiresAt = ptrTime(time.Now().Add(100 * 24 * time.Hour))
			}
			// Three restarts, each after a renewal whose reply was lost.
			for range 3 {
				if _, err := runSimulated(t, backend, cfg, dir, func(time.Duration) bool { return true }); err != nil {
					t.Fatal(err)
				}
				var err error
				if cfg, err = agentconfig.LoadRelayConfig(dir); err != nil {
					t.Fatal(err)
				}
				if cfg.RelayNextRefreshToken == "" || cfg.RelayNextRefreshToken != backend.current {
					t.Fatalf("the credential the backend holds was not saved: %+v", cfg)
				}
			}
			// Then three more lost replies in one run, six hours apart.
			if _, err := runSimulated(t, backend, cfg, dir, func(elapsed time.Duration) bool { return elapsed > 24*time.Hour }); err != nil {
				t.Fatal(err)
			}
			cfg, err := agentconfig.LoadRelayConfig(dir)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RelayToken != "renewed-token" || cfg.RelayRefreshToken != backend.current || cfg.RelayNextRefreshToken != "" {
				t.Fatalf("renewal did not complete: %+v", cfg)
			}
			if backend.renewals != 7 {
				t.Fatalf("renewals = %d, want 6 lost and 1 answered", backend.renewals)
			}
		})
	}
}

func TestRefusedRenewalKeepsUploadingUntilAccessExpires(t *testing.T) {
	backend := &fakeBackend{current: "stored-refresh-token", refuse: true}
	waits, err := runSimulated(t, backend, agentconfig.RelayConfig{
		RelayToken:                 "relay-token",
		RelayTokenExpiresAt:        ptrTime(time.Now().Add(2 * 24 * time.Hour)),
		RelayRefreshToken:          "stored-refresh-token",
		RelayRefreshTokenExpiresAt: ptrTime(time.Now().Add(100 * 24 * time.Hour)),
	}, t.TempDir(), func(elapsed time.Duration) bool { return elapsed > 4*24*time.Hour })
	if !errors.Is(err, ErrRelayReenrollmentRequired) {
		t.Fatalf("Run err = %v, want ErrRelayReenrollmentRequired once access expired", err)
	}
	if backend.uploads != 8 {
		t.Fatalf("uploads = %d over %d waits, want one every six hours for two days", backend.uploads, len(waits))
	}
}

func TestRelayWaitsLongerWhileRenewedTokensAreRejected(t *testing.T) {
	backend := &fakeBackend{current: "stored-refresh-token", rejectAccess: true}
	waits, err := runSimulated(t, backend, agentconfig.RelayConfig{
		RelayToken:                 "relay-token",
		RelayTokenExpiresAt:        ptrTime(time.Now().Add(20 * 24 * time.Hour)),
		RelayRefreshToken:          "stored-refresh-token",
		RelayRefreshTokenExpiresAt: ptrTime(time.Now().Add(100 * 24 * time.Hour)),
	}, t.TempDir(), func(elapsed time.Duration) bool { return elapsed > 5*time.Hour })
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	if len(waits) < len(want) {
		t.Fatalf("waits = %v, want at least %d", waits, len(want))
	}
	for i, minutes := range want {
		if waits[i] != minutes*time.Minute {
			t.Fatalf("wait %d = %s, want %s", i, waits[i], minutes*time.Minute)
		}
	}
	if backend.renewals != len(waits) {
		t.Fatalf("renewals = %d for %d waits, want one per wait", backend.renewals, len(waits))
	}
}

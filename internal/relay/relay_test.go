package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndiOliverIon/meerkat-agent/internal/collect"
	agentconfig "github.com/AndiOliverIon/meerkat-agent/internal/config"
)

func TestSettingsFromMapOverridesAgentValues(t *testing.T) {
	settings := SettingsFromMap(map[string]string{
		SnapshotIntervalKey:     "15",
		SettingsRefreshEveryKey: "3",
		"unrelated":             "kept",
	}, DefaultSettings())

	if settings.SnapshotPushInterval != 15*time.Second {
		t.Fatalf("interval = %s, want 15s", settings.SnapshotPushInterval)
	}
	if settings.SettingsRefreshEvery != 3 {
		t.Fatalf("refreshEvery = %d, want 3", settings.SettingsRefreshEvery)
	}
	if settings.Raw["unrelated"] != "kept" {
		t.Fatalf("raw settings = %+v", settings.Raw)
	}
}

func TestNextPushDelayBacksOffAndResets(t *testing.T) {
	delay, backoff := nextPushDelay(time.Minute, 0, true)
	if delay != time.Minute || backoff != time.Minute {
		t.Fatalf("first failure delay=%s backoff=%s, want 1m", delay, backoff)
	}

	delay, backoff = nextPushDelay(time.Minute, backoff, true)
	if delay != 2*time.Minute || backoff != 2*time.Minute {
		t.Fatalf("second failure delay=%s backoff=%s, want 2m", delay, backoff)
	}

	delay, backoff = nextPushDelay(time.Minute, 20*time.Minute, true)
	if delay != maxPushFailureBackoff || backoff != maxPushFailureBackoff {
		t.Fatalf("capped failure delay=%s backoff=%s, want %s", delay, backoff, maxPushFailureBackoff)
	}

	delay, backoff = nextPushDelay(time.Minute, backoff, false)
	if delay != time.Minute || backoff != 0 {
		t.Fatalf("success delay=%s backoff=%s, want interval and reset", delay, backoff)
	}
}

func TestNextRelayRenewRetryStartsInsideReplayGraceAndCaps(t *testing.T) {
	delay := nextRelayRenewRetry(0)
	if delay != time.Minute {
		t.Fatalf("first renewal retry = %s, want 1m", delay)
	}
	delay = nextRelayRenewRetry(delay)
	if delay != 2*time.Minute {
		t.Fatalf("second renewal retry = %s, want 2m", delay)
	}
	if got := nextRelayRenewRetry(2 * time.Hour); got != time.Hour {
		t.Fatalf("capped renewal retry = %s, want 1h", got)
	}
}

func TestRunnerFetchesSettingsAndPostsSnapshot(t *testing.T) {
	var settingsRequested, snapshotPosted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/settings":
			settingsRequested.Store(true)
			if got := r.Header.Get("Authorization"); got != "Bearer relay-token" {
				t.Fatalf("settings authorization header = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"settings": map[string]string{
					SnapshotIntervalKey:     "1",
					SettingsRefreshEveryKey: "5",
				},
			})
		case "/v1/servers/server-1/snapshot":
			snapshotPosted.Store(true)
			if got := r.Header.Get("Authorization"); got != "Bearer relay-token" {
				t.Fatalf("authorization header = %q", got)
			}
			if got := r.Header.Get("X-Meerkat-User-ID"); got != "" {
				t.Fatalf("legacy user header = %q", got)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := Runner{
		BackendURL:          server.URL,
		ServerID:            "server-1",
		UserProfileID:       "profile-1",
		RelayToken:          "relay-token",
		RelayTokenExpiresAt: ptrTime(time.Now().Add(time.Hour)),
		Collector:           collect.New(t.TempDir()),
		Client:              server.Client(),
	}

	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()

	deadline := time.After(3 * time.Second)
	for !settingsRequested.Load() || !snapshotPosted.Load() {
		select {
		case err := <-done:
			t.Fatalf("runner exited early: %v", err)
		case <-deadline:
			t.Fatalf("settingsRequested=%v snapshotPosted=%v", settingsRequested.Load(), snapshotPosted.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStopsWhenRelayTokenExpired(t *testing.T) {
	var requested atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	runner := Runner{
		BackendURL:          server.URL,
		ServerID:            "server-1",
		RelayToken:          "relay-token",
		RelayTokenExpiresAt: ptrTime(time.Unix(1_700_000_000, 0)),
		Collector:           collect.New(t.TempDir()),
		Client:              server.Client(),
		Now:                 func() time.Time { return time.Unix(1_700_000_001, 0) },
	}

	err := runner.Run(context.Background())

	if err == nil {
		t.Fatal("Run succeeded with expired relay token")
	}
	if !strings.Contains(err.Error(), "re-enroll") {
		t.Fatalf("error = %q, want re-enroll guidance", err.Error())
	}
	if requested.Load() {
		t.Fatal("runner made HTTP request with expired relay token")
	}
}

func TestRunnerBootstrapsAndPersistsRelayRefreshCredential(t *testing.T) {
	var bootstrapped, snapshotPosted atomic.Bool
	tokenExpiresAt := time.Now().UTC().Add(30 * 24 * time.Hour)
	refreshExpiresAt := time.Now().UTC().Add(180 * 24 * time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/relay-refresh/bootstrap":
			bootstrapped.Store(true)
			if got := r.Header.Get("Authorization"); got != "Bearer relay-token" {
				t.Fatalf("bootstrap authorization = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"relayToken":            "renewed-relay-token",
				"relayTokenExpiresAt":   tokenExpiresAt,
				"refreshToken":          "refresh-token",
				"refreshTokenExpiresAt": refreshExpiresAt,
			})
		case "/v1/agent/settings":
			if got := r.Header.Get("Authorization"); got != "Bearer renewed-relay-token" {
				t.Fatalf("settings authorization = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]string{SnapshotIntervalKey: "1"}})
		case "/v1/servers/server-1/snapshot":
			snapshotPosted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	runner := Runner{
		BackendURL:          server.URL,
		ServerID:            "server-1",
		UserProfileID:       "profile-1",
		RelayToken:          "relay-token",
		RelayTokenExpiresAt: ptrTime(time.Now().Add(20 * 24 * time.Hour)),
		Fingerprint:         "AA:BB",
		AgentVersion:        "0.2.0",
		ConfigDir:           dir,
		Collector:           collect.New(dir),
		Client:              server.Client(),
	}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	deadline := time.After(3 * time.Second)
	for !bootstrapped.Load() || !snapshotPosted.Load() {
		select {
		case err := <-done:
			t.Fatalf("runner exited early: %v", err)
		case <-deadline:
			t.Fatal("runner did not bootstrap and upload")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cfg, err := agentconfig.LoadRelayConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RelayToken != "renewed-relay-token" || cfg.RelayRefreshToken != "refresh-token" {
		t.Fatalf("persisted relay config = %+v", cfg)
	}
}

func TestRunnerRotatesRefreshCredentialBeforeAccessExpiry(t *testing.T) {
	var rotated, snapshotPosted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/relay-refresh":
			rotated.Store(true)
			var request struct {
				RefreshToken string `json:"refreshToken"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request.RefreshToken != "old-refresh-token" {
				t.Fatalf("refresh token = %q", request.RefreshToken)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"relayToken":            "rotated-relay-token",
				"relayTokenExpiresAt":   time.Now().UTC().Add(30 * 24 * time.Hour),
				"refreshToken":          "rotated-refresh-token",
				"refreshTokenExpiresAt": time.Now().UTC().Add(180 * 24 * time.Hour),
			})
		case "/v1/agent/settings":
			_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]string{SnapshotIntervalKey: "1"}})
		case "/v1/servers/server-1/snapshot":
			snapshotPosted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	runner := Runner{
		BackendURL:                 server.URL,
		ServerID:                   "server-1",
		UserProfileID:              "profile-1",
		RelayToken:                 "expiring-token",
		RelayTokenExpiresAt:        ptrTime(time.Now().Add(-time.Hour)),
		RelayRefreshToken:          "old-refresh-token",
		RelayRefreshTokenExpiresAt: ptrTime(time.Now().Add(100 * 24 * time.Hour)),
		Collector:                  collect.New(t.TempDir()),
		Client:                     server.Client(),
	}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	deadline := time.After(3 * time.Second)
	for !rotated.Load() || !snapshotPosted.Load() {
		select {
		case err := <-done:
			t.Fatalf("runner exited early: %v", err)
		case <-deadline:
			t.Fatal("runner did not rotate and upload")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRelayRefreshDistinguishesVersionSkewFromReenrollment(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       int
		wantReenroll bool
	}{
		{name: "missing endpoint is retryable", status: http.StatusNotFound, wantReenroll: false},
		{name: "explicit conflict requires reenrollment", status: http.StatusConflict, wantReenroll: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			runner := Runner{
				BackendURL:                 server.URL,
				RelayRefreshToken:          "refresh-token",
				RelayRefreshTokenExpiresAt: ptrTime(time.Now().Add(24 * time.Hour)),
			}
			err := runner.renewCredentials(context.Background(), server.Client(), time.Now())
			if errors.Is(err, ErrRelayReenrollmentRequired) != test.wantReenroll {
				t.Fatalf("renew error = %v, reenrollment=%v, want %v", err, errors.Is(err, ErrRelayReenrollmentRequired), test.wantReenroll)
			}
		})
	}
}

func TestRunnerRecoversUnexpectedTokenRejectionWithRefreshCredential(t *testing.T) {
	var refreshed, snapshotPosted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/relay-refresh":
			refreshed.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"relayToken":            "recovered-token",
				"relayTokenExpiresAt":   time.Now().UTC().Add(30 * 24 * time.Hour),
				"refreshToken":          "recovered-refresh-token",
				"refreshTokenExpiresAt": time.Now().UTC().Add(180 * 24 * time.Hour),
			})
		case "/v1/agent/settings":
			if r.Header.Get("Authorization") == "Bearer rejected-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]string{SnapshotIntervalKey: "1"}})
		case "/v1/servers/server-1/snapshot":
			if got := r.Header.Get("Authorization"); got != "Bearer recovered-token" {
				t.Fatalf("snapshot authorization = %q", got)
			}
			snapshotPosted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	runner := Runner{
		BackendURL:                 server.URL,
		ServerID:                   "server-1",
		RelayToken:                 "rejected-token",
		RelayTokenExpiresAt:        ptrTime(time.Now().Add(20 * 24 * time.Hour)),
		RelayRefreshToken:          "refresh-token",
		RelayRefreshTokenExpiresAt: ptrTime(time.Now().Add(100 * 24 * time.Hour)),
		Collector:                  collect.New(t.TempDir()),
		Client:                     server.Client(),
	}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	deadline := time.After(3 * time.Second)
	for !refreshed.Load() || !snapshotPosted.Load() {
		select {
		case err := <-done:
			t.Fatalf("runner exited early: %v", err)
		case <-deadline:
			t.Fatal("runner did not recover rejected token")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStopsWhenSettingsRejectsRelayToken(t *testing.T) {
	var snapshotPosted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/settings":
			w.WriteHeader(http.StatusUnauthorized)
		case "/v1/servers/server-1/snapshot":
			snapshotPosted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	err := Runner{
		BackendURL: server.URL,
		ServerID:   "server-1",
		RelayToken: "relay-token",
		Collector:  collect.New(t.TempDir()),
		Client:     server.Client(),
	}.Run(context.Background())

	if !errors.Is(err, ErrRelayReenrollmentRequired) {
		t.Fatalf("Run err = %v, want ErrRelayReenrollmentRequired", err)
	}
	if snapshotPosted.Load() {
		t.Fatal("runner posted snapshot after settings rejected relay token")
	}
}

func TestRunnerStopsWhenSnapshotRejectsRelayToken(t *testing.T) {
	var snapshotRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/settings":
			_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]string{}})
		case "/v1/servers/server-1/snapshot":
			snapshotRequests.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	err := Runner{
		BackendURL: server.URL,
		ServerID:   "server-1",
		RelayToken: "relay-token",
		Collector:  collect.New(t.TempDir()),
		Client:     server.Client(),
	}.Run(context.Background())

	if !errors.Is(err, ErrRelayReenrollmentRequired) {
		t.Fatalf("Run err = %v, want ErrRelayReenrollmentRequired", err)
	}
	if snapshotRequests.Load() != 1 {
		t.Fatalf("snapshot requests = %d, want 1 terminal attempt", snapshotRequests.Load())
	}
}

func ptrTime(value time.Time) *time.Time {
	return &value
}

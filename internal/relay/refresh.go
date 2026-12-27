package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	agentconfig "github.com/AndiOliverIon/meerkat-agent/internal/config"
)

const (
	relayRenewBefore       = 7 * 24 * time.Hour
	relayRenewInitialRetry = time.Minute
	relayRenewMaxRetry     = time.Hour
)

type refreshResponse struct {
	RelayToken            string    `json:"relayToken"`
	RelayTokenExpiresAt   time.Time `json:"relayTokenExpiresAt"`
	RefreshTokenExpiresAt time.Time `json:"refreshTokenExpiresAt"`
}

func nextRelayRenewRetry(current time.Duration) time.Duration {
	if current <= 0 {
		return relayRenewInitialRetry
	}
	next := current * 2
	if next > relayRenewMaxRetry {
		return relayRenewMaxRetry
	}
	return next
}

func (r *Runner) shouldRenew(now time.Time) bool {
	if strings.TrimSpace(r.RelayRefreshToken) == "" {
		return strings.TrimSpace(r.Fingerprint) != ""
	}
	if r.RelayTokenExpiresAt == nil {
		return false
	}
	return !now.Add(relayRenewBefore).Before(*r.RelayTokenExpiresAt)
}

func (r *Runner) canRotate(now time.Time) error {
	if strings.TrimSpace(r.RelayRefreshToken) == "" {
		return errors.New("relay refresh credential is not configured")
	}
	if r.RelayRefreshTokenExpiresAt != nil && !now.Before(*r.RelayRefreshTokenExpiresAt) {
		return fmt.Errorf("%w: relay refresh credential expired at %s", ErrRelayReenrollmentRequired, r.RelayRefreshTokenExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// prepareNextRefreshToken creates the next refresh token and saves it before it
// is sent. However often a response is lost, the same request can then be
// repeated, even after a restart.
func (r *Runner) prepareNextRefreshToken() error {
	if strings.TrimSpace(r.RelayNextRefreshToken) == "" {
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		r.RelayNextRefreshToken = base64.RawURLEncoding.EncodeToString(random[:])
	}
	if err := r.persistRelayConfig(); err != nil {
		return fmt.Errorf("saving the next refresh credential: %w", err)
	}
	return nil
}

func (r *Runner) renewCredentials(ctx context.Context, client *http.Client, now time.Time) error {
	var endpointPath string
	var authorization string
	var requestBody any
	if strings.TrimSpace(r.RelayRefreshToken) == "" {
		if strings.TrimSpace(r.Fingerprint) == "" {
			return errors.New("agent fingerprint is required to bootstrap relay renewal")
		}
		if err := r.requireValidRelayToken(now); err != nil {
			return err
		}
		if err := r.prepareNextRefreshToken(); err != nil {
			return err
		}
		endpointPath = "/v1/agent/relay-refresh/bootstrap"
		authorization = "Bearer " + strings.TrimSpace(r.RelayToken)
		requestBody = struct {
			Fingerprint  string `json:"fingerprint"`
			RefreshToken string `json:"refreshToken"`
			AgentVersion string `json:"agentVersion,omitempty"`
		}{
			Fingerprint:  strings.TrimSpace(r.Fingerprint),
			RefreshToken: r.RelayNextRefreshToken,
			AgentVersion: strings.TrimSpace(r.AgentVersion),
		}
	} else {
		if err := r.canRotate(now); err != nil {
			return err
		}
		if err := r.prepareNextRefreshToken(); err != nil {
			return err
		}
		endpointPath = "/v1/agent/relay-refresh"
		requestBody = struct {
			RefreshToken     string `json:"refreshToken"`
			NextRefreshToken string `json:"nextRefreshToken"`
			AgentVersion     string `json:"agentVersion,omitempty"`
		}{
			RefreshToken:     strings.TrimSpace(r.RelayRefreshToken),
			NextRefreshToken: r.RelayNextRefreshToken,
			AgentVersion:     strings.TrimSpace(r.AgentVersion),
		}
	}
	body, err := json.Marshal(requestBody)
	if err != nil {
		return err
	}
	endpoint, err := joinPath(r.BackendURL, endpointPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("%w: relay refresh status %d", ErrRelayReenrollmentRequired, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("relay refresh status %d", resp.StatusCode)
	}
	var payload refreshResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&payload); err != nil {
		return err
	}
	payload.RelayToken = strings.TrimSpace(payload.RelayToken)
	if payload.RelayToken == "" ||
		payload.RelayTokenExpiresAt.IsZero() || payload.RefreshTokenExpiresAt.IsZero() {
		return errors.New("relay refresh response is incomplete")
	}
	r.RelayToken = payload.RelayToken
	r.RelayTokenExpiresAt = &payload.RelayTokenExpiresAt
	r.RelayRefreshToken = r.RelayNextRefreshToken
	r.RelayNextRefreshToken = ""
	r.RelayRefreshTokenExpiresAt = &payload.RefreshTokenExpiresAt
	return nil
}

func (r Runner) persistRelayConfig() error {
	if strings.TrimSpace(r.ConfigDir) == "" {
		return nil
	}
	return agentconfig.SaveRelayConfig(r.ConfigDir, agentconfig.RelayConfig{
		BackendURL:                 r.BackendURL,
		ServerID:                   r.ServerID,
		UserProfileID:              r.UserProfileID,
		RelayToken:                 r.RelayToken,
		RelayTokenExpiresAt:        r.RelayTokenExpiresAt,
		RelayRefreshToken:          r.RelayRefreshToken,
		RelayRefreshTokenExpiresAt: r.RelayRefreshTokenExpiresAt,
		RelayNextRefreshToken:      r.RelayNextRefreshToken,
	})
}

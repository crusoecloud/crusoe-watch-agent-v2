// Package credential resolves and refreshes the credential that the agent and
// Vector authenticate with: a service account token, or the legacy monitoring
// token.
//
// The four CRUSOE_* client keys select the credential at runtime: all four
// present enables minting, anything else uses the monitoring token. A mint
// failure, or a credential the coordinator refuses, falls back to the
// monitoring token.
//
// The monitoring token is a migration aid. Remove it, Reject, and shouldFallBack
// together with the token-creation Job once every CMKv2 cluster mints.
package credential

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	clientauth "github.com/crusoecloud/client-go/auth"
	"golang.org/x/oauth2"

	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/atomicfile"
)

// Environment keys written by the clusterlet into crusoe-system/crusoe-secrets.
const (
	EnvClientID        = "CRUSOE_CLIENT_ID"
	EnvClientSecret    = "CRUSOE_CLIENT_SECRET" //nolint:gosec // G101: env var name, not a credential
	EnvTokenURL        = "CRUSOE_TOKEN_URL"     //nolint:gosec // G101: env var name, not a credential
	EnvAudience        = "CRUSOE_AUDIENCE"
	EnvMonitoringToken = "CRUSOE_MONITORING_TOKEN"
	// EnvAuthToken is the v1 name of the monitoring token. The hypervisor writes
	// it into the EnvironmentFile that cwa-manager loads on VMs.
	EnvAuthToken = "CRUSOE_AUTH_TOKEN" //nolint:gosec // G101: env var name, not a credential
)

const (
	refreshMargin = 5 * time.Minute
	retryDelay    = 10 * time.Second
	// mintTimeout bounds one token exchange, so a stalled token endpoint cannot
	// hold the refresher past the token expiry.
	mintTimeout = 30 * time.Second
	// rejectCooldown pauses minting after the coordinator refuses a minted token.
	// A cluster that refuses minted tokens then reloads Vector twice per
	// cooldown, not twice per retry.
	rejectCooldown = 5 * time.Minute
	jwtParts       = 3

	dirPerm  = 0o700
	filePerm = 0o600
)

var (
	// ErrNoCredential is returned when neither credential source is configured.
	ErrNoCredential  = errors.New("no service account credentials, CRUSOE_MONITORING_TOKEN, or CRUSOE_AUTH_TOKEN")
	errNoAccessToken = errors.New("token response has no access_token")
	errNoExpiry      = errors.New("token response has no expiry")
	errNoTokenSource = errors.New("auth client has no oauth2 token source")
	errShortExpiry   = errors.New("minted token expires too soon")
)

// Source identifies which credential Refresher holds.
type Source string

const (
	// SourceServiceAccount is the short-lived token minted from client credentials.
	SourceServiceAccount Source = "service_account"
	// SourceMonitoringToken is the legacy long-lived credential.
	SourceMonitoringToken Source = "monitoring_token"
)

type token struct {
	value  string
	expiry time.Time
}

type mintFunc func(context.Context) (token, error)

// Refresher holds the active credential and keeps it fresh.
type Refresher struct {
	mu     sync.RWMutex
	value  string
	source Source
	expiry time.Time
	// gen bumps on every applied write. A mint records gen before the exchange
	// and drops its token when gen changed, so a Reject during the mint wins.
	gen uint64

	mint       mintFunc
	monitoring string
	tokenPath  string
	reload     func()
	margin     time.Duration
	retry      time.Duration
	// backoff holds one wait per mint retry in Init. New sets the default. An
	// empty slice mints once, so a test can keep Init fast.
	backoff    []time.Duration
	cooldown   time.Duration
	rejectedAt time.Time
	logger     *slog.Logger
}

// initBackoff bounds the mint retries at startup. Init runs before the Vector
// config that reads the credential file, so a transient token endpoint failure
// must not restart the process before that config exists.
func initBackoff() []time.Duration {
	return []time.Duration{time.Second, 2 * time.Second}
}

// New builds a Refresher from the environment. tokenPath is the file Vector
// reads the active credential from, or "" to skip the write. The four client
// keys turn on the OAuth2 exchange; without them the monitoring token is the
// only credential. Set the reload callback with SetReload so the caller can
// force Vector to re-read the file.
func New(logger *slog.Logger, tokenPath string) (*Refresher, error) {
	refresher := &Refresher{
		monitoring: monitoringToken(),
		tokenPath:  tokenPath,
		mint:       mintFromEnv(logger),
		margin:     refreshMargin,
		retry:      retryDelay,
		backoff:    initBackoff(),
		cooldown:   rejectCooldown,
		logger:     logger,
	}

	if refresher.mint == nil && refresher.monitoring == "" {
		return nil, ErrNoCredential
	}

	return refresher, nil
}

// monitoringToken returns the legacy credential. CRUSOE_AUTH_TOKEN is the v1
// name, and the only one that cwa-manager sees on a hypervisor-provisioned VM.
func monitoringToken() string {
	if token := strings.TrimSpace(os.Getenv(EnvMonitoringToken)); token != "" {
		return token
	}

	return strings.TrimSpace(os.Getenv(EnvAuthToken))
}

// mintFromEnv returns the OAuth2 exchange when all four client keys are set.
func mintFromEnv(logger *slog.Logger) mintFunc {
	clientID := os.Getenv(EnvClientID)
	clientSecret := os.Getenv(EnvClientSecret)
	tokenURL := os.Getenv(EnvTokenURL)
	audience := os.Getenv(EnvAudience)

	switch {
	case clientID != "" && clientSecret != "" && tokenURL != "" && audience != "":
		return newMinter(clientID, clientSecret, tokenURL, audience)
	case clientID != "" || clientSecret != "" || tokenURL != "" || audience != "":
		logger.Warn("partial service account credentials; using the monitoring token")
	}

	return nil
}

// Init resolves the first credential and writes it to the credential file
// before the caller writes the Vector config that references it. When the client
// keys are set and the mint fails, it retries with backoff, then falls back to
// the monitoring token. A mint failure with no fallback configured is fatal.
func (r *Refresher) Init(ctx context.Context) error {
	if r.mint != nil {
		minted, err := r.mintWithRetry(ctx)
		if err == nil {
			return r.accept(minted, SourceServiceAccount)
		}

		r.logger.Warn("minting service account token failed; falling back to the monitoring token",
			"error", err)

		if r.monitoring == "" {
			return fmt.Errorf("minting service account token: %w", err)
		}
	}

	return r.accept(token{value: r.monitoring}, SourceMonitoringToken)
}

// mintWithRetry mints once, then once more per backoff entry, and returns the
// last error when every attempt fails or ctx ends.
func (r *Refresher) mintWithRetry(ctx context.Context) (token, error) {
	var err error

	for attempt := 0; attempt <= len(r.backoff); attempt++ {
		if attempt > 0 {
			r.logger.Warn("minting service account token failed; retrying",
				"error", err, "retry_in", r.backoff[attempt-1])

			select {
			case <-ctx.Done():
				return token{}, err
			case <-time.After(r.backoff[attempt-1]):
			}
		}

		var minted token
		if minted, _, err = r.mintOnce(ctx); err == nil {
			return minted, nil
		}
	}

	return token{}, err
}

// mintOnce mints one token and returns the gen it started under. A token that
// expires before the next retry is rejected, so a cached token never goes stale
// in the window between mints.
func (r *Refresher) mintOnce(ctx context.Context) (token, uint64, error) {
	r.mu.RLock()
	gen := r.gen
	r.mu.RUnlock()

	mintCtx, cancel := context.WithTimeout(ctx, mintTimeout)
	minted, err := r.mint(mintCtx)
	cancel()

	if err != nil {
		return token{}, gen, err
	}

	if !minted.expiry.After(time.Now().Add(r.retry)) {
		return token{}, gen, fmt.Errorf("%w: in %s", errShortExpiry, time.Until(minted.expiry).Round(time.Second))
	}

	return minted, gen, nil
}

// Run refreshes the service account token until ctx is cancelled. It replaces
// the cached token only after a successful mint, and retries every retry delay
// when the mint fails. When the current token cannot cover one more retry, it
// accepts the monitoring token once and keeps retrying. Reject pauses minting
// for a cooldown after a refusal.
func (r *Refresher) Run(ctx context.Context) {
	if r.mint == nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.nextWait()):
		}

		if r.inCooldown() {
			continue
		}

		minted, gen, err := r.mintOnce(ctx)
		if err != nil {
			r.logger.Warn("refreshing service account token failed", "error", err, "retry_in", r.retry)

			if r.shouldFallBack() {
				if acceptErr := r.accept(token{value: r.monitoring}, SourceMonitoringToken); acceptErr != nil {
					r.logger.Error("writing the fallback credential failed", "error", acceptErr)
				}
			}

			continue
		}

		if err := r.acceptIfCurrent(minted, SourceServiceAccount, gen); err != nil {
			r.logger.Error("writing the service account token failed", "error", err)
		}
	}
}

// Token returns the credential to send on the next request.
func (r *Refresher) Token() string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.value
}

// Source reports which credential Token returns.
func (r *Refresher) Source() Source {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.source
}

// SetReload sets the callback that runs after every credential write. Call it
// before Run starts.
func (r *Refresher) SetReload(reload func()) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reload = reload
}

// acceptLocked writes tok and makes it the active credential. The caller holds
// mu. It bumps gen, so a mint that started earlier cannot install its token.
func (r *Refresher) acceptLocked(tok token, source Source) error {
	if r.tokenPath != "" {
		if err := writeTokenFile(r.tokenPath, tok.value); err != nil {
			return err
		}
	}

	r.value = tok.value
	r.source = source
	r.expiry = tok.expiry
	r.gen++

	return nil
}

// accept writes tok, then reloads Vector. The file write and the state update
// share one lock, so the file and memory always hold the same token.
func (r *Refresher) accept(tok token, source Source) error {
	r.mu.Lock()
	err := r.acceptLocked(tok, source)
	reload := r.reload
	r.mu.Unlock()

	if err != nil {
		return err
	}

	if reload != nil {
		reload()
	}

	return nil
}

// acceptIfCurrent writes tok only when gen still matches. A Reject during the
// mint bumps gen, so the refused token cannot replace the fallback.
func (r *Refresher) acceptIfCurrent(tok token, source Source, gen uint64) error {
	r.mu.Lock()
	if gen != r.gen {
		r.mu.Unlock()

		return nil
	}

	err := r.acceptLocked(tok, source)
	reload := r.reload
	r.mu.Unlock()

	if err != nil {
		return err
	}

	if reload != nil {
		reload()
	}

	return nil
}

func (r *Refresher) nextWait() time.Duration {
	r.mu.RLock()
	source, expiry := r.source, r.expiry
	r.mu.RUnlock()

	if source != SourceServiceAccount || expiry.IsZero() {
		return r.retry
	}

	wait := time.Until(expiry.Add(-r.margin))
	if wait < r.retry {
		return r.retry
	}

	return wait
}

// Reject reports that the downstream refused the current credential. When a
// monitoring token is configured, it swaps to that token and pauses minting for
// the cooldown. A coordinator that refuses every minted token then does not
// force a Vector reload on each retry. Safe to call from any goroutine.
func (r *Refresher) Reject() {
	r.mu.Lock()
	if r.source != SourceServiceAccount || r.monitoring == "" {
		r.mu.Unlock()

		return
	}

	err := r.acceptLocked(token{value: r.monitoring}, SourceMonitoringToken)
	if err == nil {
		r.rejectedAt = time.Now()
	}
	reload := r.reload
	r.mu.Unlock()

	if err != nil {
		r.logger.Error("writing the fallback credential failed", "error", err)

		return
	}

	if reload != nil {
		reload()
	}

	r.logger.Warn("the coordinator refused a request with the service account token; using the monitoring token",
		"retry_in", r.cooldown)
}

func (r *Refresher) inCooldown() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return !r.rejectedAt.IsZero() && time.Since(r.rejectedAt) < r.cooldown
}

// shouldFallBack reports whether a failed refresh must swap to the monitoring
// token: the service account token can no longer cover one more retry. It
// compares the expiry against the retry interval, not the refresh margin.
// nextWait fires at expiry-margin, so the margin would report "cannot cover a
// retry" at the first failed refresh. The source check accepts a single
// fallback, not one per retry.
func (r *Refresher) shouldFallBack() bool {
	r.mu.RLock()
	source, expiry, monitoring := r.source, r.expiry, r.monitoring
	r.mu.RUnlock()

	return monitoring != "" && source == SourceServiceAccount && time.Now().Add(r.retry).After(expiry)
}

func writeTokenFile(path, value string) error {
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return fmt.Errorf("creating credential directory: %w", err)
	}

	if err := atomicfile.Write(path, []byte(value), filePerm); err != nil {
		return fmt.Errorf("writing credential file: %w", err)
	}

	return nil
}

// newMinter builds the OAuth2 client_credentials exchange with the Crusoe auth
// SDK. The SDK sets the default token URL and audience. It rejects a token URL
// that is not https. It sends the audience parameter that Hydra needs on each
// token request.
//
// Each mint builds a new config. The SDK token source stores a token until the
// token expires. This refresher must mint a token at its refresh margin. It
// must not use a cached token.
func newMinter(clientID, clientSecret, tokenURL, audience string) mintFunc {
	return func(ctx context.Context) (token, error) {
		cfg, err := clientauth.NewClientSecretConfig(ctx, clientID, clientSecret, tokenURL, audience)
		if err != nil {
			return token{}, fmt.Errorf("building the service account auth config: %w", err)
		}

		transport, ok := cfg.HTTPClient.Transport.(*oauth2.Transport)
		if !ok {
			return token{}, errNoTokenSource
		}

		minted, err := transport.Source.Token()
		if err != nil {
			return token{}, fmt.Errorf("fetching service account token: %w", err)
		}

		if minted.AccessToken == "" {
			return token{}, errNoAccessToken
		}

		expiry := minted.Expiry
		if expiry.IsZero() {
			expiry = jwtExpiry(minted.AccessToken)
		}

		if expiry.IsZero() {
			return token{}, errNoExpiry
		}

		return token{value: minted.AccessToken, expiry: expiry}, nil
	}
}

// jwtExpiry fills in an absent expires_in. It does not verify the signature:
// the token endpoint is trusted and TLS-protected.
func jwtExpiry(raw string) time.Time {
	parts := strings.Split(raw, ".")
	if len(parts) != jwtParts {
		return time.Time{}
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}

	var claims struct {
		Exp int64 `json:"exp"`
	}

	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}
	}

	return time.Unix(claims.Exp, 0)
}

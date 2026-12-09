package credential

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func mintedToken(t *testing.T, value string) string {
	t.Helper()

	payload, err := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)

	return value + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestNew_NoCredential(t *testing.T) {
	refresher, err := New(testLogger(), "")
	require.ErrorIs(t, err, ErrNoCredential)
	assert.Nil(t, refresher)
}

func TestNew_MonitoringTokenOnly(t *testing.T) {
	t.Setenv(EnvMonitoringToken, "legacy")

	refresher, err := New(testLogger(), "")
	require.NoError(t, err)
	assert.Nil(t, refresher.mint)
	assert.Equal(t, "legacy", refresher.monitoring)
}

// A hypervisor-provisioned VM carries the v1 name only, so the manager must
// still resolve a credential there.
func TestNew_AuthTokenFallback(t *testing.T) {
	t.Setenv(EnvAuthToken, "v1-legacy")

	refresher, err := New(testLogger(), "")
	require.NoError(t, err)
	assert.Equal(t, "v1-legacy", refresher.monitoring)

	t.Setenv(EnvMonitoringToken, "v2-legacy")

	refresher, err = New(testLogger(), "")
	require.NoError(t, err)
	assert.Equal(t, "v2-legacy", refresher.monitoring, "the v2 name wins when both are set")
}

func TestNew_PartialServiceAccountFallsBack(t *testing.T) {
	t.Setenv(EnvClientID, "client")
	t.Setenv(EnvMonitoringToken, "legacy")

	refresher, err := New(testLogger(), "")
	require.NoError(t, err)
	assert.Nil(t, refresher.mint, "partial keys must not mint")
}

func TestNew_FullServiceAccount(t *testing.T) {
	t.Setenv(EnvClientID, "client")
	t.Setenv(EnvClientSecret, "secret")
	t.Setenv(EnvTokenURL, "https://auth.example/token")
	t.Setenv(EnvAudience, "https://api.example")

	refresher, err := New(testLogger(), "")
	require.NoError(t, err)
	assert.NotNil(t, refresher.mint)
}

func TestNew_ServiceAccountKeepsMonitoringFallback(t *testing.T) {
	t.Setenv(EnvClientID, "client")
	t.Setenv(EnvClientSecret, "secret")
	t.Setenv(EnvTokenURL, "https://auth.example/token")
	t.Setenv(EnvAudience, "https://api.example")
	t.Setenv(EnvMonitoringToken, "legacy")

	refresher, err := New(testLogger(), "")
	require.NoError(t, err)
	assert.NotNil(t, refresher.mint, "full keys must build a minter without a flag")
	assert.Equal(t, "legacy", refresher.monitoring, "a monitoring token stays configured as the fallback")
}

func TestInit_WritesCredentialAndReloads(t *testing.T) {
	t.Setenv(EnvMonitoringToken, "legacy")

	path := filepath.Join(t.TempDir(), "secrets", "token")
	var reloads atomic.Int32

	refresher, err := New(testLogger(), path)
	require.NoError(t, err)
	refresher.SetReload(func() { reloads.Add(1) })
	require.NoError(t, refresher.Init(t.Context()))

	assert.Equal(t, "legacy", refresher.Token())
	assert.Equal(t, SourceMonitoringToken, refresher.Source())
	assert.EqualValues(t, 1, reloads.Load())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "legacy", string(data))
}

func TestInit_ServiceAccountMintFailureFallsBack(t *testing.T) {
	refresher := &Refresher{
		monitoring: "legacy",
		mint: func(context.Context) (token, error) {
			return token{}, errors.New("boom")
		},
		margin: time.Minute,
		retry:  time.Second,
		logger: testLogger(),
	}

	require.NoError(t, refresher.Init(t.Context()))
	assert.Equal(t, "legacy", refresher.Token())
	assert.Equal(t, SourceMonitoringToken, refresher.Source())
}

func TestInit_ServiceAccountMintFailureWithoutFallbackIsFatal(t *testing.T) {
	refresher := &Refresher{
		mint: func(context.Context) (token, error) {
			return token{}, errors.New("boom")
		},
		margin: time.Minute,
		retry:  time.Second,
		logger: testLogger(),
	}

	require.Error(t, refresher.Init(t.Context()))
	assert.Empty(t, refresher.Token())
}

// A transient token endpoint failure must not restart the process before the
// Vector config exists, so Init retries with backoff.
func TestInit_RetriesTheMint(t *testing.T) {
	calls := 0

	refresher := &Refresher{
		mint: func(context.Context) (token, error) {
			calls++
			if calls == 1 {
				return token{}, errors.New("boom")
			}

			return token{value: "minted", expiry: time.Now().Add(time.Hour)}, nil
		},
		margin:  time.Minute,
		retry:   time.Second,
		backoff: []time.Duration{0},
		logger:  testLogger(),
	}

	require.NoError(t, refresher.Init(t.Context()))
	assert.Equal(t, "minted", refresher.Token())
	assert.Equal(t, SourceServiceAccount, refresher.Source())
	assert.Equal(t, 2, calls)
}

func TestInit_RetriesAreBounded(t *testing.T) {
	calls := 0

	refresher := &Refresher{
		monitoring: "legacy",
		mint: func(context.Context) (token, error) {
			calls++

			return token{}, errors.New("boom")
		},
		margin:  time.Minute,
		retry:   time.Second,
		backoff: []time.Duration{0, 0},
		logger:  testLogger(),
	}

	require.NoError(t, refresher.Init(t.Context()))
	assert.Equal(t, SourceMonitoringToken, refresher.Source())
	assert.Equal(t, 3, calls, "one attempt plus one per backoff entry")
}

func TestMinter_SendsClientCredentialsWithAudience(t *testing.T) {
	var gotAudience, gotGrant string
	var mints atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mints.Add(1)

		clientID, clientSecret, ok := req.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "client", clientID)
		assert.Equal(t, "secret", clientSecret)

		require.NoError(t, req.ParseForm())
		gotAudience = req.PostForm.Get("audience")
		gotGrant = req.PostForm.Get("grant_type")

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + mintedToken(t, "tok") + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	mint := newMinter("client", "secret", srv.URL, "https://api.example")
	minted, err := mint(testContext(t, srv))
	require.NoError(t, err)

	// A second mint must exchange again. The refresher mints at its own margin,
	// so the SDK must not return a cached token.
	_, err = mint(testContext(t, srv))
	require.NoError(t, err)
	assert.EqualValues(t, 2, mints.Load(), "every mint must reach the token endpoint")

	assert.Equal(t, "client_credentials", gotGrant)
	assert.Equal(t, "https://api.example", gotAudience)
	assert.NotEmpty(t, minted.value)
	assert.WithinDuration(t, time.Now().Add(time.Hour), minted.expiry, 2*time.Second)
}

func TestMinter_UsesJWTExpWhenExpiresInMissing(t *testing.T) {
	expiry := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	payload, err := json.Marshal(map[string]any{"exp": expiry.Unix()})
	require.NoError(t, err)
	jwt := "tok." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + jwt + `","token_type":"Bearer"}`))
	}))
	defer srv.Close()

	mint := newMinter("client", "secret", srv.URL, "aud")
	minted, err := mint(testContext(t, srv))
	require.NoError(t, err)
	assert.Equal(t, expiry, minted.expiry)
}

// testContext lets the auth SDK trust the test server certificate. It sets the
// oauth2.HTTPClient context value, which the SDK uses for the token request.
func testContext(t *testing.T, srv *httptest.Server) context.Context {
	t.Helper()

	return context.WithValue(t.Context(), oauth2.HTTPClient, srv.Client())
}

func TestRun_RefreshesBeforeExpiry(t *testing.T) {
	var mints atomic.Int32

	refresher := &Refresher{
		mint: func(context.Context) (token, error) {
			mints.Add(1)

			return token{value: "new", expiry: time.Now().Add(10 * time.Millisecond)}, nil
		},
		margin: 5 * time.Millisecond,
		retry:  time.Millisecond,
		logger: testLogger(),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go refresher.Run(ctx)

	require.Eventually(t, func() bool { return mints.Load() >= 2 }, time.Second, 5*time.Millisecond)
	assert.Equal(t, "new", refresher.Token())
	assert.Equal(t, SourceServiceAccount, refresher.Source())
}

// A refused service account token is swapped for the monitoring token, which is
// how Vector gets a credential the coordinator accepts. Vector re-reads it on
// the reload this triggers.
func TestReject_SwapsToMonitoring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "token")
	var reloads atomic.Int32

	r := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		expiry:     time.Now().Add(time.Hour),
		monitoring: "legacy",
		tokenPath:  path,
		cooldown:   time.Minute,
		reload:     func() { reloads.Add(1) },
		logger:     testLogger(),
	}

	r.Reject()

	assert.Equal(t, "legacy", r.Token())
	assert.Equal(t, SourceMonitoringToken, r.Source())
	assert.True(t, r.inCooldown(), "a refusal must pause minting")
	assert.EqualValues(t, 1, reloads.Load())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "legacy", string(data), "Vector reads the fallback from the file")
}

// TestRun_DropsTokenMintedBeforeReject proves that a mint which finishes after a
// refusal cannot replace the monitoring token.
func TestRun_DropsTokenMintedBeforeReject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "token")
	mintStarted := make(chan struct{})
	mintRelease := make(chan struct{})

	r := &Refresher{
		value:      "sa-old",
		source:     SourceServiceAccount,
		expiry:     time.Now().Add(time.Hour),
		monitoring: "legacy",
		tokenPath:  path,
		margin:     2 * time.Hour,
		retry:      time.Millisecond,
		cooldown:   time.Minute,
		logger:     testLogger(),
		mint: func(context.Context) (token, error) {
			close(mintStarted)
			<-mintRelease

			return token{value: "sa-new", expiry: time.Now().Add(time.Hour)}, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go r.Run(ctx)

	<-mintStarted
	r.Reject()
	close(mintRelease)

	require.Never(t, func() bool { return r.Source() != SourceMonitoringToken },
		200*time.Millisecond, time.Millisecond, "the refused token must not replace the fallback")
	assert.Equal(t, "legacy", r.Token())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "legacy", string(data), "the refused token must not reach the file")
}

func TestReject_IsAcceptedOnce(t *testing.T) {
	var reloads atomic.Int32

	r := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		monitoring: "legacy",
		cooldown:   time.Minute,
		reload:     func() { reloads.Add(1) },
		logger:     testLogger(),
	}

	r.Reject()
	r.Reject()

	assert.EqualValues(t, 1, reloads.Load(), "a second refusal must not reload again")
}

func TestReject_WithoutMonitoringKeepsToken(t *testing.T) {
	r := &Refresher{
		value:    "sa",
		source:   SourceServiceAccount,
		expiry:   time.Now().Add(time.Hour),
		cooldown: time.Minute,
		logger:   testLogger(),
	}

	r.Reject()

	assert.Equal(t, "sa", r.Token(), "no fallback configured: keep the current credential")
	assert.Equal(t, SourceServiceAccount, r.Source())
	assert.False(t, r.inCooldown(), "nothing was swapped, so minting keeps retrying")
}

func TestInCooldown(t *testing.T) {
	r := &Refresher{cooldown: time.Minute}
	assert.False(t, r.inCooldown(), "no refusal yet")

	r.rejectedAt = time.Now()
	assert.True(t, r.inCooldown())

	r.rejectedAt = time.Now().Add(-2 * time.Minute)
	assert.False(t, r.inCooldown(), "the cooldown expires")
}

// A coordinator that refuses minted tokens must not cause a mint and a Vector
// reload every retry.
func TestRun_DoesNotMintDuringCooldown(t *testing.T) {
	var mints atomic.Int32

	r := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		expiry:     time.Now().Add(50 * time.Millisecond),
		monitoring: "legacy",
		rejectedAt: time.Now(),
		cooldown:   time.Minute,
		margin:     time.Millisecond,
		retry:      time.Millisecond,
		mint: func(context.Context) (token, error) {
			mints.Add(1)

			return token{value: "new", expiry: time.Now().Add(time.Hour)}, nil
		},
		logger: testLogger(),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go r.Run(ctx)

	require.Never(t, func() bool { return mints.Load() > 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"minting must pause while the coordinator refuses minted tokens")
}

// shouldFallBack compares the expiry against the retry interval, not the
// refresh margin. Using the margin would report "cannot cover a retry" at the
// first failed refresh, because nextWait fires at expiry-margin.
func TestShouldFallBack(t *testing.T) {
	serviceAccount := func(left time.Duration, monitoring string) *Refresher {
		return &Refresher{
			source:     SourceServiceAccount,
			expiry:     time.Now().Add(left),
			monitoring: monitoring,
			margin:     time.Minute,
			retry:      10 * time.Millisecond,
			logger:     testLogger(),
		}
	}

	assert.False(t, serviceAccount(100*time.Millisecond, "legacy").shouldFallBack(),
		"a token that covers the next retry must not fall back")
	assert.True(t, serviceAccount(5*time.Millisecond, "legacy").shouldFallBack(),
		"a token that cannot cover the next retry must fall back")
	assert.False(t, serviceAccount(5*time.Millisecond, "").shouldFallBack(),
		"no monitoring token means no fallback")

	fallback := &Refresher{
		source:     SourceMonitoringToken,
		monitoring: "legacy",
		retry:      time.Millisecond,
	}
	assert.False(t, fallback.shouldFallBack(), "the fallback is accepted once, not per retry")
}

func TestRun_FailedRefreshKeepsUsableToken(t *testing.T) {
	var attempts atomic.Int32

	refresher := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		expiry:     time.Now().Add(200 * time.Millisecond),
		monitoring: "legacy",
		mint: func(context.Context) (token, error) {
			attempts.Add(1)

			return token{}, errors.New("boom")
		},
		margin: 50 * time.Millisecond,
		retry:  time.Millisecond,
		logger: testLogger(),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go refresher.Run(ctx)

	require.Eventually(t, func() bool { return attempts.Load() >= 1 }, time.Second, time.Millisecond)
	assert.Equal(t, "sa", refresher.Token(), "a usable token survives a failed mint")
	assert.Equal(t, SourceServiceAccount, refresher.Source(), "a usable token must not fall back")
}

// The fallback is accepted once, not on every failed retry, so Vector is not
// reloaded on a fixed interval for the length of a token-endpoint outage.
func TestRun_FallsBackOnce(t *testing.T) {
	var reloads atomic.Int32

	refresher := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		expiry:     time.Now(),
		monitoring: "legacy",
		mint: func(context.Context) (token, error) {
			return token{}, errors.New("boom")
		},
		reload: func() { reloads.Add(1) },
		margin: time.Millisecond,
		retry:  time.Millisecond,
		logger: testLogger(),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go refresher.Run(ctx)

	require.Eventually(t, func() bool { return reloads.Load() >= 1 }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return reloads.Load() > 1 }, 50*time.Millisecond, time.Millisecond,
		"the fallback is accepted once, not on every retry")
	assert.Equal(t, SourceMonitoringToken, refresher.Source())
}

func TestRun_FallsBackWhenTokenUnusable(t *testing.T) {
	refresher := &Refresher{
		value:      "sa",
		source:     SourceServiceAccount,
		expiry:     time.Now(),
		monitoring: "legacy",
		mint: func(context.Context) (token, error) {
			return token{}, errors.New("boom")
		},
		margin: time.Millisecond,
		retry:  time.Millisecond,
		logger: testLogger(),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go refresher.Run(ctx)

	require.Eventually(t, func() bool { return refresher.Source() == SourceMonitoringToken }, time.Second, time.Millisecond)
	assert.Equal(t, "legacy", refresher.Token())
}

// accept publishes the credential only after the file write succeeds, so the
// agent and Vector never hold different tokens.
func TestAccept_FailedWriteKeepsCachedCredential(t *testing.T) {
	// A regular file in place of the directory makes the write fail.
	blocked := filepath.Join(t.TempDir(), "secrets")
	require.NoError(t, os.WriteFile(blocked, []byte("x"), 0o600))

	refresher := &Refresher{
		value:     "old",
		source:    SourceMonitoringToken,
		tokenPath: filepath.Join(blocked, "token"),
		logger:    testLogger(),
	}

	err := refresher.accept(token{value: "new", expiry: time.Now().Add(time.Hour)}, SourceServiceAccount)
	require.Error(t, err)
	assert.Equal(t, "old", refresher.Token(), "a failed write must not publish the new credential")
	assert.Equal(t, SourceMonitoringToken, refresher.Source())
}

func TestJWTExpiry(t *testing.T) {
	assert.True(t, jwtExpiry("not-a-jwt").IsZero())

	payload, err := json.Marshal(map[string]any{"exp": int64(1700000000)})
	require.NoError(t, err)

	got := jwtExpiry("a." + base64.RawURLEncoding.EncodeToString(payload) + ".c")
	assert.Equal(t, time.Unix(1700000000, 0), got)
}

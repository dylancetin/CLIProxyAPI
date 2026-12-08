package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type claudeQuotaProbeRateLimitError struct {
	retryAfter *time.Duration
}

func (e claudeQuotaProbeRateLimitError) Error() string              { return "rate limited" }
func (e claudeQuotaProbeRateLimitError) StatusCode() int            { return http.StatusTooManyRequests }
func (e claudeQuotaProbeRateLimitError) RetryAfter() *time.Duration { return e.retryAfter }
func (e claudeQuotaProbeRateLimitError) IsCredentialScoped() bool   { return true }

// newClaudeQuotaProbeTestManager registers one Claude credential and records a
// credential-scoped 429 that arms a 2h credential_quota cooldown.
func newClaudeQuotaProbeTestManager(t *testing.T, provider, authID string, attrs map[string]string, credentialScope bool) (*Manager, *issue7737VerifyExecutor) {
	t.Helper()
	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue7737VerifyExecutor{id: provider}
	m.RegisterExecutor(exec)
	registerIssue8553ClaudeModels(t, authID, "claude-test", "claude-haiku-probe")
	if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: provider, Attributes: attrs}); errReg != nil {
		t.Fatalf("Register: %v", errReg)
	}
	retry := 2 * time.Hour
	m.MarkResult(ctx, Result{
		AuthID:          authID,
		Provider:        provider,
		Model:           "claude-test",
		Success:         false,
		Error:           &Error{Code: "rate_limit_error", Message: "rate limited", HTTPStatus: http.StatusTooManyRequests},
		RetryAfter:      &retry,
		CredentialScope: credentialScope,
		ExecutionSeq:    m.nextExecutionSeq(),
	})
	return m, exec
}

// runClaudeQuotaProbePasses runs the pass that starts a cooldown's probe clock
// at t0 and the pass one interval later that may send the first probe.
func runClaudeQuotaProbePasses(ctx context.Context, m *Manager, t0 time.Time) {
	m.runClaudeQuotaProbePass(ctx, t0).Wait()
	m.runClaudeQuotaProbePass(ctx, t0.Add(m.claudeQuotaProbeInterval())).Wait()
}

func TestClaimClaudeQuotaProbe_ThrottlesPerCredential(t *testing.T) {
	m := NewManager(nil, nil, nil)
	base := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute

	// The first sighting only starts the clock.
	if m.claimClaudeQuotaProbe("a", base, interval) {
		t.Fatal("first claim must only start the clock")
	}
	if m.claimClaudeQuotaProbe("a", base.Add(interval-time.Second), interval) {
		t.Fatal("claim must fail before the interval elapses")
	}
	if !m.claimClaudeQuotaProbe("a", base.Add(interval), interval) {
		t.Fatal("claim should succeed once the interval elapses")
	}
	// In flight: no second claim even after another interval.
	if m.claimClaudeQuotaProbe("a", base.Add(2*interval), interval) {
		t.Fatal("claim must fail while a probe is in flight")
	}
	m.finishClaudeQuotaProbe("a")
	if m.claimClaudeQuotaProbe("a", base.Add(2*interval-time.Second), interval) {
		t.Fatal("claim must fail before the interval since the last probe elapses")
	}
	if !m.claimClaudeQuotaProbe("a", base.Add(2*interval), interval) {
		t.Fatal("claim should succeed one interval after the last probe")
	}
	if m.claimClaudeQuotaProbe("b", base.Add(2*interval), interval) {
		t.Fatal("claims are per credential")
	}
	if m.claimClaudeQuotaProbe("c", base, 0) {
		t.Fatal("claim must fail when probing is disabled")
	}
}

func TestClaudeQuotaProbe_SuccessReleasesCredentialQuota(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	authID := "claude-quota-probe-release"
	m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, true)

	// An ordinary client success dispatched after the cooldown must not clear it.
	m.MarkResult(ctx, Result{
		AuthID:            authID,
		Provider:          "claude",
		Model:             "claude-test",
		Success:           true,
		CompletedResponse: true,
		ExecutionSeq:      m.nextExecutionSeq(),
	})
	before, _ := m.GetByID(authID)
	if !before.Quota.Exceeded || before.Quota.Reason != "credential_quota" {
		t.Fatalf("ordinary success cleared credential_quota: %+v", before.Quota)
	}
	if blocked, _, _ := isAuthBlockedForModel(before, "claude-test", time.Now()); !blocked {
		t.Fatal("expected credential blocked before probe")
	}

	// No probe right after the upstream 429; the first one follows an interval later.
	now := time.Now()
	m.runClaudeQuotaProbePass(ctx, now).Wait()
	if got := exec.streamCalls.Load(); got != 0 {
		t.Fatalf("probe stream calls right after the 429 = %d, want 0", got)
	}
	m.runClaudeQuotaProbePass(ctx, now.Add(m.claudeQuotaProbeInterval())).Wait()

	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls = %d, want 1", got)
	}
	exec.mu.Lock()
	probedModel := exec.lastModel
	exec.mu.Unlock()
	// The model that tripped the cooldown is probed, not the cheaper sibling
	// that only inherited it.
	if probedModel != "claude-test" {
		t.Fatalf("probe model = %q, want claude-test", probedModel)
	}
	after, _ := m.GetByID(authID)
	if after.Quota.Exceeded || after.Quota.Reason == "credential_quota" {
		t.Fatalf("expected credential_quota released by probe, got %+v", after.Quota)
	}
	for _, model := range []string{"claude-test", "claude-haiku-probe"} {
		if blocked, reason, next := isAuthBlockedForModel(after, model, time.Now()); blocked {
			t.Fatalf("model %q still blocked after probe: reason=%v next=%v", model, reason, next)
		}
		picked, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked == nil || picked.ID != authID {
			t.Fatalf("pickNext(%q) after probe = (%v, %v), want %q", model, picked, errPick, authID)
		}
	}

	// No longer eligible: a later pass sends nothing.
	m.runClaudeQuotaProbePass(ctx, time.Now().Add(time.Hour)).Wait()
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls after release = %d, want 1", got)
	}
}

func TestClaudeQuotaProbe_RateLimitedProbeRearmsCooldown(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	authID := "claude-quota-probe-rearm"
	m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, true)
	retry := 4 * time.Hour
	exec.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		return nil, claudeQuotaProbeRateLimitError{retryAfter: &retry}
	}

	interval := internalconfig.ClaudeConfig{}.QuotaProbeInterval()
	runClaudeQuotaProbePasses(ctx, m, time.Now())
	start := time.Now()

	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls = %d, want 1", got)
	}
	after, _ := m.GetByID(authID)
	if !after.Quota.Exceeded || after.Quota.Reason != "credential_quota" {
		t.Fatalf("expected credential_quota retained after 429 probe, got %+v", after.Quota)
	}
	if !after.Quota.NextRecoverAt.After(start.Add(3 * time.Hour)) {
		t.Fatalf("expected cooldown re-armed from probe RetryAfter (~4h), got %v", after.Quota.NextRecoverAt.Sub(start))
	}
	if blocked, _, _ := isAuthBlockedForModel(after, "claude-test", time.Now()); !blocked {
		t.Fatal("expected credential still blocked after 429 probe")
	}

	// Throttled within the interval, probed again once it elapses.
	m.runClaudeQuotaProbePass(ctx, start.Add(interval-2*time.Second)).Wait()
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls within interval = %d, want 1", got)
	}
	m.runClaudeQuotaProbePass(ctx, start.Add(2*interval)).Wait()
	if got := exec.streamCalls.Load(); got != 2 {
		t.Fatalf("probe stream calls after interval = %d, want 2", got)
	}
}

func TestClaudeQuotaProbe_SkipsIneligibleCredentials(t *testing.T) {
	ctx := WithSkipPersist(context.Background())

	t.Run("cooling disabled", func(t *testing.T) {
		authID := "claude-quota-probe-cooling-disabled"
		m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, true)
		m.mu.Lock()
		if m.auths[authID].Metadata == nil {
			m.auths[authID].Metadata = map[string]any{}
		}
		m.auths[authID].Metadata["disable_cooling"] = true
		m.mu.Unlock()
		runClaudeQuotaProbePasses(ctx, m, time.Now())
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})

	t.Run("model-level cooldown only", func(t *testing.T) {
		authID := "claude-quota-probe-model-level"
		m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, false)
		auth, _ := m.GetByID(authID)
		if auth.Quota.Reason == "credential_quota" {
			t.Fatalf("expected no credential_quota for model-scoped 429, got %+v", auth.Quota)
		}
		runClaudeQuotaProbePasses(ctx, m, time.Now())
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})

	t.Run("probing disabled by config", func(t *testing.T) {
		for _, seconds := range []int{0, -1} {
			authID := "claude-quota-probe-disabled-" + strconv.Itoa(seconds)
			m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, true)
			cfg := &internalconfig.Config{}
			cfg.Claude.QuotaProbeIntervalSeconds = &seconds
			m.SetConfig(cfg)
			if auth, _ := m.GetByID(authID); auth.Quota.Reason != "credential_quota" {
				t.Fatalf("expected credential_quota retained, got %+v", auth.Quota)
			}
			m.runClaudeQuotaProbePass(ctx, time.Now()).Wait()
			m.runClaudeQuotaProbePass(ctx, time.Now().Add(internalconfig.ClaudeConfig{}.QuotaProbeInterval())).Wait()
			if got := exec.streamCalls.Load(); got != 0 {
				t.Fatalf("interval %d: probe stream calls = %d, want 0", seconds, got)
			}
		}
	})

	t.Run("non-claude provider", func(t *testing.T) {
		authID := "codex-quota-probe-skip"
		m, exec := newClaudeQuotaProbeTestManager(t, "codex", authID, nil, true)
		auth, _ := m.GetByID(authID)
		if auth.Quota.Reason != "credential_quota" {
			t.Fatalf("expected credential_quota on codex credential, got %+v", auth.Quota)
		}
		runClaudeQuotaProbePasses(ctx, m, time.Now())
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})

	t.Run("claude api key credential", func(t *testing.T) {
		authID := "claude-quota-probe-apikey"
		m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, map[string]string{AttributeAPIKey: "sk-test"}, true)
		if auth, _ := m.GetByID(authID); auth.Quota.Reason != "credential_quota" {
			t.Fatalf("expected credential_quota on api key credential, got %+v", auth.Quota)
		}
		runClaudeQuotaProbePasses(ctx, m, time.Now())
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})

	t.Run("natural recovery within one interval", func(t *testing.T) {
		authID := "claude-quota-probe-near-recovery"
		m, exec := newClaudeQuotaProbeTestManager(t, "claude", authID, nil, true)
		auth, _ := m.GetByID(authID)
		interval := internalconfig.ClaudeConfig{}.QuotaProbeInterval()
		// The clock starts while recovery is still two intervals away, but by
		// the time a probe could be sent recovery is due within one interval.
		runClaudeQuotaProbePasses(ctx, m, auth.Quota.NextRecoverAt.Add(-2*interval+time.Second))
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})
}

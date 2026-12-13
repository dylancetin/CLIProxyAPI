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

// claudeModelQuotaProbeRateLimitError is a model-scoped upstream 429, such as
// a Fable-only weekly limit while the shared windows are still allowed.
type claudeModelQuotaProbeRateLimitError struct {
	retryAfter *time.Duration
}

func (e claudeModelQuotaProbeRateLimitError) Error() string              { return "model rate limited" }
func (e claudeModelQuotaProbeRateLimitError) StatusCode() int            { return http.StatusTooManyRequests }
func (e claudeModelQuotaProbeRateLimitError) RetryAfter() *time.Duration { return e.retryAfter }
func (e claudeModelQuotaProbeRateLimitError) IsCredentialScoped() bool   { return false }

const (
	claudeModelProbeFable = "claude-fable-probe"
	claudeModelProbeOther = "claude-other-probe"
	claudeModelProbeHaiku = "claude-haiku-probe"
)

// newClaudeModelQuotaProbeTestManager registers one Claude credential without
// any cooldown; tests record model-scoped 429s with markClaudeModelQuota.
func newClaudeModelQuotaProbeTestManager(t *testing.T, authID string, attrs map[string]string) (*Manager, *issue7737VerifyExecutor) {
	t.Helper()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue7737VerifyExecutor{id: "claude"}
	m.RegisterExecutor(exec)
	registerIssue8553ClaudeModels(t, authID, claudeModelProbeFable, claudeModelProbeOther, claudeModelProbeHaiku, "claude-test")
	if _, errReg := m.Register(WithSkipPersist(context.Background()), &Auth{ID: authID, Provider: "claude", Attributes: attrs}); errReg != nil {
		t.Fatalf("Register: %v", errReg)
	}
	return m, exec
}

// markClaudeModelQuota records an upstream 429 for model; a nil retry leaves
// the conductor on its exponential backoff.
func markClaudeModelQuota(m *Manager, authID, model string, retry *time.Duration, credentialScope bool) {
	m.MarkResult(WithSkipPersist(context.Background()), Result{
		AuthID:          authID,
		Provider:        "claude",
		Model:           model,
		Success:         false,
		Error:           &Error{Code: "rate_limit_error", Message: "rate limited", HTTPStatus: http.StatusTooManyRequests},
		RetryAfter:      retry,
		CredentialScope: credentialScope,
		ExecutionSeq:    m.nextExecutionSeq(),
	})
}

func durationPtr(d time.Duration) *time.Duration { return &d }

func claudeModelQuotaProbeModels(m *Manager, authID string, now time.Time) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.claudeModelQuotaProbeModelsLocked(m.auths[authID], now, m.claudeQuotaProbeInterval())
}

func lastProbedModel(exec *issue7737VerifyExecutor) string {
	exec.mu.Lock()
	defer exec.mu.Unlock()
	return exec.lastModel
}

func TestClaudeModelQuotaProbe_Eligibility(t *testing.T) {
	ctx := WithSkipPersist(context.Background())

	t.Run("long vs short model cooldowns", func(t *testing.T) {
		authID := "claude-model-probe-eligibility"
		m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
		markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(72*time.Hour), false)
		// Longer than the probe interval but within the maximum exponential backoff.
		markClaudeModelQuota(m, authID, claudeModelProbeOther, durationPtr(10*time.Minute), false)
		// Ordinary exponential backoff.
		markClaudeModelQuota(m, authID, claudeModelProbeHaiku, nil, false)

		auth, _ := m.GetByID(authID)
		if auth.Quota.Reason == "credential_quota" {
			t.Fatalf("model-scoped 429 must not mark credential_quota: %+v", auth.Quota)
		}
		fable := existingModelState(auth, claudeModelProbeFable)
		if fable == nil || !fable.Quota.Exceeded || fable.Quota.Reason != "quota" || fable.credentialQuotaPropagated {
			t.Fatalf("unexpected fable model state: %+v", fable)
		}
		now := time.Now()
		if got := claudeModelQuotaProbeModels(m, authID, now); len(got) != 1 || got[0] != claudeModelProbeFable {
			t.Fatalf("eligible models = %v, want [%s]", got, claudeModelProbeFable)
		}
		// Natural recovery is near: nothing left to probe.
		if got := claudeModelQuotaProbeModels(m, authID, fable.Quota.NextRecoverAt.Add(-time.Minute)); len(got) != 0 {
			t.Fatalf("eligible models near recovery = %v, want none", got)
		}
		m.mu.RLock()
		credentialEligible := m.claudeQuotaProbeEligibleLocked(m.auths[authID], now, m.claudeQuotaProbeInterval())
		m.mu.RUnlock()
		if credentialEligible {
			t.Fatal("model-scoped cooldown must not be credential-eligible")
		}
		runClaudeQuotaProbePasses(ctx, m, now)
		if got := exec.streamCalls.Load(); got != 1 {
			t.Fatalf("probe stream calls = %d, want 1", got)
		}
		if got := lastProbedModel(exec); got != claudeModelProbeFable {
			t.Fatalf("probe model = %q, want %q", got, claudeModelProbeFable)
		}
	})

	t.Run("credential_quota takes precedence", func(t *testing.T) {
		authID := "claude-model-probe-precedence"
		m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
		markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(72*time.Hour), false)
		markClaudeModelQuota(m, authID, "claude-test", durationPtr(2*time.Hour), true)
		if auth, _ := m.GetByID(authID); auth.Quota.Reason != "credential_quota" {
			t.Fatalf("expected credential_quota, got %+v", auth.Quota)
		}
		now := time.Now()
		if got := claudeModelQuotaProbeModels(m, authID, now); len(got) != 0 {
			t.Fatalf("model probes during credential_quota = %v, want none", got)
		}
		runClaudeQuotaProbePasses(ctx, m, now)
		if got := exec.streamCalls.Load(); got != 1 {
			t.Fatalf("probe stream calls = %d, want 1", got)
		}
		if got := lastProbedModel(exec); got != "claude-test" {
			t.Fatalf("probe model = %q, want the credential_quota tripping model claude-test", got)
		}
		after, _ := m.GetByID(authID)
		if after.Quota.Reason == "credential_quota" {
			t.Fatalf("expected credential_quota released, got %+v", after.Quota)
		}
		// The independent Fable cooldown survives the release and is probed next.
		if blocked, _, _ := isAuthBlockedForModel(after, claudeModelProbeFable, time.Now()); !blocked {
			t.Fatal("expected the independent fable cooldown to survive the credential release")
		}
		m.runClaudeQuotaProbePass(ctx, now.Add(2*m.claudeQuotaProbeInterval())).Wait()
		if got := exec.streamCalls.Load(); got != 2 {
			t.Fatalf("probe stream calls = %d, want 2", got)
		}
		if got := lastProbedModel(exec); got != claudeModelProbeFable {
			t.Fatalf("probe model = %q, want %q", got, claudeModelProbeFable)
		}
	})

	t.Run("api key credential", func(t *testing.T) {
		authID := "claude-model-probe-apikey"
		m, exec := newClaudeModelQuotaProbeTestManager(t, authID, map[string]string{AttributeAPIKey: "sk-test"})
		markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(72*time.Hour), false)
		if auth, _ := m.GetByID(authID); !existingModelState(auth, claudeModelProbeFable).Quota.Exceeded {
			t.Fatal("expected fable quota cooldown on api key credential")
		}
		if got := claudeModelQuotaProbeModels(m, authID, time.Now()); len(got) != 0 {
			t.Fatalf("eligible models = %v, want none", got)
		}
		runClaudeQuotaProbePasses(ctx, m, time.Now())
		if got := exec.streamCalls.Load(); got != 0 {
			t.Fatalf("probe stream calls = %d, want 0", got)
		}
	})

	t.Run("cooling disabled", func(t *testing.T) {
		authID := "claude-model-probe-cooling-disabled"
		m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
		markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(72*time.Hour), false)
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
}

func TestClaudeModelQuotaProbe_SuccessClearsOnlyThatModel(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	authID := "claude-model-probe-success"
	m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
	markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(72*time.Hour), false)
	markClaudeModelQuota(m, authID, claudeModelProbeOther, durationPtr(48*time.Hour), false)

	now := time.Now()
	runClaudeQuotaProbePasses(ctx, m, now)
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls = %d, want 1", got)
	}
	if got := lastProbedModel(exec); got != claudeModelProbeFable {
		t.Fatalf("probe model = %q, want %q", got, claudeModelProbeFable)
	}
	after, _ := m.GetByID(authID)
	if blocked, reason, next := isAuthBlockedForModel(after, claudeModelProbeFable, time.Now()); blocked {
		t.Fatalf("fable still blocked after successful probe: reason=%v next=%v", reason, next)
	}
	if blocked, _, _ := isAuthBlockedForModel(after, claudeModelProbeOther, time.Now()); !blocked {
		t.Fatal("a successful fable probe must not clear the other model's cooldown")
	}
	picked, _, errPick := m.pickNext(ctx, "claude", claudeModelProbeFable, cliproxyexecutor.Options{}, nil)
	if errPick != nil || picked == nil || picked.ID != authID {
		t.Fatalf("pickNext(fable) after probe = (%v, %v), want %q", picked, errPick, authID)
	}

	// The next interval rotates to the remaining cooling model.
	m.runClaudeQuotaProbePass(ctx, now.Add(2*m.claudeQuotaProbeInterval())).Wait()
	if got := exec.streamCalls.Load(); got != 2 {
		t.Fatalf("probe stream calls = %d, want 2", got)
	}
	if got := lastProbedModel(exec); got != claudeModelProbeOther {
		t.Fatalf("probe model = %q, want %q", got, claudeModelProbeOther)
	}
	after, _ = m.GetByID(authID)
	if blocked, _, _ := isAuthBlockedForModel(after, claudeModelProbeOther, time.Now()); blocked {
		t.Fatal("other model still blocked after successful probe")
	}

	// Nothing left to probe; throttle state is pruned.
	m.runClaudeQuotaProbePass(ctx, now.Add(3*m.claudeQuotaProbeInterval())).Wait()
	if got := exec.streamCalls.Load(); got != 2 {
		t.Fatalf("probe stream calls after release = %d, want 2", got)
	}
	m.claudeQuotaProbe.mu.Lock()
	_, hasClock := m.claudeQuotaProbe.lastAt[authID]
	_, hasModel := m.claudeQuotaProbe.lastModel[authID]
	m.claudeQuotaProbe.mu.Unlock()
	if hasClock || hasModel {
		t.Fatalf("throttle entries not pruned: lastAt=%v lastModel=%v", hasClock, hasModel)
	}
}

func TestClaudeModelQuotaProbe_RateLimitedProbeRearmsModelCooldown(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	authID := "claude-model-probe-rearm"
	m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
	markClaudeModelQuota(m, authID, claudeModelProbeFable, durationPtr(24*time.Hour), false)
	retry := 96 * time.Hour
	exec.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		return nil, claudeModelQuotaProbeRateLimitError{retryAfter: &retry}
	}

	runClaudeQuotaProbePasses(ctx, m, time.Now())
	start := time.Now()
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls = %d, want 1", got)
	}
	after, _ := m.GetByID(authID)
	if after.Quota.Reason == "credential_quota" {
		t.Fatalf("model-scoped probe 429 must not mark the credential: %+v", after.Quota)
	}
	state := existingModelState(after, claudeModelProbeFable)
	if state == nil || !state.Quota.Exceeded || state.Quota.Reason != "quota" {
		t.Fatalf("expected fable quota cooldown retained, got %+v", state)
	}
	if !state.Quota.NextRecoverAt.After(start.Add(95 * time.Hour)) {
		t.Fatalf("expected fable cooldown re-armed from the probe RetryAfter (~96h), got %v", state.Quota.NextRecoverAt.Sub(start))
	}
	if blocked, _, _ := isAuthBlockedForModel(after, claudeModelProbeHaiku, time.Now()); blocked {
		t.Fatal("a model-scoped probe 429 must not block other models")
	}
}

func TestClaudeModelQuotaProbe_ThrottlesOneProbePerCredentialPerInterval(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	authID := "claude-model-probe-throttle"
	m, exec := newClaudeModelQuotaProbeTestManager(t, authID, nil)
	for _, model := range []string{claudeModelProbeFable, claudeModelProbeOther, claudeModelProbeHaiku} {
		markClaudeModelQuota(m, authID, model, durationPtr(72*time.Hour), false)
	}
	retry := 72 * time.Hour
	var probed []string
	exec.onStream = func(_ context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		probed = append(probed, req.Model)
		return nil, claudeModelQuotaProbeRateLimitError{retryAfter: &retry}
	}

	interval := m.claudeQuotaProbeInterval()
	now := time.Now()
	m.runClaudeQuotaProbePass(ctx, now).Wait()
	if got := exec.streamCalls.Load(); got != 0 {
		t.Fatalf("probe stream calls on first sighting = %d, want 0", got)
	}
	m.runClaudeQuotaProbePass(ctx, now.Add(interval)).Wait()
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls after one interval = %d, want 1 (no fan-out)", got)
	}
	m.runClaudeQuotaProbePass(ctx, now.Add(interval+claudeQuotaProbeTick)).Wait()
	m.runClaudeQuotaProbePass(ctx, now.Add(2*interval-time.Second)).Wait()
	if got := exec.streamCalls.Load(); got != 1 {
		t.Fatalf("probe stream calls within the interval = %d, want 1", got)
	}
	m.runClaudeQuotaProbePass(ctx, now.Add(2*interval)).Wait()
	m.runClaudeQuotaProbePass(ctx, now.Add(3*interval)).Wait()
	m.runClaudeQuotaProbePass(ctx, now.Add(4*interval)).Wait()
	want := []string{claudeModelProbeFable, claudeModelProbeHaiku, claudeModelProbeOther, claudeModelProbeFable}
	if len(probed) != len(want) {
		t.Fatalf("probed models = %v, want %v", probed, want)
	}
	for i := range want {
		if probed[i] != want[i] {
			t.Fatalf("probed models = %v, want rotation %v", probed, want)
		}
	}
}
